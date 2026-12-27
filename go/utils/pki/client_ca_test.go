package pki

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/x509"
	"testing"

	"software.sslmate.com/src/go-pkcs12"
)

func TestIssueClientCertP384(t *testing.T) {
	ca, err := NewClientCA(t.TempDir(), "test")
	if err != nil {
		t.Fatal(err)
	}
	pfx, password, err := ca.IssueClientCert("alice")
	if err != nil {
		t.Fatal(err)
	}
	key, cert, _, err := pkcs12.DecodeChain(pfx, password)
	if err != nil {
		t.Fatal(err)
	}
	ecKey, ok := key.(*ecdsa.PrivateKey)
	if !ok || ecKey.Curve != elliptic.P384() {
		t.Fatalf("expected P-384 key, got %T", key)
	}
	_, err = cert.Verify(x509.VerifyOptions{
		Roots:     ca.Pool(),
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	})
	if err != nil {
		t.Fatal(err)
	}
}
