package main

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"encoding/xml"
	"errors"
	"html"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	cmapi "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	cmclient "github.com/cert-manager/cert-manager/pkg/client/clientset/versioned"
	cmfake "github.com/cert-manager/cert-manager/pkg/client/clientset/versioned/fake"
	"k8s.io/apimachinery/pkg/runtime"
	ktesting "k8s.io/client-go/testing"
	"software.sslmate.com/src/go-pkcs12"
)

func testConfig() config {
	return config{
		HostName: "enrollment.test", ListenAddress: ":8080",
		LocalNetwork: "10.0.0.0/8", TrustedProxyNetwork: "10.42.0.0/16",
		DNSServer:           "10.0.1.1:53",
		CertificateDuration: 21900 * time.Hour, IssuerNamespace: "traefik",
		CAOptions: `[{"name":"Paulus Family","issuer":"mtls-client-ca","organization":"Test Organization","network":"10.0.0.0/9"},{"name":"Carr Family","issuer":"carr-mtls-client-ca","organization":"Carr Family","network":"10.128.0.0/16"}]`,
	}
}

func testSigner(client cmclient.Interface) *signer {
	cfg := testConfig()
	return &signer{
		client:   client,
		duration: cfg.CertificateDuration, issuerNamespace: cfg.IssuerNamespace,
	}
}

func testServer(t *testing.T, i issuer) *server {
	t.Helper()
	s, err := newServer(i, testConfig())
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestLoadConfigReadsEnvironment(t *testing.T) {
	t.Setenv("HOST_NAME", "enrollment.example")
	t.Setenv("LISTEN_ADDRESS", ":9090")
	t.Setenv("LOCAL_NETWORK", "192.168.0.0/16")
	t.Setenv("TRUSTED_PROXY_NETWORK", "172.16.0.0/12")
	t.Setenv("DNS_SERVER", "192.168.1.1:53")
	t.Setenv("CERTIFICATE_DURATION", "36h")
	t.Setenv("ISSUER_NAMESPACE", "certificates")
	t.Setenv("CA_OPTIONS", `[{"name":"Test","issuer":"test-issuer","organization":"Test Org","network":"192.168.0.0/16"}]`)

	cfg, err := loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.HostName != "enrollment.example" || cfg.ListenAddress != ":9090" ||
		cfg.LocalNetwork != "192.168.0.0/16" || cfg.TrustedProxyNetwork != "172.16.0.0/12" ||
		cfg.DNSServer != "192.168.1.1:53" ||
		cfg.CertificateDuration != 36*time.Hour || cfg.IssuerNamespace != "certificates" ||
		!strings.Contains(cfg.CAOptions, "test-issuer") {
		t.Fatalf("unexpected configuration: %+v", cfg)
	}
}

func TestCAOptionsValidation(t *testing.T) {
	for _, raw := range []string{
		`[]`, `invalid`,
		`[{"name":"A","issuer":"a","organization":"A","network":"invalid"}]`,
		`[{"name":"A","issuer":"a","organization":"A"},{"name":"B","issuer":"a","organization":"B"}]`,
		`[{"name":"A","issuer":"a","organization":"A","network":"10.0.0.0/8"},{"name":"B","issuer":"b","organization":"B","network":"10.1.0.0/8"}]`,
	} {
		if _, err := parseCAOptions(raw); err == nil {
			t.Errorf("accepted invalid CA_OPTIONS %s", raw)
		}
	}
}

func testCA(t *testing.T, expiry time.Time) (*rsa.PrivateKey, *x509.Certificate) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: expiry,
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return key, cert
}

func signCSR(t *testing.T, caKey *rsa.PrivateKey, ca *x509.Certificate, csr *x509.CertificateRequest, duration time.Duration) *x509.Certificate {
	t.Helper()
	template := &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: csr.Subject,
		NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(duration),
		KeyUsage:    x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, ca, csr.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return cert
}

