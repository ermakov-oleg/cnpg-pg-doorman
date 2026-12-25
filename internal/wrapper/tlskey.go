package wrapper

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"fmt"
)

// convertKeyPair checks that the certificate and the private key belong
// together and returns the key as PKCS#8 PEM: pg_doorman accepts only PKCS#8,
// while CNPG issues ECDSA keys in SEC1 PEM.
func convertKeyPair(certPEM, keyPEM []byte) ([]byte, error) {
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, fmt.Errorf("server certificate and key are not usable: %w", err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(pair.PrivateKey)
	if err != nil {
		return nil, fmt.Errorf("cannot convert TLS key to PKCS#8: %w", err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), nil
}
