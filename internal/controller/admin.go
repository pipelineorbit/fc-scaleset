package controller

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"time"

	"github.com/pipelineorbit/fc-scaleset/internal/agentapi"
	"github.com/pipelineorbit/fc-scaleset/internal/store"
	"github.com/pipelineorbit/fc-scaleset/internal/store/db"
)

// listenAdmin listens on the admin socket: mode 0600, in a directory only
// the controller's user can open (mode 0700), so only it and root reach it
// (docs/design/02-controller.md#operator-commands).
func listenAdmin(path string) (net.Listener, error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("failed to make the admin socket's directory: %w", err)
	}
	// An existing directory is never made private: it may be one others
	// share, such as /run or /tmp.
	if err := privateDir(dir); err != nil {
		return nil, err
	}
	// Held while the socket is checked, replaced and listened on, and for
	// as long as it is: two controllers starting at once could otherwise
	// both find a stale socket, and the second remove the first's.
	lock, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("failed to open the admin socket's lock: %w", err)
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		lock.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, fmt.Errorf("another controller is using %s", path)
		}
		return nil, fmt.Errorf("failed to lock the admin socket: %w", err)
	}
	ln, err := bindAdmin(path)
	if err != nil {
		lock.Close()
		return nil, err
	}
	return &lockedListener{Listener: ln, lock: lock}, nil
}

// lockedListener releases the admin socket's lock once it's closed, and
// with it the socket.
type lockedListener struct {
	net.Listener
	lock *os.File
}

func (l *lockedListener) Close() error {
	err := l.Listener.Close()
	l.lock.Close()
	return err
}

// adminProbed, if set, runs between finding a socket stale and replacing
// it; tests widen the window with it.
var adminProbed func()

