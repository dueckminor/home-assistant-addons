package pki

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/tls"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/dueckminor/home-assistant-addons/go/utils/crypto"
)

type CA interface {
	IssueCertificate(csr crypto.CSR) (chain crypto.CertificateChain, err error)
}

type TLSServer interface {
	AddTLSCertificates(sni string, tlsCertificates []tls.Certificate)
}

type ServerCertificate interface {
	io.Closer
	SetTLSServer(tlsServer TLSServer)
	GetChain() crypto.CertificateChain
	GetCertAndKey() (crypto.PrivateKey, crypto.CertificateChain)
}

type keyAndChain struct {
	key   crypto.PrivateKey
	chain crypto.CertificateChain
}

type serverCertificate struct {
	cancel          func()
	tlsServer       TLSServer
	keyAndChain     *keyAndChain
	keyFile         string
	certFile        string
	newKeyFile      string
	newCsrFile      string
	newCertFile     string
	tlsCertificates []tls.Certificate
	issuer          CA
	dnsNames        []string
}

func (sc *serverCertificate) Close() error {
	sc.cancel()
	return nil
}

func (sc *serverCertificate) SetTLSServer(tlsServer TLSServer) {
	sc.tlsServer = tlsServer
	sc.tlsServer.AddTLSCertificates(sc.dnsNames[0], sc.tlsCertificates)
}

func (sc *serverCertificate) updateTLSServer() {
	if nil == sc.tlsServer || len(sc.tlsCertificates) == 0 {
		return
	}
	for _, sni := range sc.dnsNames {
		sc.tlsServer.AddTLSCertificates(sni, sc.tlsCertificates)
	}
}

func (sc *serverCertificate) GetChain() crypto.CertificateChain {
	keyAndChain := sc.keyAndChain
	if keyAndChain == nil {
		return nil
	}
	return keyAndChain.chain
}

func (sc *serverCertificate) GetCertAndKey() (crypto.PrivateKey, crypto.CertificateChain) {
	keyAndChain := sc.keyAndChain
	if keyAndChain == nil {
		return nil, nil
	}
	return keyAndChain.key, keyAndChain.chain
}

func (sc *serverCertificate) refreshLoop(ctx context.Context) {
	for {
		err := sc.refreshLoopStep(ctx)
		if err != nil {
			fmt.Println(err)
			select {
			case <-ctx.Done():
				return
			case <-time.Tick(time.Second * 5):
				continue
			}
		}
	}
}

func (sc *serverCertificate) refreshLoopStep(ctx context.Context) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic in refreshLoopStep: %v", r)
		}
	}()
	key, err := crypto.ReadPrivateKey(sc.keyFile)
	if os.IsNotExist(err) {
		sc.createCert()
		return nil
	}
	if err != nil {
		return err
	}

	chain, err := crypto.GetCertificateChain(sc.certFile)
	if err != nil {
		return err
	}

	sc.tlsCertificates = []tls.Certificate{
		{
			Certificate: chain.ASN1(),
			PrivateKey:  key,
			Leaf:        chain[0].OBJ(),
		},
	}

	sc.keyAndChain = &keyAndChain{
		key:   key,
		chain: chain,
	}

	sc.updateTLSServer()

	lifetime := chain[0].OBJ().NotAfter.Sub(chain[0].OBJ().NotBefore)
	used := time.Now().UTC().Sub(chain[0].OBJ().NotBefore)
	percentUsed := float64(used) * 100.0 / float64(lifetime)

	fmt.Printf("Certificate (%s) has used %.2f%% of its lifetime\n", sc.dnsNames[0], percentUsed)
	fmt.Println("Valid-NotBefore:", chain[0].OBJ().NotBefore)
	fmt.Println("Valid-NotAfter:", chain[0].OBJ().NotAfter)

	if !isP384Key(key) {
		fmt.Printf("Certificate key (%s) is not ECDSA P-384, forcing rotation\n", sc.dnsNames[0])
	} else if percentUsed < 60.0 {
		fmt.Println("no need to update")
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Hour * 24):
			return nil
		}
	}

	fmt.Println("trying to get a new certificate")
	if err := sc.createCert(); err != nil {
		// Wait before retrying, to not hammer the CA (rate limits) while
		// the current certificate stays in use.
		fmt.Println("failed to get a new certificate:", err)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Hour):
		}
	}
	return nil
}

// isP384Key reports whether key is an ECDSA key on the P-384 curve.
func isP384Key(key crypto.PrivateKey) bool {
	pub, ok := key.Public().(*ecdsa.PublicKey)
	return ok && pub.Curve == elliptic.P384()
}

func (sc *serverCertificate) createCert() (err error) {
	// Always use a fresh ECDSA P-384 key for the new certificate, so
	// renewals also migrate away from older RSA keys.
	key, err := crypto.CreateECPrivateKeyFile(sc.newKeyFile)
	if err != nil {
		return err
	}

	csr, err := crypto.NewCSR(sc.newCsrFile, key, sc.dnsNames...)
	if err != nil {
		return err
	}
	err = os.WriteFile(sc.newCsrFile, []byte(csr.PEM()), os.ModePerm)
	if err != nil {
		return err
	}

	chain, err := sc.issuer.IssueCertificate(csr)
	if err != nil {
		return err
	}

	err = os.WriteFile(sc.newCertFile, []byte(chain.PEM()), os.ModePerm)
	if err != nil {
		return err
	}

	err = os.Rename(sc.newCertFile, sc.certFile)
	if err != nil {
		return err
	}
	err = os.Rename(sc.newKeyFile, sc.keyFile)
	if err != nil {
		return err
	}
	err = os.Remove(sc.newCsrFile)
	if err != nil {
		return err
	}

	return nil
}

func sanitizeFileStem(input string) string {
	input = strings.TrimSpace(input)
	if input == "" {
		return "certificate"
	}

	var b strings.Builder
	b.Grow(len(input))
	for _, r := range input {
		switch {
		case r >= 'a' && r <= 'z':
			b.WriteRune(r)
		case r >= 'A' && r <= 'Z':
			b.WriteRune(r)
		case r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == '.', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}

	stem := strings.Trim(b.String(), "._-")
	if stem == "" {
		return "certificate"
	}
	if len(stem) > 128 {
		stem = stem[:128]
	}
	return stem
}

func NewServerCertificate(baseDir string, fileStem string, issuer CA, dnsNames ...string) (sc ServerCertificate) {
	ctx, cancel := context.WithCancel(context.Background())

	baseDir = filepath.Clean(baseDir)
	fileStem = sanitizeFileStem(fileStem)
	filename := filepath.Join(baseDir, fileStem)

	result := &serverCertificate{
		cancel:      cancel,
		keyFile:     filename + ".key.pem",
		certFile:    filename + ".cert.pem",
		newKeyFile:  filename + ".new-key.pem",
		newCsrFile:  filename + ".new-csr.pem",
		newCertFile: filename + ".new-cert.pem",
		issuer:      issuer,
		dnsNames:    dnsNames,
	}

	go result.refreshLoop(ctx)

	return result
}
