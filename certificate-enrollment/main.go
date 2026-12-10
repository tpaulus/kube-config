package main

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"embed"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"html/template"
	"log"
	"net"
	"net/http"
	"net/netip"
	"regexp"
	"strings"
	"sync"
	texttemplate "text/template"
	"time"

	"software.sslmate.com/src/go-pkcs12"
)

const (
	hostName   = "otg.it.paulus.family"
	sessionTTL = 10 * time.Minute
)

var (
	localNetwork = netip.MustParsePrefix("10.0.0.0/8")
	podNetwork   = netip.MustParsePrefix("10.42.0.0/16")
	deviceName   = regexp.MustCompile(`^[a-zA-Z0-9](?:[a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?$`)
)

type issuer interface {
	issue(context.Context, string) (*rsa.PrivateKey, *x509.Certificate, error)
}

type session struct {
	csrf, suggested, password, name string
	p12                             []byte
	expires                         time.Time
	issuing                         bool
}

type server struct {
	signer     issuer
	lookupAddr func(context.Context, string) ([]string, error)
	mu         sync.Mutex
	sessions   map[string]*session
}

func logError(what string, err error) { log.Printf("%s: %v", what, err) }

func randomToken(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func newServer(i issuer) *server {
	resolver := &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, "10.0.1.1:53")
	}}
	return &server{
		signer: i, sessions: make(map[string]*session), lookupAddr: resolver.LookupAddr,
	}
}