func TestSignerCapsValidityAndCleansRequests(t *testing.T) {
	caKey, ca := testCA(t, time.Now().Add(30*24*time.Hour))
	client := cmfake.NewSimpleClientset()
	var current *cmapi.CertificateRequest
	var durations []time.Duration
	var deleted int
	client.PrependReactor("create", "certificaterequests", func(action ktesting.Action) (bool, runtime.Object, error) {
		current = action.(ktesting.CreateAction).GetObject().(*cmapi.CertificateRequest).DeepCopy()
		if action.(ktesting.CreateAction).GetNamespace() != "traefik" ||
			current.Spec.IssuerRef.Name != "mtls-client-ca" || current.Spec.IsCA {
			t.Fatal("unexpected issuer or CA request")
		}
		current.Name = "device-test"
		block, _ := pem.Decode(current.Spec.Request)
		csr, err := x509.ParseCertificateRequest(block.Bytes)
		if err != nil || csr.CheckSignature() != nil {
			t.Fatal("invalid CSR")
		}
		if len(csr.Subject.Organization) != 1 || csr.Subject.Organization[0] != "Test Organization" {
			t.Fatalf("unexpected CSR organization: %v", csr.Subject.Organization)
		}
		durations = append(durations, current.Spec.Duration.Duration)
		cert := signCSR(t, caKey, ca, csr, current.Spec.Duration.Duration)
		current.Status.Certificate = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw})
		current.Status.CA = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.Raw})
		return true, current.DeepCopy(), nil
	})
	client.PrependReactor("get", "certificaterequests", func(ktesting.Action) (bool, runtime.Object, error) {
		return true, current.DeepCopy(), nil
	})
	client.PrependReactor("delete", "certificaterequests", func(ktesting.Action) (bool, runtime.Object, error) {
		deleted++
		return true, nil, nil
	})
	s := testSigner(client)
	key, cert, err := s.issue(context.Background(), "phone", caOption{Issuer: "mtls-client-ca", Organization: "Test Organization"})
	if err != nil {
		t.Fatal(err)
	}
	if len(durations) != 2 || deleted != 2 || durations[0] != 21900*time.Hour || durations[1] >= durations[0] {
		t.Fatalf("durations %v; deleted %d", durations, deleted)
	}
	if cert.NotAfter.After(ca.NotAfter) || validateCertificate(cert, ca, key, "phone") != nil {
		t.Fatal("issued certificate exceeds CA or does not validate")
	}
	if validateCertificate(cert, ca, key, "different") == nil {
		t.Fatal("accepted wrong common name")
	}
}

func TestSignerCleansUpAfterAPIError(t *testing.T) {
	client := cmfake.NewSimpleClientset()
	deleted := false
	client.PrependReactor("create", "certificaterequests", func(action ktesting.Action) (bool, runtime.Object, error) {
		request := action.(ktesting.CreateAction).GetObject().(*cmapi.CertificateRequest).DeepCopy()
		if request.Spec.IssuerRef.Name != "carr-mtls-client-ca" {
			t.Fatalf("unexpected issuer: %s", request.Spec.IssuerRef.Name)
		}
		block, _ := pem.Decode(request.Spec.Request)
		if block == nil {
			t.Fatal("invalid CSR PEM")
		}
		csr, err := x509.ParseCertificateRequest(block.Bytes)
		if err != nil || len(csr.Subject.Organization) != 1 || csr.Subject.Organization[0] != "Carr Family" {
			t.Fatalf("unexpected CSR: %v, %v", csr, err)
		}
		request.Name = "device-test"
		return true, request, nil
	})
	client.PrependReactor("get", "certificaterequests", func(ktesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("API unavailable")
	})
	client.PrependReactor("delete", "certificaterequests", func(ktesting.Action) (bool, runtime.Object, error) {
		deleted = true
		return true, nil, nil
	})
	_, _, err := testSigner(client).issue(context.Background(), "phone", caOption{Issuer: "carr-mtls-client-ca", Organization: "Carr Family"})
	if err == nil || !deleted {
		t.Fatalf("error %v, deleted %v", err, deleted)
	}
}

func TestClientIP(t *testing.T) {
	s := testServer(t, nil)
	tests := []struct {
		peer, forwarded string
		allow           bool
	}{
		{"10.42.1.2:1234", "203.0.113.1, 10.0.1.20", true},
		{"10.42.1.2:1234", "10.0.1.20, 203.0.113.1", false},
		{"10.1.1.2:1234", "10.0.1.20", false},
		{"10.42.1.2:1234", "::1", false},
		{"10.42.1.2:1234", "", false},
	}
	for _, tt := range tests {
		r := httptest.NewRequest(http.MethodGet, "https://"+s.hostName+"/", nil)
		r.RemoteAddr = tt.peer
		r.Header.Set("X-Forwarded-For", tt.forwarded)
		_, err := s.clientIP(r)
		if (err == nil) != tt.allow {
			t.Errorf("peer %s forwarded %q: %v", tt.peer, tt.forwarded, err)
		}
	}
}

func TestReverseDNS(t *testing.T) {
	s := testServer(t, nil)
	ip := netip.MustParseAddr("10.0.1.20")
	s.lookupAddr = func(context.Context, string) ([]string, error) {
		return []string{"Phone.home.example."}, nil
	}
	name, err := s.lookupName(context.Background(), ip)
	if err != nil || name != "phone" {
		t.Fatalf("name %q: %v", name, err)
	}
	s.lookupAddr = func(context.Context, string) ([]string, error) {
		return nil, errors.New("no PTR")
	}
	if name, err := s.lookupName(context.Background(), ip); err == nil || name != "" {
		t.Fatalf("missing PTR: name %q error %v", name, err)
	}
	s.lookupAddr = func(context.Context, string) ([]string, error) {
		return []string{"bad_name.example."}, nil
	}
	if _, err := s.lookupName(context.Background(), ip); err == nil {
		t.Fatal("accepted invalid hostname")
	}
}

