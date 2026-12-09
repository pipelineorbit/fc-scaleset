package controller

import (
	"context"
	"crypto/tls"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/pipelineorbit/fc-scaleset/internal/pki"
	"github.com/pipelineorbit/fc-scaleset/internal/store"
	"github.com/pipelineorbit/fc-scaleset/internal/store/db"
)

const (
	// caValidity is the design's 10 years (docs/design/04-agent-protocol.md).
	caValidity      = 10 * 365 * 24 * time.Hour
	servingValidity = 365 * 24 * time.Hour
	// renewBefore is how long before it expires the serving certificate is
	// replaced, without a restart.
	renewBefore = 30 * 24 * time.Hour
)

// loadCA returns the controller's CA, making it the first time. It's kept
// in the database: replacing it would orphan every agent.
func loadCA(ctx context.Context, st *store.Store) (*pki.CA, error) {
	row, err := st.Read.GetCA(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		ca, err := pki.NewCA("fc-scaleset controller CA", time.UnixMilli(st.Now()), caValidity)
		if err != nil {
			return nil, err
		}
		key, err := ca.KeyPEM()
		if err != nil {
			return nil, err
		}
		if err := st.Tx(ctx, func(q *db.Queries) error {
			return q.InsertCA(ctx, db.InsertCAParams{Certificate: string(ca.CertPEM()), PrivateKey: string(key), CreatedAt: st.Now()})
		}); err != nil {
			return nil, fmt.Errorf("failed to save the controller's CA: %w", err)
		}
		return ca, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to read the controller's CA: %w", err)
	}
	return pki.ParseCA([]byte(row.Certificate), []byte(row.PrivateKey))
}

// agentTLS is the agent API's TLS configuration, and the CA certificate
// (DER) join tokens carry: nil when the operator's own certificate is
// served, which agents check against the system's roots or their caFile.
func agentTLS(ctx context.Context, st *store.Store, cfg AgentsConfig, now func() time.Time) (*tls.Config, []byte, error) {
	conf := &tls.Config{MinVersion: tls.VersionTLS13}
	if cfg.CertFile != "" {
		files := &certFiles{cert: cfg.CertFile, key: cfg.KeyFile}
		cert, err := files.get()
		if err != nil {
			return nil, nil, err
		}
		// Freeze the validated pair. Only a successful whole-file reload
		// publishes renewed operator certificates.
		conf.GetCertificate = func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return cert, nil }
		return conf, nil, nil
	}
	ca, err := loadCA(ctx, st)
	if err != nil {
		return nil, nil, err
	}
	u, err := url.Parse(cfg.URL)
	if err != nil {
		return nil, nil, err
	}
	hosts := []string{u.Hostname()}
	for _, h := range []string{"localhost", "127.0.0.1", "::1"} {
		if !slices.Contains(hosts, h) {
			hosts = append(hosts, h)
		}
	}
	issuer := &servingCert{ca: ca, hosts: hosts, now: now}
	if _, err := issuer.get(); err != nil {
		return nil, nil, err
	}
	conf.GetCertificate = func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return issuer.get() }
	return conf, ca.Cert.Raw, nil
}

// servingCert is a certificate from the controller's CA, issued again 30
// days before it expires.
type servingCert struct {
	ca    *pki.CA
	hosts []string
	now   func() time.Time

	mu   sync.Mutex
	cert *tls.Certificate
}

func (s *servingCert) get() (*tls.Certificate, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if s.cert == nil || now.After(s.cert.Leaf.NotAfter.Add(-renewBefore)) {
		cert, err := s.ca.Issue(s.hosts, now, servingValidity)
		if err != nil {
			return nil, err
		}
		s.cert = &cert
	}
	return s.cert, nil
}

// certFiles is the operator's certificate, read again when either file
// changes, so a renewed one is served without a restart.
type certFiles struct {
	cert, key string

	mu     sync.Mutex
	loaded *tls.Certificate
	// seen is the files as they were when loaded was read.
	seen [2]os.FileInfo
}

// sameFile reports whether a file is unchanged: the same file (not one
// renamed over it), size and modification time.
func sameFile(a, b os.FileInfo) bool {
	return a != nil && b != nil && os.SameFile(a, b) && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime())
}

func (c *certFiles) get() (*tls.Certificate, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	// Stat before reading: a change made during the read is seen next
	// time.
	var now [2]os.FileInfo
	for i, f := range []string{c.cert, c.key} {
		info, err := os.Stat(f)
		if err != nil {
			if c.loaded != nil {
				return c.loaded, nil
			}
			return nil, fileError("the agent API's certificate", err)
		}
		now[i] = info
	}
	if c.loaded != nil && sameFile(c.seen[0], now[0]) && sameFile(c.seen[1], now[1]) {
		return c.loaded, nil
	}
	cert, err := tls.LoadX509KeyPair(c.cert, c.key)
	if err != nil {
		if c.loaded != nil {
			// Halfway through a renewal, say: keep serving the last good
			// one, and try again at the next handshake.
			return c.loaded, nil
		}
		return nil, fileError("the agent API's certificate", err)
	}
	c.loaded, c.seen = &cert, now
	return c.loaded, nil
}
