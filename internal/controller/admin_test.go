package controller

import (
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func shortDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "fcs")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

func TestTheAdminSocketIsPrivate(t *testing.T) {
	path := filepath.Join(shortDir(t), "run", "c.sock")
	// A socket left behind by a controller that stopped uncleanly.
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	stale, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	stale.(*net.UnixListener).SetUnlinkOnClose(false)
	stale.Close()

	ln, err := listenAdmin(path)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	for p, want := range map[string]os.FileMode{filepath.Dir(path): 0o700, path: 0o600} {
		info, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != want {
			t.Errorf("%s is %#o, want %#o", p, got, want)
		}
	}
}

func TestTheAdminSocketLeavesOtherFilesAlone(t *testing.T) {
	path := filepath.Join(shortDir(t), "c.sock")
	if err := os.WriteFile(path, []byte("important"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := listenAdmin(path); err == nil || !strings.Contains(err.Error(), "isn't a socket") {
		t.Fatalf("got %v", err)
	}
	if raw, _ := os.ReadFile(path); string(raw) != "important" {
		t.Fatal("the file was replaced")
	}
}

func TestJoinTokenRequestsAreChecked(t *testing.T) {
	ok := JoinTokenRequest{Uses: 1, TTL: "1h", Labels: map[string]string{"pool": "large"}, Dedicated: []string{"pool"}}
	if _, err := ok.check(); err != nil {
		t.Fatal(err)
	}
	for name, req := range map[string]JoinTokenRequest{
		"no uses":                  {Uses: 0, TTL: "1h"},
		"too many uses":            {Uses: 1001, TTL: "1h"},
		"too short":                {Uses: 1, TTL: "30s"},
		"too long":                 {Uses: 1, TTL: "31d"},
		"not a duration":           {Uses: 1, TTL: "soon"},
		"a bad label":              {Uses: 1, TTL: "1h", Labels: map[string]string{"po ol": "x"}},
		"dedicated to a non-label": {Uses: 1, TTL: "1h", Dedicated: []string{"pool"}},
		"an empty label value":     {Uses: 1, TTL: "1h", Labels: map[string]string{"pool": ""}},
	} {
		if _, err := req.check(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
