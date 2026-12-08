package agent

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"time"
)

// Releases maps the Firecracker versions an agent may install to the
// SHA-256 of their x86_64 release tarball. They come from versions.env when
// the agent is built, so a newer agent knows newer releases.
type Releases map[string]string

// maxReleaseBytes bounds a release download: the tarball is about 40 MiB.
const maxReleaseBytes = 256 << 20

var firecrackerVersion = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)

// FirecrackerBins are a release's binaries.
type FirecrackerBins struct {
	Version     string
	Firecracker string
	Jailer      string
}

func releaseURL(version string) string {
	return fmt.Sprintf("https://github.com/firecracker-microvm/firecracker/releases/download/v%[1]s/firecracker-v%[1]s-x86_64.tgz", version)
}

// installFirecracker returns the binaries of a release, downloading it the
// first time into <stateDir>/bin/firecracker-<version>. The download is
// checked against the SHA-256 the agent was built with, never against a
// checksum downloaded next to it, and only the two binaries are extracted.
func (a *Agent) installFirecracker(ctx context.Context, version string) (FirecrackerBins, error) {
	if !firecrackerVersion.MatchString(version) {
		return FirecrackerBins{}, fmt.Errorf("Firecracker version %q isn't of the form 1.18.0", version)
	}
	want, ok := a.releases[version]
	if !ok {
		return FirecrackerBins{}, fmt.Errorf("this agent doesn't know Firecracker %s's SHA-256: upgrade the agent, or pin a release it knows", version)
	}
	dir := filepath.Join(a.cfg.StateDir, "bin", "firecracker-"+version)
	bins := FirecrackerBins{Version: version, Firecracker: filepath.Join(dir, "firecracker"), Jailer: filepath.Join(dir, "jailer")}
	if _, err := os.Stat(bins.Jailer); err == nil {
		return bins, nil
	}
	if err := mkdirAllSynced(filepath.Dir(dir), 0o755); err != nil {
		return FirecrackerBins{}, err
	}
	tmp, err := os.MkdirTemp(filepath.Dir(dir), ".install-")
	if err != nil {
		return FirecrackerBins{}, err
	}
	defer os.RemoveAll(tmp)
	a.logger.Info("installing Firecracker", "version", version)
	tarball := filepath.Join(tmp, "release.tgz")
	if err := a.download(ctx, a.releaseURL(version), tarball, want); err != nil {
		return FirecrackerBins{}, fmt.Errorf("failed to download Firecracker %s: %w", version, err)
	}
	if err := extractRelease(tarball, version, tmp); err != nil {
		return FirecrackerBins{}, fmt.Errorf("failed to extract Firecracker %s: %w", version, err)
	}
	if err := os.Remove(tarball); err != nil {
		return FirecrackerBins{}, err
	}
	if err := os.Chmod(tmp, 0o755); err != nil {
		return FirecrackerBins{}, err
	}
	if err := os.Rename(tmp, dir); err != nil {
		return FirecrackerBins{}, err
	}
	return bins, syncDir(filepath.Dir(dir))
}

// download writes url to path if its SHA-256 is want.
func (a *Agent) download(ctx context.Context, url, path, want string) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := a.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s answered %s", url, resp.Status)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	hash := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, hash), io.LimitReader(resp.Body, maxReleaseBytes+1))
	if err != nil {
		return err
	}
	if n > maxReleaseBytes {
		return fmt.Errorf("the release is larger than %d bytes", maxReleaseBytes)
	}
	if got := hex.EncodeToString(hash.Sum(nil)); got != want {
		return fmt.Errorf("its SHA-256 is %s, but this agent was built with %s", got, want)
	}
	return f.Close()
}

// extractRelease writes the release's firecracker and jailer to dir, under
// those names, and nothing else: no links, devices or other paths.
func extractRelease(tarball, version, dir string) error {
	f, err := os.Open(tarball)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	prefix := fmt.Sprintf("release-v%s-x86_64/", version)
	wanted := map[string]string{
		prefix + "firecracker-v" + version + "-x86_64": "firecracker",
		prefix + "jailer-v" + version + "-x86_64":      "jailer",
	}
	tr := tar.NewReader(gz)
	for len(wanted) > 0 {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		name, ok := wanted[h.Name]
		if !ok {
			continue
		}
		if h.Typeflag != tar.TypeReg {
			return fmt.Errorf("%s isn't a regular file", h.Name)
		}
		if h.Size > maxReleaseBytes {
			return fmt.Errorf("%s is too large", h.Name)
		}
		out, err := os.OpenFile(filepath.Join(dir, name), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o755)
		if err != nil {
			return err
		}
		if _, err := io.Copy(out, io.LimitReader(tr, h.Size)); err != nil {
			out.Close()
			return err
		}
		if err := out.Sync(); err != nil {
			out.Close()
			return err
		}
		if err := out.Close(); err != nil {
			return err
		}
		delete(wanted, h.Name)
	}
	for name := range wanted {
		return fmt.Errorf("the release has no %s", name)
	}
	return nil
}