type testIssuer struct {
	caKey *rsa.PrivateKey
	ca    *x509.Certificate
}

func (i testIssuer) issue(_ context.Context, name string, _ caOption) (*rsa.PrivateKey, *x509.Certificate, error) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, nil, err
	}
	cert := &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: name},
		NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, cert, i.ca, &key.PublicKey, i.caKey)
	if err != nil {
		return nil, nil, err
	}
	cert, err = x509.ParseCertificate(der)
	return key, cert, err
}

func request(s *server, method, path string, body io.Reader) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "https://"+s.hostName+path, body)
	r.RemoteAddr = "10.42.0.2:12345"
	r.Header.Set("X-Forwarded-For", "10.0.1.20")
	if method == http.MethodPost {
		r.Header.Set("Origin", "https://"+s.hostName)
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	return w
}

func TestEmbeddedEnrollmentPage(t *testing.T) {
	s := testServer(t, nil)
	s.lookupAddr = func(context.Context, string) ([]string, error) {
		return []string{"phone.home.example."}, nil
	}
	w := request(s, http.MethodGet, "/", nil)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `name="name" value="phone"`) ||
		strings.Contains(w.Body.String(), "readonly") {
		t.Fatalf("enrollment page: %d %s", w.Code, w.Body)
	}
}

func TestCADefaults(t *testing.T) {
	s := testServer(t, nil)
	s.lookupAddr = func(context.Context, string) ([]string, error) { return nil, nil }
	for _, tt := range []struct{ ip, selected string }{
		{"10.0.0.1", "mtls-client-ca"},
		{"10.127.255.255", "mtls-client-ca"},
		{"10.128.0.1", "carr-mtls-client-ca"},
		{"10.128.255.255", "carr-mtls-client-ca"},
		{"10.129.0.1", ""},
	} {
		r := httptest.NewRequest(http.MethodGet, "https://"+s.hostName+"/", nil)
		r.RemoteAddr = "10.42.0.2:12345"
		r.Header.Set("X-Forwarded-For", tt.ip)
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("%s: status %d", tt.ip, w.Code)
		}
		for _, issuer := range []string{"mtls-client-ca", "carr-mtls-client-ca"} {
			selected := strings.Contains(w.Body.String(), `value="`+issuer+`" selected`)
			if selected != (issuer == tt.selected) {
				t.Errorf("%s: issuer %s selected=%v", tt.ip, issuer, selected)
			}
		}
	}
}

type recordingIssuer struct{ selected caOption }

func (i *recordingIssuer) issue(_ context.Context, _ string, ca caOption) (*rsa.PrivateKey, *x509.Certificate, error) {
	i.selected = ca
	return nil, nil, errors.New("stop after recording selection")
}

func TestCASelection(t *testing.T) {
	signer := &recordingIssuer{}
	s := testServer(t, signer)
	for _, tt := range []struct {
		cas    []string
		status int
	}{
		{[]string{"mtls-client-ca"}, http.StatusBadGateway},
		{[]string{"carr-mtls-client-ca"}, http.StatusBadGateway},
		{nil, http.StatusBadRequest},
		{[]string{"unknown"}, http.StatusBadRequest},
		{[]string{"mtls-client-ca", "carr-mtls-client-ca"}, http.StatusBadRequest},
	} {
		signer.selected = caOption{}
		form := url.Values{"name": {"phone"}, "ca": tt.cas}
		w := request(s, http.MethodPost, "/issue", strings.NewReader(form.Encode()))
		if w.Code != tt.status {
			t.Fatalf("CA %v: status %d", tt.cas, w.Code)
		}
		if tt.status == http.StatusBadGateway && (signer.selected.Issuer != tt.cas[0] || signer.selected.Organization == "") {
			t.Fatalf("CA %v: selected %+v", tt.cas, signer.selected)
		}
		if tt.status == http.StatusBadRequest && signer.selected.Issuer != "" {
			t.Fatalf("invalid CA %v reached signer", tt.cas)
		}
	}
}

func TestEmbeddedProfileEscapesXML(t *testing.T) {
	w := httptest.NewRecorder()
	if err := writeProfile(w, enrollment{
		name: `phone<&`, password: `a&b`, data: base64.StdEncoding.EncodeToString([]byte("identity")),
	}, "profile", "payload"); err != nil {
		t.Fatal(err)
	}
	decoder := xml.NewDecoder(w.Body)
	var text []string
	for {
		token, err := decoder.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if data, ok := token.(xml.CharData); ok {
			text = append(text, string(data))
		}
	}
	joined := strings.Join(text, "\n")
	if !strings.Contains(joined, "phone<&") || !strings.Contains(joined, "a&b") {
		t.Fatal("profile did not preserve escaped values")
	}
}