func clientIP(r *http.Request) (netip.Addr, error) {
	peer, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return netip.Addr{}, errors.New("invalid peer address")
	}
	proxy, err := netip.ParseAddr(peer)
	if err != nil || !podNetwork.Contains(proxy.Unmap()) {
		return netip.Addr{}, errors.New("request did not come from a trusted proxy network")
	}
	// Traefik removes untrusted forwarded headers and appends the connection peer.
	chain := strings.Split(r.Header.Get("X-Forwarded-For"), ",")
	ip, err := netip.ParseAddr(strings.TrimSpace(chain[len(chain)-1]))
	if err != nil || !ip.Is4() || !localNetwork.Contains(ip) {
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

func (s *server) purge(now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, session := range s.sessions {
		if now.After(session.expires) {
			delete(s.sessions, id)
		}
	}
}

func (s *server) session(r *http.Request) (string, *session) {
	cookie, err := r.Cookie("enrollment")
	if err != nil {
		return "", nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	v := s.sessions[cookie.Value]
	if v == nil || time.Now().After(v.expires) {
		delete(s.sessions, cookie.Value)
		return "", nil
	}
	copy := *v
	return cookie.Value, &copy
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
	if r.Host != hostName {
		http.Error(w, "Invalid host", http.StatusBadRequest)
		return
	}
	ip, err := clientIP(r)
	if err != nil {
		logError("rejected request", err)
		http.Error(w, "Access denied", http.StatusForbidden)
		return
	}
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/":
		s.index(w, r, ip)
	case r.Method == http.MethodPost && r.URL.Path == "/issue":
		s.issue(w, r)
	case r.Method == http.MethodGet && r.URL.Path == "/client.p12":
		s.download(w, r, false)
	case r.Method == http.MethodGet && r.URL.Path == "/client.mobileconfig":
		s.download(w, r, true)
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
	_, current := s.session(r)
	if current == nil {
		id, err := randomToken(32)
		if err != nil {
			logError("generate session", err)
			http.Error(w, "Cannot start enrollment", http.StatusInternalServerError)
			return
		}
		csrf, err := randomToken(32)
		if err != nil {
			logError("generate CSRF token", err)
			http.Error(w, "Cannot start enrollment", http.StatusInternalServerError)
			return
		}
		name, err := s.lookupName(r.Context(), ip)
		if err != nil {
			logError("reverse DNS lookup", err)
		}
		current = &session{csrf: csrf, suggested: name, expires: time.Now().Add(sessionTTL)}
		s.purge(time.Now())
		s.mu.Lock()
		if len(s.sessions) >= 256 {
			s.mu.Unlock()
			http.Error(w, "Too many enrollments; try again later", http.StatusServiceUnavailable)
			return
		}
		s.sessions[id] = current
		copy := *current
		current = &copy
		s.mu.Unlock()
		http.SetCookie(w, &http.Cookie{Name: "enrollment", Value: id, Path: "/", Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode, MaxAge: int(sessionTTL.Seconds())})
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := page.Execute(w, map[string]string{"CSRF": current.csrf, "Suggested": current.suggested, "Password": current.password, "Name": current.name}); err != nil {
		logError("render enrollment page", err)
	}
}

func (s *server) issue(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Origin") != "https://"+hostName {
		http.Error(w, "Invalid origin", http.StatusForbidden)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "Invalid request", http.StatusBadRequest)
		return
	}
	id, current := s.session(r)
	name := strings.ToLower(strings.TrimSpace(r.PostForm.Get("name")))
	if current == nil || current.csrf != r.PostForm.Get("csrf") {
		http.Error(w, "Enrollment session expired", http.StatusForbidden)
		return
	}
	if !deviceName.MatchString(name) || (current.suggested != "" && name != current.suggested) {
		http.Error(w, "Device name must be a DNS hostname label", http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	active := s.sessions[id]
	if active == nil || active.issuing || len(active.p12) != 0 {
		s.mu.Unlock()
		http.Error(w, "Enrollment is already in progress or complete", http.StatusConflict)
		return
	}
	active.issuing = true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		if active := s.sessions[id]; active != nil {
			active.issuing = false
		}
		s.mu.Unlock()
	}()
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	key, cert, err := s.signer.issue(ctx, name)
	if err != nil {
		logError("issue certificate", err)
		http.Error(w, "Certificate issuance failed. Please try again or contact the administrator.", http.StatusBadGateway)
		return
	}
	password, err := randomToken(18)
	if err != nil {
		logError("generate password", err)
		http.Error(w, "Unable to package certificate", http.StatusInternalServerError)
		return
	}
	p12, err := pkcs12.LegacyDES.Encode(key, cert, nil, password)
	if err != nil {
		logError("package certificate", err)
		http.Error(w, "Unable to package certificate", http.StatusInternalServerError)
		return
	}
	s.mu.Lock()
	active = s.sessions[id]
	if active == nil || time.Now().After(active.expires) {
		s.mu.Unlock()
		http.Error(w, "Enrollment session expired", http.StatusForbidden)
		return
	}
	active.name, active.password, active.p12 = name, password, p12
	active.expires = time.Now().Add(sessionTTL)
	s.mu.Unlock()
	http.SetCookie(w, &http.Cookie{Name: "enrollment", Value: id, Path: "/", Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode, MaxAge: int(sessionTTL.Seconds())})
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *server) download(w http.ResponseWriter, r *http.Request, profile bool) {
	_, current := s.session(r)
	if current == nil || len(current.p12) == 0 {
		http.Error(w, "Enrollment session expired", http.StatusForbidden)
		return
	}
	if !profile {
		w.Header().Set("Content-Type", "application/x-pkcs12")
		w.Header().Set("Content-Disposition", `attachment; filename="client.p12"`)
		_, _ = w.Write(current.p12)
		return
	}
	profileID, err := randomUUID()
	if err != nil {
		logError("generate profile identifier", err)
		http.Error(w, "Unable to create profile", http.StatusInternalServerError)
		return
	}
	payloadID, err := randomUUID()
	if err != nil {
		logError("generate payload identifier", err)
		http.Error(w, "Unable to create profile", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/x-apple-aspen-config")
	w.Header().Set("Content-Disposition", `attachment; filename="client.mobileconfig"`)
	if err := writeProfile(w, current, profileID, payloadID); err != nil {
		logError("write profile", err)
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

func writeProfile(w http.ResponseWriter, s *session, profileID, payloadID string) error {
	return profile.Execute(w, map[string]string{
		"PayloadID": payloadID, "ProfileID": profileID, "Name": s.name,
		"Data": base64.StdEncoding.EncodeToString(s.p12), "Password": s.password,
	})
}

func main() {
	signer, err := newSigner()
	if err != nil {
		log.Fatal(err)
	}
	s := newServer(signer)
	go func() {
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for now := range ticker.C {
			s.purge(now)
		}
	}()
	server := &http.Server{Addr: ":8080", Handler: s, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 90 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16 << 10}
	log.Fatal(server.ListenAndServe())
}
