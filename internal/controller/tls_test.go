package controller

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/pipelineorbit/fc-scaleset/internal/pki"
	"github.com/pipelineorbit/fc-scaleset/internal/store"
)

func openStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(context.Background(), t.TempDir(), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

func TestCAIsMadeOnceAndKept(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	st, err := store.Open(ctx, dir, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	first, err := loadCA(ctx, st)
	if err != nil {
		t.Fatal(err)
	}
	again, err := loadCA(ctx, st)
	if err != nil {
		t.Fatal(err)
	}
	if !first.Cert.Equal(again.Cert) {
		t.Fatal("a second load made another CA")
	}
	// The design's 10 years.
	if years := first.Cert.NotAfter.Sub(time.Now()).Hours() / 24 / 365; years < 9.9 || years > 10.1 {
		t.Fatalf("the CA is valid for %.1f years", years)
	}
	st.Close()

	// A restarted controller serves from the same CA, so agents still
	// trust it.
	st, err = store.Open(ctx, dir, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	_, caDER, err := agentTLS(ctx, st, AgentsConfig{URL: "https://ctl.example:8443"}, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	if string(caDER) != string(first.Cert.Raw) {
		t.Fatal("the CA changed across a restart")
	}
}

func TestAgentTLSServesTheURLsHost(t *testing.T) {
	st := openStore(t)
	conf, caDER, err := agentTLS(context.Background(), st, AgentsConfig{URL: "https://ctl.example:8443"}, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	if conf.MinVersion != tls.VersionTLS13 {
		t.Errorf("MinVersion = %x, want TLS 1.3", conf.MinVersion)
	}
	cert, err := conf.GetCertificate(&tls.ClientHelloInfo{})
	if err != nil {
		t.Fatal(err)
	}
	ca, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(ca)
	for _, host := range []string{"ctl.example", "localhost", "127.0.0.1", "::1"} {
		if _, err := cert.Leaf.Verify(x509.VerifyOptions{DNSName: host, Roots: roots}); err != nil {
			t.Errorf("%s: %v", host, err)
		}
	}
}

func TestServingCertIsRenewedBeforeItExpires(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	ca, err := pki.NewCA("test CA", now, caValidity)
	if err != nil {
		t.Fatal(err)
	}
	s := &servingCert{ca: ca, hosts: []string{"localhost"}, now: func() time.Time { return now }}
	first, _ := s.get()
	now = now.Add(servingValidity - renewBefore - time.Hour)
	if same, _ := s.get(); same != first {
		t.Fatal("renewed more than 30 days before expiry")
	}
	now = now.Add(2 * time.Hour)
	renewed, _ := s.get()
	if renewed == first || !renewed.Leaf.NotAfter.After(first.Leaf.NotAfter) {
		t.Fatal("not renewed within 30 days of expiry")
	}
}

func writePair(t *testing.T, dir, host string, mtime time.Time) {
	t.Helper()
	writePairAt(t, dir, host, mtime, mtime)
}

func writePairAt(t *testing.T, dir, host string, certTime, keyTime time.Time) {
	t.Helper()
	ca, err := pki.NewCA("operator CA", time.Now(), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := ca.Issue([]string{host}, time.Now(), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	certPEM, keyPEM := pemPair(t, cert)
	for name, f := range map[string]struct {
		data  []byte
		mtime time.Time
	}{"tls.crt": {certPEM, certTime}, "tls.key": {keyPEM, keyTime}} {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, f.data, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, f.mtime, f.mtime); err != nil {
			t.Fatal(err)
		}
	}
}

func TestCertFilesAreReloadedWhenTheyChange(t *testing.T) {
	dir := t.TempDir()
	start := time.Now().Add(-time.Hour)
	writePair(t, dir, "first.example", start)
	c := &certFiles{cert: filepath.Join(dir, "tls.crt"), key: filepath.Join(dir, "tls.key")}
	first, err := c.get()
	if err != nil {
		t.Fatal(err)
	}
	if first.Leaf.Subject.CommonName != "first.example" {
		t.Fatalf("served %s", first.Leaf.Subject.CommonName)
	}

	// Halfway through a renewal: a key that doesn't match yet. The last
	// good pair is still served.
	if err := os.WriteFile(c.key, []byte("not a key"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := c.get(); err != nil || got != first {
		t.Fatalf("got %v, %v; want the last good certificate", got, err)
	}

	writePair(t, dir, "second.example", start.Add(time.Minute))
	got, err := c.get()
	if err != nil {
		t.Fatal(err)
	}
	if got.Leaf.Subject.CommonName != "second.example" {
		t.Fatalf("served %s after the files changed", got.Leaf.Subject.CommonName)
	}
}

func TestCertFilesSeeEveryReplacement(t *testing.T) {
	dir := t.TempDir()
	start := time.Now().Add(-time.Hour)
	// The key's time is later than the certificate's.
	writePairAt(t, dir, "first.example", start, start.Add(10*time.Minute))
	c := &certFiles{cert: filepath.Join(dir, "tls.crt"), key: filepath.Join(dir, "tls.key")}
	if _, err := c.get(); err != nil {
		t.Fatal(err)
	}
	// A new pair whose newest time is the same as before.
	writePairAt(t, dir, "second.example", start.Add(5*time.Minute), start.Add(10*time.Minute))
	if got, _ := c.get(); got.Leaf.Subject.CommonName != "second.example" {
		t.Fatalf("served %s after the certificate changed", got.Leaf.Subject.CommonName)
	}
	// A pair restored with older times.
	writePair(t, dir, "third.example", start.Add(-24*time.Hour))
	if got, _ := c.get(); got.Leaf.Subject.CommonName != "third.example" {
		t.Fatalf("served %s after older files replaced it", got.Leaf.Subject.CommonName)
	}
}

func TestAgentTLSWithTheOperatorsCertificate(t *testing.T) {
	dir := t.TempDir()
	writePair(t, dir, "ctl.example", time.Now())
	cfg := AgentsConfig{URL: "https://ctl.example", CertFile: filepath.Join(dir, "tls.crt"), KeyFile: filepath.Join(dir, "tls.key")}
	conf, caDER, err := agentTLS(context.Background(), openStore(t), cfg, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	if caDER != nil {
		t.Error("join tokens would carry the controller's CA while the operator's certificate is served")
	}
	if _, err := conf.GetCertificate(&tls.ClientHelloInfo{}); err != nil {
		t.Fatal(err)
	}

	cfg.KeyFile = filepath.Join(dir, "missing.key")
	if _, _, err := agentTLS(context.Background(), openStore(t), cfg, time.Now); err == nil {
		t.Fatal("a missing key file was accepted")
	}
}

func pemPair(t *testing.T, cert tls.Certificate) (certPEM, keyPEM []byte) {
	t.Helper()
	for _, der := range cert.Certificate {
		certPEM = append(certPEM, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})...)
	}
	key, err := x509.MarshalPKCS8PrivateKey(cert.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	return certPEM, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key})
}

func tlsConfig(roots *x509.CertPool) *tls.Config {
	return &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS13}
}
