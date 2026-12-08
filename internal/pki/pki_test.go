package pki

import (
	"crypto/ecdsa"
	"crypto/x509"
	"encoding/pem"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCAIssuesVerifiableCertificates(t *testing.T) {
	now := time.Now()
	ca, err := NewCA("ca", now, time.Hour)
	require.NoError(t, err)
	assert.True(t, ca.Cert.IsCA)

	cert, err := ca.Issue([]string{"ctl.example.com", "10.0.0.5"}, now, time.Hour)
	require.NoError(t, err)
	assert.Equal(t, []string{"ctl.example.com"}, cert.Leaf.DNSNames)
	require.Len(t, cert.Leaf.IPAddresses, 1)
	assert.Equal(t, "10.0.0.5", cert.Leaf.IPAddresses[0].String())

	roots := x509.NewCertPool()
	roots.AddCert(ca.Cert)
	for _, host := range []string{"ctl.example.com", "10.0.0.5"} {
		_, err = cert.Leaf.Verify(x509.VerifyOptions{DNSName: host, Roots: roots})
		assert.NoError(t, err, host)
	}
	_, err = cert.Leaf.Verify(x509.VerifyOptions{DNSName: "other.example.com", Roots: roots})
	assert.Error(t, err)

	_, err = ca.Issue(nil, now, time.Hour)
	assert.Error(t, err)
}

func TestParseCA(t *testing.T) {
	now := time.Now()
	ca, err := NewCA("ca", now, time.Hour)
	require.NoError(t, err)
	keyPEM, err := ca.KeyPEM()
	require.NoError(t, err)

	back, err := ParseCA(ca.CertPEM(), keyPEM)
	require.NoError(t, err)
	assert.True(t, back.Cert.Equal(ca.Cert))
	assert.True(t, back.Key.Equal(ca.Key))

	other, err := NewCA("other", now, time.Hour)
	require.NoError(t, err)
	_, err = ParseCA(other.CertPEM(), keyPEM)
	assert.ErrorContains(t, err, "doesn't match")
	_, err = ParseCA([]byte("junk"), keyPEM)
	assert.Error(t, err)

	// A serving certificate and its key aren't a CA.
	leaf, err := ca.Issue([]string{"ctl"}, now, time.Hour)
	require.NoError(t, err)
	leafKey, err := x509.MarshalECPrivateKey(leaf.PrivateKey.(*ecdsa.PrivateKey))
	require.NoError(t, err)
	_, err = ParseCA(
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leaf.Leaf.Raw}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: leafKey}),
	)
	assert.ErrorContains(t, err, "isn't a CA")
}
