package agent

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type tarEntry struct {
	name, body string
	typ        byte
}

func releaseTarball(t *testing.T, entries []tarEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		typ := e.typ
		if typ == 0 {
			typ = tar.TypeReg
		}
		h := &tar.Header{Name: e.name, Mode: 0o755, Size: int64(len(e.body)), Typeflag: typ}
		if typ == tar.TypeSymlink {
			h.Size, h.Linkname = 0, "/etc/shadow"
		}
		require.NoError(t, tw.WriteHeader(h))
		if typ == tar.TypeReg {
			_, err := tw.Write([]byte(e.body))
			require.NoError(t, err)
		}
	}
	require.NoError(t, tw.Close())
	require.NoError(t, gz.Close())
	return buf.Bytes()
}

func sha(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func installer(t *testing.T, tarball []byte, releases Releases) (*testAgent, *atomic.Int32) {
	t.Helper()
	var downloads atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		downloads.Add(1)
		_, _ = w.Write(tarball)
	}))
	t.Cleanup(srv.Close)
	a := newTestAgent(t, newFakeController(t), "a1")
	a.releases = releases
	a.releaseURL = func(v string) string { return srv.URL + "/v" + v + ".tgz" }
	return a, &downloads
}

var goodRelease = []tarEntry{
	{name: "release-v1.18.0-x86_64/firecracker-v1.18.0-x86_64.debug", body: "debug symbols"},
	{name: "release-v1.18.0-x86_64/firecracker-v1.18.0-x86_64", body: "firecracker"},
	{name: "release-v1.18.0-x86_64/jailer-v1.18.0-x86_64", body: "jailer"},
	{name: "release-v1.18.0-x86_64/SHA256SUMS", body: "whatever"},
}

func TestInstallFirecracker(t *testing.T) {
	tarball := releaseTarball(t, goodRelease)
	a, downloads := installer(t, tarball, Releases{"1.18.0": sha(tarball)})
	ctx := context.Background()

	bins, err := a.installFirecracker(ctx, "1.18.0")
	require.NoError(t, err)
	dir := filepath.Join(a.cfg.StateDir, "bin", "firecracker-1.18.0")
	assert.Equal(t, FirecrackerBins{Version: "1.18.0", Firecracker: filepath.Join(dir, "firecracker"), Jailer: filepath.Join(dir, "jailer")}, bins)
	for path, want := range map[string]string{bins.Firecracker: "firecracker", bins.Jailer: "jailer"} {
		got, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Equal(t, want, string(got))
		assert.Equal(t, os.FileMode(0o755), mode(t, path))
	}
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Len(t, entries, 2, "only the two binaries")

	_, err = a.installFirecracker(ctx, "1.18.0")
	require.NoError(t, err)
	assert.Equal(t, int32(1), downloads.Load(), "installed once")
}

func TestInstallFirecrackerRefuses(t *testing.T) {
	good := releaseTarball(t, goodRelease)
	for name, tc := range map[string]struct {
		tarball  []byte
		releases Releases
		version  string
		want     string
	}{
		"a version that isn't one":   {good, Releases{"1.18.0": sha(good)}, "1.18.0; rm -rf /", "isn't of the form"},
		"an unknown release":         {good, Releases{"1.18.0": sha(good)}, "1.19.0", "doesn't know Firecracker 1.19.0's SHA-256"},
		"a download that isn't it":   {good, Releases{"1.18.0": sha([]byte("other"))}, "1.18.0", "but this agent was built with"},
		"a release without a jailer": {releaseTarball(t, goodRelease[:2]), nil, "1.18.0", "has no release-v1.18.0-x86_64/jailer-v1.18.0-x86_64"},
		"a link for a binary": {
			releaseTarball(t, []tarEntry{goodRelease[1], {name: "release-v1.18.0-x86_64/jailer-v1.18.0-x86_64", typ: tar.TypeSymlink}}),
			nil, "1.18.0", "isn't a regular file",
		},
	} {
		t.Run(name, func(t *testing.T) {
			releases := tc.releases
			if releases == nil {
				releases = Releases{"1.18.0": sha(tc.tarball)}
			}
			a, _ := installer(t, tc.tarball, releases)
			_, err := a.installFirecracker(context.Background(), tc.version)
			assert.ErrorContains(t, err, tc.want)
			_, err = os.Stat(filepath.Join(a.cfg.StateDir, "bin", "firecracker-1.18.0"))
			assert.True(t, os.IsNotExist(err), "nothing is installed")
		})
	}
}