func TestEnrollmentDownloadsSameIdentity(t *testing.T) {
	caKey, ca := testCA(t, time.Now().Add(24*time.Hour))
	s := testServer(t, testIssuer{caKey, ca})
	s.lookupAddr = func(context.Context, string) ([]string, error) {
		return []string{"phone.home.example."}, nil
	}
	form := url.Values{"name": {"iphone"}, "ca": {"mtls-client-ca"}}
	w := request(s, http.MethodPost, "/issue", strings.NewReader(form.Encode()))
	if w.Code != http.StatusOK {
		t.Fatalf("issue: %d %s", w.Code, w.Body)
	}
	downloadForm := url.Values{
		"name":     {hiddenValue(t, w.Body.String(), "name")},
		"password": {hiddenValue(t, w.Body.String(), "password")},
		"data":     {hiddenValue(t, w.Body.String(), "data")},
	}
	password := downloadForm.Get("password")
	// Downloads remain available when a replacement server handles the submitted form.
	downloads := testServer(t, nil)
	p12 := request(downloads, http.MethodPost, "/client.p12", strings.NewReader(downloadForm.Encode()))
	archive := request(downloads, http.MethodPost, "/client.zip", strings.NewReader(downloadForm.Encode()))
	profile := request(downloads, http.MethodPost, "/client.mobileconfig", strings.NewReader(downloadForm.Encode()))
	if p12.Code != 200 || archive.Code != 200 || profile.Code != 200 || p12.Header().Get("Cache-Control") != "no-store" ||
		archive.Header().Get("Cache-Control") != "no-store" || archive.Header().Get("Content-Type") != "application/zip" ||
		archive.Header().Get("Content-Disposition") != `attachment; filename="client.zip"` {
		t.Fatalf("download status: %d / %d / %d", p12.Code, archive.Code, profile.Code)
	}
	key, cert, err := pkcs12.Decode(p12.Body.Bytes(), password)
	if err != nil || key == nil || cert.Subject.CommonName != "iphone" {
		t.Fatalf("PKCS#12: cert %v error %v", cert, err)
	}
	zr, err := zip.NewReader(bytes.NewReader(archive.Body.Bytes()), int64(archive.Body.Len()))
	if err != nil || len(zr.File) != 1 || zr.File[0].Name != "client.p12" {
		t.Fatalf("invalid certificate archive: %v", err)
	}
	file, err := zr.File[0].Open()
	if err != nil {
		t.Fatal(err)
	}
	archived, err := io.ReadAll(file)
	if err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(archived, p12.Body.Bytes()) {
		t.Fatal("archive does not contain the downloadable identity")
	}
	decoder := xml.NewDecoder(bytes.NewReader(profile.Body.Bytes()))
	var data string
	for {
		token, err := decoder.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if start, ok := token.(xml.StartElement); ok && start.Name.Local == "data" {
			if err := decoder.DecodeElement(&data, &start); err != nil {
				t.Fatal(err)
			}
		}
	}
	embedded, err := base64.StdEncoding.DecodeString(data)
	if err != nil || !bytes.Equal(embedded, p12.Body.Bytes()) {
		t.Fatal("profile does not contain the downloadable identity")
	}
	if !strings.Contains(profile.Body.String(), "<string>"+password+"</string>") {
		t.Fatal("profile is missing the PKCS#12 password")
	}
}

func TestEnrollmentRejectsInvalidNameAndOrigin(t *testing.T) {
	s := testServer(t, nil)
	form := url.Values{"name": {"bad_name"}}
	if w := request(s, http.MethodPost, "/issue", strings.NewReader(form.Encode())); w.Code != http.StatusBadRequest {
		t.Fatalf("accepted invalid device name: %d", w.Code)
	}
	r := httptest.NewRequest(http.MethodPost, "https://"+s.hostName+"/issue", strings.NewReader(form.Encode()))
	r.RemoteAddr = "10.42.0.2:12345"
	r.Header.Set("X-Forwarded-For", "10.0.1.20")
	r.Header.Set("Origin", "https://attacker.example")
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != http.StatusForbidden {
		t.Fatalf("accepted cross-origin request: %d", w.Code)
	}
}

func hiddenValue(t *testing.T, body, name string) string {
	t.Helper()
	re := regexp.MustCompile(`name="` + regexp.QuoteMeta(name) + `" value="([^"]*)"`)
	match := re.FindStringSubmatch(body)
	if len(match) != 2 {
		t.Fatalf("form field %q not found in response", name)
	}
	return html.UnescapeString(match[1])
}
