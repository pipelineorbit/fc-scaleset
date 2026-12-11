package controller

import (
	"bytes"
	"crypto/sha256"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"regexp"
	"slices"
	"strings"

	"golang.org/x/crypto/bcrypt"
)

const maxWebSecretBytes = 4096

var bcryptHash = regexp.MustCompile(`^\$2[aby]\$[0-9]{2}\$[./A-Za-z0-9]{53}$`)

// webRuntime is prepared before the runtime configuration is published.
type webRuntime struct {
	password   []byte
	passwordID string
	tokenHash  [sha256.Size]byte
	hasToken   bool
	proxies    []netip.Prefix
	tls        *tls.Config
}

func readWebSecret(field, path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fileError(field, err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, fileError(field, err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("%s must be a private regular file", field)
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxWebSecretBytes+1))
	if err != nil {
		return nil, fileError(field, err)
	}
	if len(raw) > maxWebSecretBytes {
		return nil, fmt.Errorf("%s is too large", field)
	}
	return bytes.TrimSpace(raw), nil
}

// CheckFiles makes the checks of the files a configuration names that the
// controller makes on its start and that need no database: the web UI's
// password hash, metrics token and certificate, and the agent API's own
// certificate and key. LoadConfig checks only that they can be read.
func CheckFiles(cfg *Config) error {
	if _, err := prepareWeb(cfg.Web); err != nil {
		return err
	}
	if cfg.Agents.CertFile != "" {
		if _, err := (&certFiles{cert: cfg.Agents.CertFile, key: cfg.Agents.KeyFile}).get(); err != nil {
			return err
		}
	}
	return nil
}

func prepareWeb(cfg *WebConfig) (*webRuntime, error) {
	if cfg == nil {
		return nil, nil
	}
	hash, err := readWebSecret("web.passwordFile", cfg.PasswordFile)
	if err != nil {
		return nil, err
	}
	cost, err := bcrypt.Cost(hash)
	if err != nil || !bcryptHash.Match(hash) || cost < bcrypt.MinCost || cost > 14 {
		return nil, errors.New("web.passwordFile must contain a bcrypt hash with a cost of at most 14; use controller hash-password")
	}
	c := &webRuntime{password: hash, passwordID: fmt.Sprintf("%x", sha256.Sum256(hash))}
	if cfg.MetricsTokenFile != "" {
		token, err := readWebSecret("web.metricsTokenFile", cfg.MetricsTokenFile)
		if err != nil {
			return nil, err
		}
		if len(token) == 0 || slices.ContainsFunc(token, func(b byte) bool { return b <= ' ' || b >= 127 }) {
			return nil, errors.New("web.metricsTokenFile must contain a nonempty ASCII bearer token without whitespace")
		}
		c.tokenHash, c.hasToken = sha256.Sum256(token), true
	}
	for _, p := range cfg.TrustedProxies {
		prefix, err := netip.ParsePrefix(p)
		if err != nil {
			ip, err := netip.ParseAddr(p)
			if err != nil || ip.Zone() != "" {
				return nil, errors.New("web.trustedProxies must contain IP addresses or prefixes")
			}
			ip = ip.Unmap()
			prefix = netip.PrefixFrom(ip, ip.BitLen())
		}
		c.proxies = append(c.proxies, prefix)
	}
	if cfg.CertFile != "" {
		if err := bothOrNeither("web", cfg.CertFile, cfg.KeyFile); err != nil {
			return nil, err
		}
		cert, err := loadWebCertificate(cfg)
		if err != nil {
			return nil, err
		}
		c.tls = &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{cert}, NextProtos: []string{"http/1.1"}}
	} else if host, _, err := net.SplitHostPort(cfg.Listen); err != nil || (!webLoopback(cfg.Listen) && host != "localhost") {
		return nil, errors.New("web TLS is required unless web.listen is loopback")
	}
	return c, nil
}

func loadWebCertificate(cfg *WebConfig) (tls.Certificate, error) {
	// LoadX509KeyPair may include file paths in its errors.
	pair, err := tls.LoadX509KeyPair(cfg.CertFile, cfg.KeyFile)
	if err != nil {
		return tls.Certificate{}, fileError("the web listener's certificate and key", err)
	}
	return pair, nil
}

func webLoopback(address string) bool {
	host, _, err := net.SplitHostPort(address)
	return err == nil && net.ParseIP(host).IsLoopback()
}

func (c *webRuntime) trusts(ip netip.Addr) bool {
	for _, prefix := range c.proxies {
		if prefix.Contains(ip.Unmap()) || prefix.Contains(ip) {
			return true
		}
	}
	return false
}

// proxyClient walks backwards through the contiguous trusted proxies, never
// taking a client address from a prefix of the chain supplied by the client.
func (c *webRuntime) proxyClient(peer netip.Addr, forwarded string) netip.Addr {
	for forwarded != "" && c.trusts(peer) {
		last := strings.LastIndexByte(forwarded, ',')
		ip, err := netip.ParseAddr(strings.TrimSpace(forwarded[last+1:]))
		if err != nil || ip.Zone() != "" {
			break
		}
		peer = ip
		if last < 0 {
			break
		}
		forwarded = forwarded[:last]
	}
	return peer.Unmap()
}
