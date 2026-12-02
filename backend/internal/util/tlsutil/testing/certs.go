// Package tlsutil_testing generates throwaway certificates for TLS tests.
package tlsutil_testing

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// CA is a throwaway certificate authority; CertFile is its PEM certificate.
type CA struct {
	CertFile string
	cert     *x509.Certificate
	key      *ecdsa.PrivateKey
}

// WriteSelfSignedCert writes a self-signed certificate and key valid for
// hosts (IP addresses or DNS names) into dir as <name>.crt / <name>.key.
// The certificate is its own CA, so certFile also serves as a CA file.
func WriteSelfSignedCert(t *testing.T, dir, name string, hosts ...string) (certFile, keyFile string) {
	t.Helper()
	template := certTemplate(t, name, hosts)
	template.KeyUsage |= x509.KeyUsageCertSign
	template.IsCA = true
	key := newKey(t)
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)
	return writePair(t, dir, name, der, key)
}

// WriteCA writes a CA certificate and key into dir as <name>.crt / <name>.key.
func WriteCA(t *testing.T, dir, name string) *CA {
	t.Helper()
	template := certTemplate(t, name, nil)
	template.KeyUsage = x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature
	template.ExtKeyUsage = nil
	template.IsCA = true
	key := newKey(t)
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	certFile, _ := writePair(t, dir, name, der, key)
	return &CA{CertFile: certFile, cert: cert, key: key}
}

// WriteSignedCert writes a certificate signed by the CA, valid for hosts,
// for both server and client auth (a NATS route is both).
func (ca *CA) WriteSignedCert(t *testing.T, dir, name string, hosts ...string) (certFile, keyFile string) {
	t.Helper()
	template := certTemplate(t, name, hosts)
	template.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth}
	key := newKey(t)
	der, err := x509.CreateCertificate(rand.Reader, template, ca.cert, &key.PublicKey, ca.key)
	require.NoError(t, err)
	return writePair(t, dir, name, der, key)
}

func certTemplate(t *testing.T, name string, hosts []string) *x509.Certificate {
	t.Helper()
	var ips []net.IP
	var dnsNames []string
	for _, host := range hosts {
		if ip := net.ParseIP(host); ip != nil {
			ips = append(ips, ip)
		} else {
			dnsNames = append(dnsNames, host)
		}
	}
	serial, err := rand.Int(rand.Reader, big.NewInt(1<<62))
	require.NoError(t, err)
	now := time.Now().UTC()
	return &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: name},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IPAddresses:           ips,
		DNSNames:              dnsNames,
	}
}

func newKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	return key
}

func writePair(t *testing.T, dir, name string, der []byte, key *ecdsa.PrivateKey) (certFile, keyFile string) {
	t.Helper()
	keyDER, err := x509.MarshalECPrivateKey(key)
	require.NoError(t, err)
	certFile = filepath.Join(dir, name+".crt")
	keyFile = filepath.Join(dir, name+".key")
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	require.NoError(t, os.WriteFile(certFile, certPEM, 0o600))
	require.NoError(t, os.WriteFile(keyFile, keyPEM, 0o600))
	return certFile, keyFile
}
