package controller

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"golang.org/x/crypto/bcrypt"

	"github.com/pipelineorbit/fc-scaleset/internal/store"
	"github.com/pipelineorbit/fc-scaleset/internal/store/db"
	"github.com/pipelineorbit/fc-scaleset/web"
)

const (
	sessionCookie = "fcs_session"
	sessionIdle   = 12 * time.Hour
	sessionLife   = 7 * 24 * time.Hour
	loginWindow   = 5 * time.Minute
	loginLimit    = 5
	maxLoginKeys  = 4096
)

type webListener struct {
	net.Listener
	reloads *configReloader
}

func (l webListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	if config := l.reloads.current.Load().web.tls; config != nil {
		return tls.Server(conn, &tls.Config{
			MinVersion: tls.VersionTLS13,
			GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
				if current := l.reloads.current.Load().web.tls; current != nil {
					return current, nil
				}
				return nil, errors.New("web TLS is disabled")
			},
		}), nil
	}
	return conn, nil
}

func webExpiries(current *runtimeConfig) map[string]time.Time {
	out := map[string]time.Time{}
	if len(current.caDER) != 0 {
		if ca, err := x509.ParseCertificate(current.caDER); err == nil {
			out["ca"] = ca.NotAfter
		}
	}
	if pair, err := current.tls.GetCertificate(&tls.ClientHelloInfo{}); err == nil && pair.Leaf != nil {
		out["agents"] = pair.Leaf.NotAfter
	}
	if current.web != nil && current.web.tls != nil {
		out["web"] = current.web.tls.Certificates[0].Leaf.NotAfter
	}
	return out
}

func healthRoutes(handle func(string, func(http.ResponseWriter, *http.Request)), st *store.Store) {
	handle("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	handle("/readyz", func(w http.ResponseWriter, r *http.Request) {
		if _, err := st.Read.CurrentRevision(r.Context()); err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
}

type webServer struct {
	reloads *configReloader
	store   *store.Store
	checks  chan struct{}
	loginMu sync.Mutex
	logins  map[netip.Addr]loginAttempts
	pruneAt time.Time
}

type loginAttempts struct {
	until time.Time
	count int
}

func newWebServer(reloads *configReloader, d webDataDeps) *http.Server {
	s := &webServer{reloads: reloads, store: d.store, checks: make(chan struct{}, 2), logins: map[netip.Addr]loginAttempts{}}
	r := chi.NewRouter()
	r.Use(webHeaders)
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
			defer cancel()
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	})
	healthRoutes(func(p string, h func(http.ResponseWriter, *http.Request)) { r.Get(p, h) }, d.store)
	metrics := newWebMetrics(d)
	r.Get("/metrics", s.authorize(metrics, true).ServeHTTP)
	r.Route("/api/v1", func(r chi.Router) {
		r.Post("/session", s.signIn)
		r.Delete("/session", s.authorize(http.HandlerFunc(s.signOut), false).ServeHTTP)
		r.Group(func(r chi.Router) {
			r.Use(func(next http.Handler) http.Handler { return s.authorize(next, false) })
			mountWebData(r, d)
		})
	})
	r.Handle("/api", http.NotFoundHandler())
	r.Handle("/api/*", http.NotFoundHandler())
	r.Get("/*", webAssets(web.Assets()))
	return &http.Server{
		Handler: r, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second,
		WriteTimeout: 30 * time.Second, IdleTimeout: time.Minute, MaxHeaderBytes: 16 << 10,
		ErrorLog: log.New(slogWriter{d.logger.With("component", "web")}, "", 0),
	}
}

func webHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", "default-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'; object-src 'none'")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}

func webAssets(assets fs.FS) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if assets == nil {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			io.WriteString(w, `<!doctype html><html lang="en"><meta charset="utf-8"><title>fc-scaleset</title><h1>Web UI not built in</h1><p>This binary serves the JSON API and metrics. Use a build with the <code>ui</code> tag for the dashboard.</p></html>`)
			return
		}
		name := "index.html"
		hashed := strings.HasPrefix(r.URL.Path, "/assets/")
		if hashed {
			name = strings.TrimPrefix(r.URL.Path, "/")
		}
		body, err := fs.ReadFile(assets, name)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", mime.TypeByExtension(path.Ext(name)))
		if hashed {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		}
		_, _ = w.Write(body)
	}
}

func webError(w http.ResponseWriter, status int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": http.StatusText(status)})
}

func webJSON(r *http.Request) bool {
	kind, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	return err == nil && kind == "application/json"
}