// bindAdmin listens on path, which the caller holds the lock of.
func bindAdmin(path string) (net.Listener, error) {
	// A socket left by a controller that stopped uncleanly is replaced; one
	// a running controller listens on, or anything else, is left alone.
	if info, err := os.Lstat(path); err == nil {
		if info.Mode().Type() != os.ModeSocket {
			return nil, fmt.Errorf("%s exists and isn't a socket", path)
		}
		c, err := net.DialTimeout("unix", path, time.Second)
		if err == nil {
			c.Close()
			return nil, fmt.Errorf("another controller is listening on %s", path)
		}
		if !errors.Is(err, syscall.ECONNREFUSED) {
			return nil, fmt.Errorf("failed to check whether a controller is listening on %s: %w", path, err)
		}
		if adminProbed != nil {
			adminProbed()
		}
		if err := os.Remove(path); err != nil {
			return nil, err
		}
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, fmt.Errorf("failed to listen on the admin socket: %w", err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		ln.Close()
		return nil, err
	}
	return ln, nil
}

// privateDir checks that dir is a directory, not a link, that only the
// controller's user owns and can open.
func privateDir(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !info.IsDir() || info.Mode().Perm()&0o077 != 0 || !ok || int(st.Uid) != os.Geteuid() {
		return fmt.Errorf("the admin socket's directory %s must be a directory only the controller's user owns and can open (mode 0700)", dir)
	}
	return nil
}

// JoinTokenRequest asks for a join token.
type JoinTokenRequest struct {
	// Labels are what servers that join with it get; Dedicated, the ones
	// among them only scale sets asking for them are placed on.
	Labels    map[string]string `json:"labels"`
	Dedicated []string          `json:"dedicated"`
	// Uses is how many servers can join with it.
	Uses int `json:"uses"`
	// TTL is how long it's valid, such as "1h" or "7d".
	TTL string `json:"ttl"`
}

// JoinTokenResponse is a new join token. The token is a secret: it's shown
// once, and the controller keeps only a hash of it.
type JoinTokenResponse struct {
	ID        string    `json:"id"`
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expiresAt"`
}

// ServerInfo is a server as ctl lists it.
type ServerInfo struct {
	Name       string            `json:"name"`
	ID         string            `json:"id"`
	Labels     map[string]string `json:"labels"`
	LastSeenAt time.Time         `json:"lastSeenAt"`
	// Health is ready, not ready (no report within its lease) or lost.
	Health   string          `json:"health"`
	Cordoned bool            `json:"cordoned"`
	Draining bool            `json:"draining"`
	Facts    json.RawMessage `json:"facts"`
}

const (
	maxJoinTokenUses = 1000
	maxJoinTokenTTL  = 30 * 24 * time.Hour
)

func (r JoinTokenRequest) check() (time.Duration, error) {
	ttl, err := ParseDuration(r.TTL)
	switch {
	case err != nil:
		return 0, err
	case ttl < time.Minute || ttl > maxJoinTokenTTL:
		return 0, fmt.Errorf("ttl must be between 1m and %s", maxJoinTokenTTL)
	case r.Uses < 1 || r.Uses > maxJoinTokenUses:
		return 0, fmt.Errorf("uses must be between 1 and %d", maxJoinTokenUses)
	}
	for k, v := range r.Labels {
		// The same rule as scale sets' serverLabels, so any they ask for
		// can be given.
		if !validLabel.MatchString(k) || !validLabel.MatchString(v) {
			return 0, errors.New("labels are key=value, each 1 to 64 letters, digits, dots, underscores and hyphens")
		}
	}
	for _, k := range r.Dedicated {
		if _, ok := r.Labels[k]; !ok {
			return 0, fmt.Errorf("dedicated label %q isn't one of the token's labels", k)
		}
	}
	return ttl, nil
}

// adminDeps are what the admin API needs.
type adminDeps struct {
	store  *store.Store
	caDER  []byte
	logger *slog.Logger
	// health says how a server's lease stands; changed, if set, is told a
	// server was cordoned, drained or uncordoned, so placement and the
	// workers act on it soon.
	health  func(serverID string) string
	changed func()
}

// adminHandler answers ctl.
func adminHandler(d adminDeps) http.Handler {
	st, caDER, health, logger := d.store, d.caDER, d.health, d.logger
	mux := http.NewServeMux()
	mux.HandleFunc("POST /join-tokens", func(w http.ResponseWriter, r *http.Request) {
		var req JoinTokenRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
			http.Error(w, "the request isn't JSON of the right shape", http.StatusBadRequest)
			return
		}
		ttl, err := req.check()
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		tok := agentapi.NewJoinToken(caDER)
		labels, _ := json.Marshal(req.Labels)
		if req.Labels == nil {
			labels = []byte("{}")
		}
		dedicated, _ := json.Marshal(slices.Sorted(slices.Values(req.Dedicated)))
		now := time.Now()
		expires := now.Add(ttl)
		if err := st.Tx(r.Context(), func(q *db.Queries) error {
			return q.InsertJoinToken(r.Context(), db.InsertJoinTokenParams{
				ID: tok.ID, SecretHash: tok.SecretHash(), Labels: string(labels), Dedicated: string(dedicated),
				UsesLeft: int64(req.Uses), CreatedAt: now.UnixMilli(), ExpiresAt: expires.UnixMilli(),
			})
		}); err != nil {
			logger.Error("failed to make a join token", "error", err)
			http.Error(w, "failed to make a join token", http.StatusServiceUnavailable)
			return
		}
		logger.Info("a join token was made", "id", tok.ID, "uses", req.Uses, "expiresAt", expires)
		writeJSON(w, JoinTokenResponse{ID: tok.ID, Token: tok.String(), ExpiresAt: expires})
	})
	mux.HandleFunc("GET /servers", func(w http.ResponseWriter, r *http.Request) {
		servers, err := st.Read.ListServers(r.Context())
		if err != nil {
			http.Error(w, "failed to list servers", http.StatusServiceUnavailable)
			return
		}
		out := make([]ServerInfo, 0, len(servers))
		for _, s := range servers {
			out = append(out, ServerInfo{
				Name: s.Name, ID: s.ID, Labels: labelsOf(s.Labels), LastSeenAt: time.UnixMilli(s.LastSeenAt),
				Health: health(s.ID), Cordoned: s.Cordoned != 0, Draining: s.Draining != 0, Facts: json.RawMessage(s.Facts),
			})
		}
		writeJSON(w, out)
	})
	mux.HandleFunc("GET /join-tokens", func(w http.ResponseWriter, r *http.Request) {
		tokens, err := st.Read.ListJoinTokens(r.Context())
		if err != nil {
			http.Error(w, "failed to list join tokens", http.StatusServiceUnavailable)
			return
		}
		out := make([]JoinTokenInfo, 0, len(tokens))
		for _, t := range tokens {
			var dedicated []string
			_ = json.Unmarshal([]byte(t.Dedicated), &dedicated)
			out = append(out, JoinTokenInfo{
				ID: t.ID, Labels: labelsOf(t.Labels), Dedicated: dedicated, UsesLeft: int(t.UsesLeft),
				CreatedAt: time.UnixMilli(t.CreatedAt), ExpiresAt: time.UnixMilli(t.ExpiresAt),
			})
		}
		writeJSON(w, out)
	})
	mux.HandleFunc("DELETE /join-tokens/{id}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		var n int64
		if err := st.Tx(r.Context(), func(q *db.Queries) error {
			var err error
			n, err = q.DeleteJoinToken(r.Context(), id)
			return err
		}); err != nil {
			http.Error(w, "failed to delete the join token", http.StatusServiceUnavailable)
			return
		}
		if n == 0 {
			http.Error(w, fmt.Sprintf("no join token %s", id), http.StatusNotFound)
			return
		}
		logger.Info("a join token was deleted", "id", id)
		writeJSON(w, struct{}{})
	})
	serverAction := func(action string, apply func(ctx context.Context, q *db.Queries, name string) (int64, error)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			name := r.PathValue("name")
			var n int64
			if err := st.Tx(r.Context(), func(q *db.Queries) error {
				var err error
				if n, err = apply(r.Context(), q, name); err != nil || n == 0 {
					return err
				}
				return recordEvent(r.Context(), q, time.Now(), event{severity: "info", kind: "server-" + action, object: "server/" + name, message: "by an operator"})
			}); err != nil {
				http.Error(w, "failed to change the server", http.StatusServiceUnavailable)
				return
			}
			if n == 0 {
				http.Error(w, fmt.Sprintf("no server %s", name), http.StatusNotFound)
				return
			}
			logger.Info("a server was changed by an operator", "server", name, "action", action)
			if d.changed != nil {
				d.changed()
			}
			writeJSON(w, struct{}{})
		}
	}
	mux.HandleFunc("POST /servers/{name}/cordon", serverAction("cordoned", func(ctx context.Context, q *db.Queries, name string) (int64, error) {
		return q.SetServerCordoned(ctx, db.SetServerCordonedParams{Cordoned: 1, Name: name})
	}))
	mux.HandleFunc("POST /servers/{name}/drain", serverAction("draining", func(ctx context.Context, q *db.Queries, name string) (int64, error) {
		return q.SetServerDraining(ctx, db.SetServerDrainingParams{Draining: 1, Name: name})
	}))
	mux.HandleFunc("POST /servers/{name}/uncordon", serverAction("uncordoned", func(ctx context.Context, q *db.Queries, name string) (int64, error) {
		return q.UncordonServer(ctx, name)
	}))
	mux.HandleFunc("GET /servers/{name}/runners", func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")
		server, err := st.Read.GetServerByName(r.Context(), name)
		if errors.Is(err, sql.ErrNoRows) {
			http.Error(w, fmt.Sprintf("no server %s", name), http.StatusNotFound)
			return
		}
		if err != nil {
			http.Error(w, "failed to read the server", http.StatusServiceUnavailable)
			return
		}
		runners, err := st.Read.ListServerRunners(r.Context(), &server.ID)
		if err != nil {
			http.Error(w, "failed to list the server's runners", http.StatusServiceUnavailable)
			return
		}
		out := make([]RunnerInfo, 0, len(runners))
		for _, rn := range runners {
			out = append(out, RunnerInfo{Name: rn.Name, ScaleSet: rn.ScaleSet, Phase: rn.Phase})
		}
		writeJSON(w, out)
	})
	return mux
}

