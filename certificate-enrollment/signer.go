package main

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"log"
	"time"

	cmapi "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	cmmeta "github.com/cert-manager/cert-manager/pkg/apis/meta/v1"
	cmclient "github.com/cert-manager/cert-manager/pkg/client/clientset/versioned"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/rest"
)

type signer struct {
	client                  cmclient.Interface
	organization            string
	duration                time.Duration
	issuerNamespace, issuer string
}

func newSigner(cfg config) (*signer, error) {
	config, err := rest.InClusterConfig()
	if err != nil {
		return nil, err
	}
	client, err := cmclient.NewForConfig(config)
	if err != nil {
		return nil, err
	}
	return &signer{
		client: client, organization: cfg.CertificateOrganization,
		duration: cfg.CertificateDuration, issuerNamespace: cfg.IssuerNamespace,
		issuer: cfg.IssuerName,
	}, nil
}

func (s *signer) issue(ctx context.Context, name string) (*rsa.PrivateKey, *x509.Certificate, error) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, nil, err
	}
	csr, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{
		Subject: pkix.Name{CommonName: name, Organization: []string{s.organization}},
	}, key)
	if err != nil {
		return nil, nil, err
	}
	lifetime := s.duration
	for range 3 {
		cert, ca, err := s.request(ctx, csr, lifetime)
		if err != nil {
			return nil, nil, err
		}
		if err := validateCertificate(cert, ca, key, name); err != nil {
			return nil, nil, err
		}
		if !cert.NotAfter.After(ca.NotAfter) {
			return key, cert, nil
		}
		lifetime = (time.Until(ca.NotAfter) - 5*time.Minute).Truncate(time.Second)
		if lifetime < time.Hour {
			return nil, nil, errors.New("client CA expires too soon")
		}
	}
	return nil, nil, errors.New("client CA changed during issuance; retry")
}

func (s *signer) request(ctx context.Context, csr []byte, lifetime time.Duration) (*x509.Certificate, *x509.Certificate, error) {
	requests := s.client.CertmanagerV1().CertificateRequests(s.issuerNamespace)
	request, err := requests.Create(ctx, &cmapi.CertificateRequest{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "device-enrollment-"},
		Spec: cmapi.CertificateRequestSpec{
			Request:   pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: csr}),
			Duration:  &metav1.Duration{Duration: lifetime},
			IssuerRef: cmmeta.IssuerReference{Name: s.issuer, Kind: "Issuer"},
			Usages:    []cmapi.KeyUsage{cmapi.UsageDigitalSignature, cmapi.UsageKeyEncipherment, cmapi.UsageClientAuth},
		},
	}, metav1.CreateOptions{})
	if err != nil {
		return nil, nil, fmt.Errorf("create certificate request: %w", err)
	}
	requestName := request.Name
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := requests.Delete(cleanup, requestName, metav1.DeleteOptions{}); err != nil {
			log.Printf("delete certificate request: %v", err)
		}
	}()
	err = wait.PollUntilContextCancel(ctx, time.Second, true, func(ctx context.Context) (bool, error) {
		request, err = requests.Get(ctx, requestName, metav1.GetOptions{})
		if err != nil {
			return false, err
		}
		for _, condition := range request.Status.Conditions {
			if (condition.Type == cmapi.CertificateRequestConditionDenied && condition.Status == cmmeta.ConditionTrue) ||
				(condition.Type == cmapi.CertificateRequestConditionReady && condition.Status == cmmeta.ConditionFalse && condition.Reason == "Failed") {
				return false, fmt.Errorf("certificate request %s: %s", condition.Reason, condition.Message)
			}
		}
		return len(request.Status.Certificate) > 0, nil
	})
	if err != nil {
		return nil, nil, fmt.Errorf("wait for certificate: %w", err)
	}
	block, _ := pem.Decode(request.Status.Certificate)
	if block == nil {
		return nil, nil, errors.New("signer returned invalid certificate PEM")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, nil, err
	}
	caBlock, _ := pem.Decode(request.Status.CA)
	if caBlock == nil {
		return nil, nil, errors.New("signer did not return a CA certificate")
	}
	ca, err := x509.ParseCertificate(caBlock.Bytes)
	if err != nil || !ca.IsCA {
		return nil, nil, errors.New("signer returned an invalid CA certificate")
	}
	return cert, ca, nil
}

func validateCertificate(cert, ca *x509.Certificate, key crypto.Signer, name string) error {
	if cert.Subject.CommonName != name || cert.IsCA {
		return errors.New("signed certificate has an unexpected subject or CA status")
	}
	actual, err := x509.MarshalPKIXPublicKey(cert.PublicKey)
	if err != nil {
		return err
	}
	expected, err := x509.MarshalPKIXPublicKey(key.Public())
	if err != nil || !bytes.Equal(actual, expected) {
		return errors.New("signed certificate public key does not match request")
	}
	roots := x509.NewCertPool()
	roots.AddCert(ca)
	_, err = cert.Verify(x509.VerifyOptions{Roots: roots, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}})
	if err != nil {
		return fmt.Errorf("verify signed certificate: %w", err)
	}
	return nil
}
