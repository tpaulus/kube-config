package main

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"log"
	"net"
	"net/http"
	"net/netip"
	"regexp"
	"strings"
	texttemplate "text/template"
	"time"

	"github.com/caarlos0/env/v11"
	"software.sslmate.com/src/go-pkcs12"
)

var deviceName = regexp.MustCompile(`^[a-zA-Z0-9](?:[a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?$`)

type config struct {
	HostName            string        `env:"HOST_NAME" envDefault:"otg.it.paulus.family"`
	ListenAddress       string        `env:"LISTEN_ADDRESS" envDefault:":8080"`
	LocalNetwork        string        `env:"LOCAL_NETWORK" envDefault:"10.0.0.0/8"`
	TrustedProxyNetwork string        `env:"TRUSTED_PROXY_NETWORK" envDefault:"10.42.0.0/16"`
	DNSServer           string        `env:"DNS_SERVER" envDefault:"10.0.1.1:53"`
	CertificateDuration time.Duration `env:"CERTIFICATE_DURATION" envDefault:"21900h"`
	IssuerNamespace     string        `env:"ISSUER_NAMESPACE" envDefault:"traefik"`
	CAOptions           string        `env:"CA_OPTIONS,required"`
}

type caOption struct {
	Name         string `json:"name"`
	Issuer       string `json:"issuer"`
	Organization string `json:"organization"`
	Network      string `json:"network"`
	network      netip.Prefix
}

func parseCAOptions(raw string) ([]caOption, error) {
	var options []caOption
	if err := json.Unmarshal([]byte(raw), &options); err != nil {
		return nil, fmt.Errorf("parse CA_OPTIONS: %w", err)
	}
	if len(options) == 0 {
		return nil, errors.New("CA_OPTIONS must contain at least one CA")
	}
	seen := make(map[string]bool)
	for i := range options {
		ca := &options[i]
		if ca.Name == "" || ca.Issuer == "" || ca.Organization == "" || seen[ca.Issuer] {
			return nil, errors.New("each CA must have a name, unique issuer, and organization")
		}
		seen[ca.Issuer] = true
		if ca.Network != "" {
			network, err := netip.ParsePrefix(ca.Network)
			if err != nil || !network.Addr().Is4() {
				return nil, fmt.Errorf("invalid network for CA %q", ca.Name)
			}
			ca.network = network.Masked()
			for j := 0; j < i; j++ {
				if options[j].network == ca.network {
					return nil, fmt.Errorf("duplicate default network for CA %q", ca.Name)
				}
			}
		}
	}
	return options, nil
}

func loadConfig() (config, error) {
	var cfg config
	if err := env.Parse(&cfg); err != nil {
		return config{}, err
	}
	if _, err := netip.ParsePrefix(cfg.LocalNetwork); err != nil {
		return config{}, err
	}
	if _, err := netip.ParsePrefix(cfg.TrustedProxyNetwork); err != nil {
		return config{}, err
	}
	if _, _, err := net.SplitHostPort(cfg.DNSServer); err != nil {
		return config{}, err
	}
	if _, _, err := net.SplitHostPort(cfg.ListenAddress); err != nil {
		return config{}, err
	}
	if cfg.CertificateDuration <= 0 || cfg.IssuerNamespace == "" {
		return config{}, errors.New("positive certificate duration and issuer namespace are required")
	}
	if _, err := parseCAOptions(cfg.CAOptions); err != nil {
		return config{}, err
	}
	return cfg, nil
}

type issuer interface {
	issue(context.Context, string, caOption) (*rsa.PrivateKey, *x509.Certificate, error)
}

type enrollment struct {
	name, password, data string
}

type server struct {
	signer              issuer
	lookupAddr          func(context.Context, string) ([]string, error)
	hostName            string
	localNetwork        netip.Prefix
	trustedProxyNetwork netip.Prefix
	cas                 []caOption
}