// JoinTokenInfo is a join token as ctl lists it: never its secret, which
// the controller doesn't keep.
type JoinTokenInfo struct {
	ID        string            `json:"id"`
	Labels    map[string]string `json:"labels"`
	Dedicated []string          `json:"dedicated"`
	UsesLeft  int               `json:"usesLeft"`
	CreatedAt time.Time         `json:"createdAt"`
	ExpiresAt time.Time         `json:"expiresAt"`
}

// RunnerInfo is a runner as ctl lists it.
type RunnerInfo struct {
	Name     string `json:"name"`
	ScaleSet string `json:"scaleSet"`
	Phase    string `json:"phase"`
}

// AdminClient talks to a running controller over its admin socket.
type AdminClient struct {
	http *http.Client
}

func NewAdminClient(socket string) *AdminClient {
	return &AdminClient{http: &http.Client{
		Timeout: 30 * time.Second,
		Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", socket)
		}},
	}}
}

func (c *AdminClient) do(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://controller"+path, body)
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("failed to reach the controller (is it running, and are you root or its user?): %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		return fmt.Errorf("the controller answered %d: %s", resp.StatusCode, bytes.TrimSpace(raw))
	}
	if out == nil {
		return nil
	}
	// Only the controller and root can listen here, so the bound is only
	// against a runaway answer: far above a large fleet's server list.
	lr := &io.LimitedReader{R: resp.Body, N: maxAdminAnswer + 1}
	if err := json.NewDecoder(lr).Decode(out); err != nil {
		if lr.N <= 0 {
			return fmt.Errorf("the controller's answer is over %d MiB", maxAdminAnswer>>20)
		}
		return fmt.Errorf("failed to read the controller's answer: %w", err)
	}
	return nil
}

