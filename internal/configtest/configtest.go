// Package configtest checks rendered configs with the real pg_doorman binary
// in the plugin, before they reach any pod.
package configtest

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/ermakov-oleg/cnpg-pg-doorman/internal/wrapper"
)

// Tester runs pg_doorman --test-config on rendered configs.
type Tester struct {
	dir  string
	test wrapper.ConfigTester
	// accepted holds the hashes of accepted configs: reconciles repeat with an
	// unchanged config.
	accepted sync.Map
}

// New creates a Tester that keeps its files in a new directory under
// os.TempDir. The configs carry passwords, so that should be a memory volume.
func New(binary string) (*Tester, error) {
	dir, err := os.MkdirTemp("", "configtest-")
	if err != nil {
		return nil, err
	}
	t := &Tester{dir: dir, test: wrapper.NewBinaryConfigTester(binary)}
	if err := t.writeKeyPair(); err != nil {
		return nil, fmt.Errorf("creating the test certificate: %w", err)
	}
	return t, nil
}

func (t *Tester) certPath() string { return filepath.Join(t.dir, "tls.crt") }
func (t *Tester) keyPath() string  { return filepath.Join(t.dir, "tls.key") }

// Test returns an error that wraps wrapper.ErrConfigRejected when pg_doorman
// does not accept the config.
func (t *Tester) Test(ctx context.Context, config []byte) error {
	sum := sha256.Sum256(config)
	if _, ok := t.accepted.Load(sum); ok {
		return nil
	}

	// pg_doorman loads the certificate too, but the paths in the config exist
	// only in the sidecar.
	config = bytes.ReplaceAll(config, []byte(wrapper.RuntimeTLSCertPath), []byte(t.certPath()))
	config = bytes.ReplaceAll(config, []byte(wrapper.ConvertedTLSKeyPath), []byte(t.keyPath()))

	// CreateTemp uses mode 0600. pg_doorman needs the extension to detect YAML.
	f, err := os.CreateTemp(t.dir, "*.yaml")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(f.Name()) }()
	_, err = f.Write(config)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}

	if err := t.test(ctx, f.Name()); err != nil {
		return err
	}
	t.accepted.Store(sum, struct{}{})
	return nil
}

func (t *Tester) writeKeyPair() error {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "pg-doorman-config-test"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().AddDate(10, 0, 0),
	}
	cert, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		return err
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return err
	}
	if err := os.WriteFile(t.certPath(), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert}), 0o600); err != nil {
		return err
	}
	return os.WriteFile(t.keyPath(), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0o600)
}
