package pki

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/dueckminor/home-assistant-addons/go/utils/crypto"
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

// writeLegacyRSACA creates an RSA client CA in dir, like older versions did,
// and returns a client certificate issued by it.
func writeLegacyRSACA(t *testing.T, dir string) *x509.Certificate {
	t.Helper()
	key, err := crypto.CreatePrivateKeyFile(filepath.Join(dir, "ca.key.pem"))
	if err != nil {
		t.Fatal(err)
	}
	legacy := &ClientCA{name: "test", key: key}
	caCert, err := legacy.createCACert()
	if err != nil {
		t.Fatal(err)
	}
	pemData := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caCert.Raw})
	if err := os.WriteFile(filepath.Join(dir, "ca.cert.pem"), pemData, 0600); err != nil {
		t.Fatal(err)
	}

	clientKey, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "old-client"},
		NotBefore:    time.Now().Add(-time.Minute),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}, caCert, &clientKey.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return cert
}

func verifyClient(ca *ClientCA, cert *x509.Certificate) error {
	_, err := cert.Verify(x509.VerifyOptions{
		Roots:     ca.Pool(),
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	})
	return err
}

func TestRSAClientCARotation(t *testing.T) {
	dir := t.TempDir()
	oldClient := writeLegacyRSACA(t, dir)

	ca, err := NewClientCA(dir, "test")
	if err != nil {
		t.Fatal(err)
	}
	if !isP384Key(ca.key) {
		t.Fatalf("expected a P-384 CA key after rotation, got %T", ca.key.Public())
	}
	// Certificates issued by the old RSA CA must remain valid.
	if err := verifyClient(ca, oldClient); err != nil {
		t.Fatalf("old client certificate no longer valid: %v", err)
	}
	// The old CA is archived, not deleted.
	for _, pattern := range []string{"ca.previous-*.cert.pem", "ca.previous-*.key.pem"} {
		if m, _ := filepath.Glob(filepath.Join(dir, pattern)); len(m) != 1 {
			t.Fatalf("expected one archived file for %s, got %v", pattern, m)
		}
	}
	// New certificates are issued by the new CA.
	pfx, password, err := ca.IssueClientCert("alice")
	if err != nil {
		t.Fatal(err)
	}
	_, newClient, _, err := pkcs12.DecodeChain(pfx, password)
	if err != nil {
		t.Fatal(err)
	}
	if err := verifyClient(ca, newClient); err != nil {
		t.Fatal(err)
	}
	if err := newClient.CheckSignatureFrom(ca.cert); err != nil {
		t.Fatalf("new client certificate not signed by the new CA: %v", err)
	}

	// A restart must not rotate again and must still trust both CAs.
	ca2, err := NewClientCA(dir, "test")
	if err != nil {
		t.Fatal(err)
	}
	if !ca2.cert.Equal(ca.cert) {
		t.Fatal("CA was rotated again on restart")
	}
	if err := verifyClient(ca2, oldClient); err != nil {
		t.Fatal(err)
	}
	if err := verifyClient(ca2, newClient); err != nil {
		t.Fatal(err)
	}
}

func TestIssuedSerialsAreRandomAndUnique(t *testing.T) {
	dir := t.TempDir()
	seen := map[string]bool{}
	// Fresh instances simulate restarts: serials must not repeat.
	for i := 0; i < 3; i++ {
		ca, err := NewClientCA(dir, "test")
		if err != nil {
			t.Fatal(err)
		}
		pfx, password, err := ca.IssueClientCert("alice")
		if err != nil {
			t.Fatal(err)
		}
		_, cert, _, err := pkcs12.DecodeChain(pfx, password)
		if err != nil {
			t.Fatal(err)
		}
		if cert.SerialNumber.Sign() <= 0 || cert.SerialNumber.BitLen() < 64 {
			t.Fatalf("serial doesn't look random: %v", cert.SerialNumber)
		}
		serial := cert.SerialNumber.Text(16)
		if seen[serial] {
			t.Fatalf("duplicate serial %s", serial)
		}
		seen[serial] = true
		if got := ca.IssuedCerts(); len(got) != 1 || got[0].Serial != serial {
			t.Fatalf("issued list doesn't match: %+v", got)
		}
	}
}
