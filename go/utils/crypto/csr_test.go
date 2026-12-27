package crypto

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/x509"
	"testing"
)

func TestNewCSRWithECKey(t *testing.T) {
	key, err := CreateECPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	if k, ok := key.Public().(*ecdsa.PublicKey); !ok || k.Curve != elliptic.P384() {
		t.Fatalf("expected P-384 key, got %T", key.Public())
	}
	csr, err := NewCSR("", key, "example.com", "*.example.com")
	if err != nil {
		t.Fatal(err)
	}
	if csr.OBJ().SignatureAlgorithm != x509.ECDSAWithSHA384 {
		t.Fatalf("unexpected signature algorithm %v", csr.OBJ().SignatureAlgorithm)
	}
	if err := csr.OBJ().CheckSignature(); err != nil {
		t.Fatal(err)
	}
	// Key must survive a PEM round trip (it is read back from disk on restart).
	if _, err := ParsePrivateKey(key.PEM()); err != nil {
		t.Fatal(err)
	}
}