const maxAdminAnswer = 256 << 20

// CreateJoinToken makes a join token.
func (c *AdminClient) CreateJoinToken(ctx context.Context, req JoinTokenRequest) (JoinTokenResponse, error) {
	var out JoinTokenResponse
	err := c.do(ctx, http.MethodPost, "/join-tokens", req, &out)
	return out, err
}

// Servers lists the servers.
func (c *AdminClient) Servers(ctx context.Context) ([]ServerInfo, error) {
	var out []ServerInfo
	err := c.do(ctx, http.MethodGet, "/servers", nil, &out)
	return out, err
}

// JoinTokens lists the join tokens.
func (c *AdminClient) JoinTokens(ctx context.Context) ([]JoinTokenInfo, error) {
	var out []JoinTokenInfo
	err := c.do(ctx, http.MethodGet, "/join-tokens", nil, &out)
	return out, err
}

// DeleteJoinToken deletes a join token, so no more servers can join with it.
func (c *AdminClient) DeleteJoinToken(ctx context.Context, id string) error {
	return c.do(ctx, http.MethodDelete, "/join-tokens/"+url.PathEscape(id), nil, nil)
}

// ServerAction cordons, drains or uncordons a server.
func (c *AdminClient) ServerAction(ctx context.Context, name, action string) error {
	switch action {
	case "cordon", "drain", "uncordon":
	default:
		return fmt.Errorf("unknown server action %q", action)
	}
	return c.do(ctx, http.MethodPost, "/servers/"+url.PathEscape(name)+"/"+action, nil, nil)
}

// ServerRunners lists the runners a server has that aren't terminated.
func (c *AdminClient) ServerRunners(ctx context.Context, name string) ([]RunnerInfo, error) {
	var out []RunnerInfo
	err := c.do(ctx, http.MethodGet, "/servers/"+url.PathEscape(name)+"/runners", nil, &out)
	return out, err
}