func randomToken(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func newServer(i issuer, cfg config) (*server, error) {
	localNetwork, err := netip.ParsePrefix(cfg.LocalNetwork)
	if err != nil {
		return nil, err
	}
	trustedProxyNetwork, err := netip.ParsePrefix(cfg.TrustedProxyNetwork)
	if err != nil {
		return nil, err
	}
	cas, err := parseCAOptions(cfg.CAOptions)
	if err != nil {
		return nil, err
	}
	resolver := &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, cfg.DNSServer)
	}}
	return &server{
		signer: i, lookupAddr: resolver.LookupAddr, hostName: cfg.HostName,
		localNetwork: localNetwork, trustedProxyNetwork: trustedProxyNetwork, cas: cas,
	}, nil
}

func (s *server) clientIP(r *http.Request) (netip.Addr, error) {
	peer, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return netip.Addr{}, errors.New("invalid peer address")
	}
	proxy, err := netip.ParseAddr(peer)
	if err != nil || !s.trustedProxyNetwork.Contains(proxy.Unmap()) {
		return netip.Addr{}, errors.New("request did not come from a trusted proxy network")
	}
	// Traefik removes untrusted forwarded headers and appends the connection peer.
	chain := strings.Split(r.Header.Get("X-Forwarded-For"), ",")
	ip, err := netip.ParseAddr(strings.TrimSpace(chain[len(chain)-1]))
	if err != nil || !ip.Is4() || !s.localNetwork.Contains(ip) {
		return netip.Addr{}, errors.New("client address is not on the permitted network")
	}
	return ip, nil
}

func (s *server) lookupName(ctx context.Context, ip netip.Addr) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	names, err := s.lookupAddr(ctx, ip.String())
	if err != nil {
		return "", err
	}
	for _, name := range names {
		label := strings.Split(strings.TrimSuffix(name, "."), ".")[0]
		if deviceName.MatchString(label) {
			return strings.ToLower(label), nil
		}
	}
	return "", errors.New("reverse DNS returned no usable hostname")
}

func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'")
	if (r.URL.Path == "/healthz" || r.URL.Path == "/readyz") && r.Method == http.MethodGet {
		w.WriteHeader(http.StatusOK)
		return
	}
	if r.Host != s.hostName {
		http.Error(w, "Invalid host", http.StatusBadRequest)
		return
	}
	ip, err := s.clientIP(r)
	if err != nil {
		log.Printf("rejected request: %v", err)
		http.Error(w, "Access denied", http.StatusForbidden)
		return
	}
	if r.Method == http.MethodPost && r.Header.Get("Origin") != "https://"+s.hostName {
		http.Error(w, "Invalid origin", http.StatusForbidden)
		return
	}
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/":
		s.index(w, r, ip)
	case r.Method == http.MethodPost && r.URL.Path == "/issue":
		s.issue(w, r)
	case r.Method == http.MethodPost && r.URL.Path == "/client.p12":
		s.download(w, r, "p12")
	case r.Method == http.MethodPost && r.URL.Path == "/client.zip":
		s.download(w, r, "zip")
	case r.Method == http.MethodPost && r.URL.Path == "/client.mobileconfig":
		s.download(w, r, "mobileconfig")
	default:
		http.NotFound(w, r)
	}
}

//go:embed templates/index.html templates/client.mobileconfig
var templates embed.FS

var (
	page    = template.Must(template.ParseFS(templates, "templates/index.html"))
	profile = texttemplate.Must(texttemplate.New("client.mobileconfig").
		Funcs(texttemplate.FuncMap{"xml": template.HTMLEscapeString}).
		ParseFS(templates, "templates/client.mobileconfig"))
)