// webClient reports the effective client, HTTPS status, and whether this
// transport can carry a password or cookie. Plain HTTP is local only.
func webClient(c *webRuntime, r *http.Request) (netip.Addr, bool, bool) {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return netip.Addr{}, false, false
	}
	peer, err := netip.ParseAddr(host)
	if err != nil {
		return netip.Addr{}, false, false
	}
	client, secure := peer.Unmap(), r.TLS != nil
	if c.trusts(peer) {
		chain := strings.Join(r.Header.Values("X-Forwarded-For"), ",")
		scheme := r.Header.Values("X-Forwarded-Proto")
		client = c.proxyClient(peer, chain)
		if len(scheme) != 0 {
			// Don't accept an appended list containing untrusted values.
			if len(scheme) != 1 || scheme[0] != "https" {
				return client, false, false
			}
			secure = true
		} else if chain != "" && !secure {
			return client, false, false
		}
	}
	if r.TLS == nil && c.tls != nil {
		return client, secure, false
	}
	if !secure {
		addr, _ := r.Context().Value(http.LocalAddrContextKey).(net.Addr)
		if addr == nil || !webLoopback(addr.String()) || !peer.IsLoopback() || !client.IsLoopback() {
			return client, false, false
		}
		// Don't make the local UI available under an arbitrary DNS name.
		host := r.Host
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		if !strings.EqualFold(host, "localhost") && !net.ParseIP(strings.Trim(host, "[]")).IsLoopback() {
			return client, false, false
		}
	}
	return client, secure, true
}

func (s *webServer) allowLogin(ip netip.Addr, now time.Time) (loginAttempts, time.Duration) {
	s.loginMu.Lock()
	defer s.loginMu.Unlock()
	if !now.Before(s.pruneAt) {
		for ip, attempts := range s.logins {
			if !now.Before(attempts.until) {
				delete(s.logins, ip)
			}
		}
		s.pruneAt = now.Add(time.Minute)
	}
	a := s.logins[ip]
	if !now.Before(a.until) {
		if _, exists := s.logins[ip]; !exists && len(s.logins) >= maxLoginKeys {
			return loginAttempts{}, time.Minute
		}
		a = loginAttempts{until: now.Add(loginWindow)}
	}
	if a.count >= loginLimit {
		return loginAttempts{}, a.until.Sub(now)
	}
	a.count++
	s.logins[ip] = a
	return a, 0
}

func (s *webServer) releaseLogin(ip netip.Addr, reserved loginAttempts) {
	s.loginMu.Lock()
	defer s.loginMu.Unlock()
	if current := s.logins[ip]; current.until.Equal(reserved.until) {
		if current.count == 1 {
			delete(s.logins, ip)
		} else {
			current.count--
			s.logins[ip] = current
		}
	}
}

func (s *webServer) signIn(w http.ResponseWriter, r *http.Request) {
	c := s.reloads.current.Load().web
	client, secure, allowed := webClient(c, r)
	if !allowed {
		webError(w, http.StatusForbidden)
		return
	}
	if !webJSON(r) {
		webError(w, http.StatusUnsupportedMediaType)
		return
	}
	var body struct {
		Password string `json:"password"`
	}
	if !decode(w, r, 1024, &body) {
		return
	}
	if len(body.Password) == 0 || len(body.Password) > 72 {
		webError(w, http.StatusBadRequest)
		return
	}
	select {
	case s.checks <- struct{}{}:
	default:
		w.Header().Set("Retry-After", "1")
		webError(w, http.StatusTooManyRequests)
		return
	}
	attempt, wait := s.allowLogin(client, time.Now())
	var matches bool
	if wait == 0 {
		matches = bcrypt.CompareHashAndPassword(c.password, []byte(body.Password)) == nil
	}
	<-s.checks
	if wait != 0 {
		w.Header().Set("Retry-After", strconv.Itoa(int((wait+time.Second-1)/time.Second)))
		webError(w, http.StatusTooManyRequests)
		return
	}
	if !matches {
		webError(w, http.StatusUnauthorized)
		return
	}
	s.releaseLogin(client, attempt)

	var key [32]byte
	rand.Read(key[:])
	id := sha256.Sum256(key[:])
	now := time.Now()
	s.reloads.webSessions.Lock()
	defer s.reloads.webSessions.Unlock()
	// In-flight password checks can't create sessions for an old generation.
	if c != s.reloads.current.Load().web {
		webError(w, http.StatusUnauthorized)
		return
	}
	err := s.store.Tx(r.Context(), func(q *db.Queries) error {
		return q.InsertSession(r.Context(), db.InsertSessionParams{
			IDHash: id[:], PasswordHashID: c.passwordID, CreatedAt: now.UnixMilli(),
			ExpiresAt: now.Add(sessionLife).UnixMilli(), LastUsedAt: now.UnixMilli(),
		})
	})
	if err != nil {
		s.webFailure(w, "create web session", err)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Value: base64.RawURLEncoding.EncodeToString(key[:]), Path: "/",
		HttpOnly: true, Secure: secure, SameSite: http.SameSiteStrictMode, Expires: now.Add(sessionLife),
	})
	w.WriteHeader(http.StatusNoContent)
}

