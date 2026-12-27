package pki

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/dueckminor/home-assistant-addons/go/utils/crypto"
	cryptorand "github.com/dueckminor/home-assistant-addons/go/utils/crypto/rand"
	"software.sslmate.com/src/go-pkcs12"
)

type IssuedCert struct {
	Name     string    `json:"name"`
	Serial   string    `json:"serial"` // hex
	IssuedAt time.Time `json:"issued_at"`
}

type ClientCA struct {
	mu      sync.RWMutex
	dataDir string
	name    string
	key     crypto.PrivateKey
	cert    *x509.Certificate
	pool    *x509.CertPool
	issued  []IssuedCert
}

// previousCAPattern matches archived CA files: ca.previous-<timestamp>.cert.pem
// (and .key.pem). Archived CA certificates stay trusted, so client
// certificates issued by a previous CA remain valid after a CA rotation.
const previousCAPattern = "ca.previous-*.cert.pem"

// NewClientCA loads the client CA from dataDir or creates it. If an existing
// CA key is not ECDSA P-384 (e.g. an old RSA CA), the CA is rotated: the old
// CA files are archived and a new P-384 CA is created for issuing. The old CA
// certificate stays in the trust pool.
func NewClientCA(dataDir, name string) (*ClientCA, error) {
	if err := os.MkdirAll(dataDir, 0700); err != nil {
		return nil, err
	}

	ca := &ClientCA{dataDir: dataDir, name: name}

	keyFile := filepath.Join(dataDir, "ca.key.pem")
	certFile := filepath.Join(dataDir, "ca.cert.pem")

	key, err := crypto.ReadPrivateKey(keyFile)
	switch {
	case err == nil && isP384Key(key):
		// current CA key is fine
	case err == nil:
		fmt.Println("Client CA key is not ECDSA P-384, rotating the client CA (the old CA stays trusted)")
		if err := archiveCA(keyFile, certFile); err != nil {
			return nil, err
		}
		key = nil
	case os.IsNotExist(err):
		// A certificate without its key can't issue anything, but may
		// have signed client certificates: keep trusting it.
		if err := archiveCA("", certFile); err != nil {
			return nil, err
		}
		key = nil
	default:
		return nil, err
	}
	if key == nil {
		key, err = crypto.CreateECPrivateKeyFile(keyFile)
		if err != nil {
			return nil, err
		}
	}
	ca.key = key

	certData, err := os.ReadFile(certFile)
	if err != nil {
		if !os.IsNotExist(err) {
			return nil, err
		}
		cert, err := ca.createCACert()
		if err != nil {
			return nil, err
		}
		certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw})
		if err := os.WriteFile(certFile, certPEM, 0600); err != nil {
			return nil, err
		}
		ca.cert = cert
	} else {
		block, _ := pem.Decode(certData)
		if block == nil {
			return nil, fmt.Errorf("%s: no PEM data", certFile)
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, err
		}
		ca.cert = cert
	}

	ca.pool = x509.NewCertPool()
	ca.pool.AddCert(ca.cert)
	if err := ca.addPreviousCAs(); err != nil {
		return nil, err
	}

	return ca, nil
}

// archiveCA renames the given CA key and certificate files (if they exist) to
// ca.previous-<timestamp>.{key,cert}.pem. An empty keyFile is skipped.
func archiveCA(keyFile, certFile string) error {
	stamp := time.Now().UTC().Format("20060102-150405")
	dir := filepath.Dir(certFile)
	for _, f := range []struct{ src, suffix string }{
		{keyFile, "key"},
		{certFile, "cert"},
	} {
		if f.src == "" {
			continue
		}
		dst := filepath.Join(dir, "ca.previous-"+stamp+"."+f.suffix+".pem")
		if err := os.Rename(f.src, dst); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

// addPreviousCAs adds all archived, still valid CA certificates to the pool.
func (ca *ClientCA) addPreviousCAs() error {
	files, err := filepath.Glob(filepath.Join(ca.dataDir, previousCAPattern))
	if err != nil {
		return err
	}
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			return err
		}
		block, _ := pem.Decode(data)
		if block == nil {
			fmt.Println("ignoring previous client CA without PEM data:", file)
			continue
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			fmt.Println("ignoring unparsable previous client CA:", file, err)
			continue
		}
		if time.Now().After(cert.NotAfter) {
			fmt.Println("ignoring expired previous client CA:", file)
			continue
		}
		ca.pool.AddCert(cert)
	}
	return nil
}

// randomSerial returns a random, positive 128 bit certificate serial number.
func randomSerial() (*big.Int, error) {
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, err
	}
	return serial.Add(serial, big.NewInt(1)), nil
}

func (ca *ClientCA) createCACert() (*x509.Certificate, error) {
	serial, err := randomSerial()
	if err != nil {
		return nil, err
	}
	template := &x509.Certificate{
		SerialNumber: serial,
		Subject: pkix.Name{
			CommonName: "Gateway Client CA (" + ca.name + ") " + time.Now().UTC().Format("2006-01"),
		},
		NotBefore:             time.Now().Add(-1 * time.Minute),
		NotAfter:              time.Now().Add(10 * 365 * 24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	certDER, err := x509.CreateCertificate(rand.Reader, template, template, ca.key.Public(), ca.key)
	if err != nil {
		return nil, err
	}
	return x509.ParseCertificate(certDER)
}

// Pool returns the x509 cert pool containing the CA certificate, for use in TLS ClientCAs.
func (ca *ClientCA) Pool() *x509.CertPool {
	return ca.pool
}

// CACertPEM returns the CA certificate in PEM format.
func (ca *ClientCA) CACertPEM() string {
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.cert.Raw}))
}

// IssueClientCert generates a new client certificate signed by this CA.
// Returns the PKCS#12 bundle bytes, a one-time password to protect it, and any error.
func (ca *ClientCA) IssueClientCert(name string) (pfxData []byte, password string, err error) {
	clientKey, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		return nil, "", err
	}

	serial, err := randomSerial()
	if err != nil {
		return nil, "", err
	}
	template := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: name},
		NotBefore:    time.Now().Add(-1 * time.Minute),
		NotAfter:     time.Now().Add(2 * 365 * 24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}

	certDER, err := x509.CreateCertificate(rand.Reader, template, ca.cert, &clientKey.PublicKey, ca.key)
	if err != nil {
		return nil, "", err
	}
	clientCert, err := x509.ParseCertificate(certDER)
	if err != nil {
		return nil, "", err
	}

	password, err = cryptorand.GetString(12)
	if err != nil {
		return nil, "", err
	}

	pfxData, err = pkcs12.Legacy.Encode(clientKey, clientCert, []*x509.Certificate{ca.cert}, password)
	if err != nil {
		return nil, "", err
	}

	ca.mu.Lock()
	ca.issued = append(ca.issued, IssuedCert{
		Name:     name,
		Serial:   serial.Text(16),
		IssuedAt: time.Now(),
	})
	ca.mu.Unlock()

	return pfxData, password, nil
}

// IssuedCerts returns a snapshot of all issued client certificates.
func (ca *ClientCA) IssuedCerts() []IssuedCert {
	ca.mu.RLock()
	defer ca.mu.RUnlock()
	result := make([]IssuedCert, len(ca.issued))
	copy(result, ca.issued)
	return result
}