func (s *server) index(w http.ResponseWriter, r *http.Request, ip netip.Addr) {
	name, err := s.lookupName(r.Context(), ip)
	if err != nil {
		log.Printf("reverse DNS lookup: %v", err)
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	defaultIssuer := ""
	bestBits := -1
	for _, ca := range s.cas {
		if ca.network.IsValid() && ca.network.Contains(ip) && ca.network.Bits() > bestBits {
			defaultIssuer, bestBits = ca.Issuer, ca.network.Bits()
		}
	}
	if err := page.Execute(w, map[string]any{
		"Suggested": name, "DefaultIssuer": defaultIssuer, "CAs": s.cas,
	}); err != nil {
		log.Printf("render enrollment page: %v", err)
	}
}

func (s *server) issue(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "Invalid request", http.StatusBadRequest)
		return
	}
	name := strings.ToLower(strings.TrimSpace(r.PostForm.Get("name")))
	if !deviceName.MatchString(name) {
		http.Error(w, "Device name must be a DNS hostname label", http.StatusBadRequest)
		return
	}
	var selected *caOption
	for i := range s.cas {
		if s.cas[i].Issuer == r.PostForm.Get("ca") {
			selected = &s.cas[i]
			break
		}
	}
	if selected == nil || len(r.PostForm["ca"]) != 1 {
		http.Error(w, "Select a valid certificate authority", http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	key, cert, err := s.signer.issue(ctx, name, *selected)
	if err != nil {
		log.Printf("issue certificate: %v", err)
		http.Error(w, "Certificate issuance failed. Please try again or contact the administrator.", http.StatusBadGateway)
		return
	}
	password, err := randomToken(18)
	if err != nil {
		log.Printf("generate password: %v", err)
		http.Error(w, "Unable to package certificate", http.StatusInternalServerError)
		return
	}
	p12, err := pkcs12.LegacyDES.Encode(key, cert, nil, password)
	if err != nil {
		log.Printf("package certificate: %v", err)
		http.Error(w, "Unable to package certificate", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := page.Execute(w, map[string]string{
		"Name": name, "Password": password, "Data": base64.StdEncoding.EncodeToString(p12),
	}); err != nil {
		log.Printf("render issued certificate: %v", err)
	}
}

func (s *server) download(w http.ResponseWriter, r *http.Request, format string) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "Invalid request", http.StatusBadRequest)
		return
	}
	name := strings.ToLower(strings.TrimSpace(r.PostForm.Get("name")))
	password := r.PostForm.Get("password")
	data, err := base64.StdEncoding.DecodeString(r.PostForm.Get("data"))
	if !deviceName.MatchString(name) || password == "" || err != nil || len(data) == 0 {
		http.Error(w, "Invalid enrollment data", http.StatusBadRequest)
		return
	}
	current := enrollment{name: name, password: password, data: base64.StdEncoding.EncodeToString(data)}
	if format == "p12" {
		w.Header().Set("Content-Type", "application/x-pkcs12")
		w.Header().Set("Content-Disposition", `attachment; filename="client.p12"`)
		_, _ = w.Write(data)
		return
	}
	if format == "zip" {
		var buf bytes.Buffer
		archive := zip.NewWriter(&buf)
		file, err := archive.Create("client.p12")
		if err == nil {
			_, err = file.Write(data)
		}
		if err == nil {
			err = archive.Close()
		}
		if err != nil {
			log.Printf("package certificate archive: %v", err)
			http.Error(w, "Unable to package certificate", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/zip")
		w.Header().Set("Content-Disposition", `attachment; filename="client.zip"`)
		_, _ = w.Write(buf.Bytes())
		return
	}
	profileID, err := randomUUID()
	if err != nil {
		log.Printf("generate profile identifier: %v", err)
		http.Error(w, "Unable to create profile", http.StatusInternalServerError)
		return
	}
	payloadID, err := randomUUID()
	if err != nil {
		log.Printf("generate payload identifier: %v", err)
		http.Error(w, "Unable to create profile", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/x-apple-aspen-config")
	w.Header().Set("Content-Disposition", `attachment; filename="client.mobileconfig"`)
	if err := writeProfile(w, current, profileID, payloadID); err != nil {
		log.Printf("write profile: %v", err)
	}
}

func randomUUID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	h := hex.EncodeToString(b)
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:], nil
}

func writeProfile(w http.ResponseWriter, s enrollment, profileID, payloadID string) error {
	return profile.Execute(w, map[string]string{
		"PayloadID": payloadID, "ProfileID": profileID, "Name": s.name,
		"Data": s.data, "Password": s.password,
	})
}

func main() {
	cfg, err := loadConfig()
	if err != nil {
		log.Fatal(err)
	}
	signer, err := newSigner(cfg)
	if err != nil {
		log.Fatal(err)
	}
	s, err := newServer(signer, cfg)
	if err != nil {
		log.Fatal(err)
	}
	server := &http.Server{Addr: cfg.ListenAddress, Handler: s, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 90 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16 << 10}
	log.Fatal(server.ListenAndServe())
}
