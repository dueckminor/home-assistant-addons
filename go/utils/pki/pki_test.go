package pki

import (
	"testing"

	"github.com/dueckminor/home-assistant-addons/go/utils/crypto"
)

func TestIsP384Key(t *testing.T) {
	ec, err := crypto.CreateECPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	if !isP384Key(ec) {
		t.Error("EC P-384 key not recognized")
	}
	rsaKey, err := crypto.CreatePrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	if isP384Key(rsaKey) {
		t.Error("RSA key must not be reported as P-384")
	}
}