type webSessionKey struct{}

type webSession struct {
	hash   [sha256.Size]byte
	secure bool
}

func (s *webServer) authorize(next http.Handler, metrics bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c := s.reloads.current.Load().web
		_, secure, allowed := webClient(c, r)
		if !allowed {
			webError(w, http.StatusForbidden)
			return
		}
		if metrics && c.hasToken {
			scheme, bearer, ok := strings.Cut(r.Header.Get("Authorization"), " ")
			if ok && strings.EqualFold(scheme, "Bearer") {
				hash := sha256.Sum256([]byte(bearer))
				if subtle.ConstantTimeCompare(hash[:], c.tokenHash[:]) == 1 {
					next.ServeHTTP(w, r)
					return
				}
			}
		}
		cookie, err := r.Cookie(sessionCookie)
		if err != nil || len(cookie.Value) != base64.RawURLEncoding.EncodedLen(32) {
			webError(w, http.StatusUnauthorized)
			return
		}
		key, err := base64.RawURLEncoding.Strict().DecodeString(cookie.Value)
		if err != nil {
			webError(w, http.StatusUnauthorized)
			return
		}
		ctx, now := r.Context(), time.Now()
		hash := sha256.Sum256(key)
		row, err := s.store.Read.GetSession(ctx, db.GetSessionParams{IDHash: hash[:], Now: now.UnixMilli(), PasswordHashID: c.passwordID})
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			s.webFailure(w, "read web session", err)
			return
		}
		if err != nil || row.LastUsedAt <= now.Add(-sessionIdle).UnixMilli() || c != s.reloads.current.Load().web {
			webError(w, http.StatusUnauthorized)
			return
		}
		if row.LastUsedAt < now.Add(-time.Minute).UnixMilli() {
			err := s.store.Tx(ctx, func(q *db.Queries) error {
				return q.TouchSession(ctx, db.TouchSessionParams{IDHash: hash[:], LastUsedAt: now.UnixMilli()})
			})
			if err != nil {
				s.webFailure(w, "update web session", err)
				return
			}
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(ctx, webSessionKey{}, webSession{hash, secure})))
	})
}

func (s *webServer) signOut(w http.ResponseWriter, r *http.Request) {
	if !webJSON(r) {
		webError(w, http.StatusUnsupportedMediaType)
		return
	}
	session := r.Context().Value(webSessionKey{}).(webSession)
	ctx := r.Context()
	if err := s.store.Tx(ctx, func(q *db.Queries) error { return q.DeleteSession(ctx, session.hash[:]) }); err != nil {
		s.webFailure(w, "delete web session", err)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Path: "/", MaxAge: -1, HttpOnly: true, Secure: session.secure, SameSite: http.SameSiteStrictMode,
	})
	w.WriteHeader(http.StatusNoContent)
}

func (s *webServer) webFailure(w http.ResponseWriter, action string, err error) {
	s.reloads.logger.Error("failed to "+action, "error", err)
	webError(w, http.StatusServiceUnavailable)
}

func pruneWebSessions(ctx context.Context, st *store.Store, report func(error)) {
	prune := func() {
		err := st.Tx(ctx, func(q *db.Queries) error {
			now := time.UnixMilli(st.Now())
			if _, err := q.DeleteExpiredSessions(ctx, now.UnixMilli()); err != nil {
				return err
			}
			return q.DeleteIdleSessions(ctx, now.Add(-sessionIdle).UnixMilli())
		})
		if err != nil && ctx.Err() == nil {
			report(err)
		}
	}
	prune()
	tick := time.NewTicker(time.Hour)
	defer tick.Stop()
	for {
		select {
		case <-tick.C:
			prune()
		case <-ctx.Done():
			return
		}
	}
}
