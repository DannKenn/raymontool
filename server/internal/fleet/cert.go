package fleet

import (
	"crypto/mldsa"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"math/big"
	"os"
	"path/filepath"
	"time"
)

const (
	certFile = "agent-tls.crt"
	keyFile  = "agent-tls.key"
)

// Identity is the agent listener's certificate.
type Identity struct {
	Certificate tls.Certificate
	CertPEM     []byte // public; agents download it
	Pin         string // SHA-256 of the certificate (DER); agents check the download against it
	// Created says why this load made a new certificate, "" if it read one.
	// The caller logs it: agents paired with another pin stop connecting.
	Created string
}

// TLSConfig is the agent listener's configuration.
//
// note: TLS 1.3 with a single post-quantum hybrid key exchange, no fallback.
// why: the only clients are agents built from this repository.
func (id *Identity) TLSConfig() *tls.Config {
	return &tls.Config{
		MinVersion:       tls.VersionTLS13,
		CurvePreferences: []tls.CurveID{tls.SecP384r1MLKEM1024},
		Certificates:     []tls.Certificate{id.Certificate},
	}
}

// LoadIdentity reads the certificate from dir, creating it on first run.
//
// note: an existing certificate is never regenerated; a half-present pair and an
// empty certificate file are errors. Only a missing file counts as a first run
// (writeFileAtomic never leaves an empty one).
// why: every agent pins it, so a silent replacement would cut all of them off.
func LoadIdentity(dir string) (*Identity, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("open certificate directory: %w", err)
	}
	// note: the only defer; every read and write below goes through root.
	defer func() { _ = root.Close() }()

	certPEM, certErr := root.ReadFile(certFile)
	keyPEM, keyErr := root.ReadFile(keyFile)
	if certErr == nil && len(certPEM) == 0 {
		return nil, fmt.Errorf("certificate %s is empty: restore it, or delete it to create a new one and pair every agent again", filepath.Join(dir, certFile))
	}
	var firstRun bool
	var created string
	if errors.Is(certErr, fs.ErrNotExist) {
		// note: Lstat, not the read error.
		// why: a dangling symlink also reads as "not exist", but it is someone's
		// configuration and must not be replaced by a new certificate.
		_, err := root.Lstat(certFile)
		firstRun = errors.Is(err, fs.ErrNotExist)
	}
	if firstRun {
		created = "no certificate"
		if keyErr == nil {
			created = "certificate missing, existing key replaced"
		}
		if certPEM, keyPEM, err = createCertificate(root); err != nil {
			return nil, err
		}
	} else if err := errors.Join(certErr, keyErr); err != nil {
		return nil, fmt.Errorf("read certificate: %w", err)
	}
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, fmt.Errorf("load certificate: %w", err)
	}
	sum := sha256.Sum256(cert.Certificate[0])
	return &Identity{Certificate: cert, CertPEM: certPEM, Pin: hex.EncodeToString(sum[:]), Created: created}, nil
}

// writeFileAtomic puts data into name so that a crash leaves either the old
// state or the whole file.
//
// note: temporary file, fsync, rename, fsync of the directory.
// why: a truncated certificate or key would stop every later start.
func writeFileAtomic(root *os.Root, name string, data []byte) error {
	tmp := name + ".tmp"
	// note: left over from an interrupted write.
	if err := root.Remove(tmp); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove stale file: %w", err)
	}
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("create: %w", err)
	}
	_, err = f.Write(data)
	// note: arguments are evaluated in order, so Sync happens before Close.
	if err := errors.Join(err, f.Sync(), f.Close()); err != nil {
		return fmt.Errorf("write: %w", err)
	}
	if err := root.Rename(tmp, name); err != nil {
		return fmt.Errorf("rename: %w", err)
	}
	dir, err := root.Open(".")
	if err != nil {
		return fmt.Errorf("open directory: %w", err)
	}
	if err := errors.Join(dir.Sync(), dir.Close()); err != nil {
		return fmt.Errorf("sync directory: %w", err)
	}
	return nil
}

// createCertificate writes a self-signed ML-DSA-87 certificate. The key is
// written first: the certificate's presence marks a complete pair.
func createCertificate(root *os.Root) (certPEM, keyPEM []byte, err error) {
	key, err := mldsa.GenerateKey(mldsa.MLDSA87())
	if err != nil {
		return nil, nil, fmt.Errorf("generate key: %w", err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: ServerName},
		DNSNames:     []string{ServerName},
		NotBefore:    time.Now().Add(-24 * time.Hour),
		NotAfter:     time.Now().AddDate(20, 0, 0),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, key.Public(), key)
	if err != nil {
		return nil, nil, fmt.Errorf("create certificate: %w", err)
	}
	pkcs8, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, nil, fmt.Errorf("encode key: %w", err)
	}
	certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM = pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8})
	if err := writeFileAtomic(root, keyFile, keyPEM); err != nil {
		return nil, nil, fmt.Errorf("write key: %w", err)
	}
	if err := writeFileAtomic(root, certFile, certPEM); err != nil {
		return nil, nil, fmt.Errorf("write certificate: %w", err)
	}
	return certPEM, keyPEM, nil
}
