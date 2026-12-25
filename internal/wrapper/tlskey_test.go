package wrapper

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"math/big"
	"testing"
	"time"
)

func pemBlock(blockType string, der []byte) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: blockType, Bytes: der})
}

func selfSigned(t *testing.T, key crypto.Signer) []byte {
	t.Helper()
	template := &x509.Certificate{SerialNumber: big.NewInt(1), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, template, template, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	return pemBlock("CERTIFICATE", der)
}

// newKeyPair returns a certificate with its key in SEC1 PEM, as CNPG issues it.
func newKeyPair(t *testing.T) (certPEM, keyPEM []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return selfSigned(t, key), pemBlock("EC PRIVATE KEY", der)
}

func assertPKCS8Pair(t *testing.T, certPEM, keyPEM []byte) {
	t.Helper()
	block, _ := pem.Decode(keyPEM)
	if block == nil || block.Type != "PRIVATE KEY" {
		t.Fatalf("expected a PKCS#8 PRIVATE KEY block, got %+v", block)
	}
	if _, err := x509.ParsePKCS8PrivateKey(block.Bytes); err != nil {
		t.Fatalf("result is not valid PKCS#8: %v", err)
	}
	if _, err := tls.X509KeyPair(certPEM, keyPEM); err != nil {
		t.Fatalf("converted key does not match the certificate: %v", err)
	}
}

func TestConvertKeyPair(t *testing.T) {
	ecCert, ecKey := newKeyPair(t)

	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	pkcs8, err := x509.MarshalPKCS8PrivateKey(rsaKey)
	if err != nil {
		t.Fatal(err)
	}

	for name, tc := range map[string]struct{ cert, key []byte }{
		"SEC1":   {ecCert, ecKey},
		"PKCS#1": {selfSigned(t, rsaKey), pemBlock("RSA PRIVATE KEY", x509.MarshalPKCS1PrivateKey(rsaKey))},
		"PKCS#8": {selfSigned(t, rsaKey), pemBlock("PRIVATE KEY", pkcs8)},
	} {
		t.Run(name, func(t *testing.T) {
			out, err := convertKeyPair(tc.cert, tc.key)
			if err != nil {
				t.Fatal(err)
			}
			assertPKCS8Pair(t, tc.cert, out)
		})
	}
}

func TestConvertKeyPairRejectsMismatch(t *testing.T) {
	cert, _ := newKeyPair(t)
	_, otherKey := newKeyPair(t)

	if _, err := convertKeyPair(cert, otherKey); err == nil {
		t.Error("a key of another certificate must be rejected")
	}
	if _, err := convertKeyPair(cert, nil); err == nil {
		t.Error("an empty key must be rejected")
	}
}
