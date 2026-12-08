// Package image fetches guest images (a kernel and an ext4 root file system)
// published as OCI artifacts, and keeps them in a local store.
package image

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/klauspost/compress/zstd"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2"
	"oras.land/oras-go/v2/content"
	"oras.land/oras-go/v2/registry"
	"oras.land/oras-go/v2/registry/remote"
	"oras.land/oras-go/v2/registry/remote/auth"
	"oras.land/oras-go/v2/registry/remote/credentials"
	"oras.land/oras-go/v2/registry/remote/retry"

	"github.com/pipelineorbit/fc-scaleset/internal/network"
)

// Media types of the guest image artifact. pipelineorbit/fc-runner-images
// publishes it; see "The artifact" in its README.
const (
	ArtifactType    = "application/vnd.pipelineorbit.firecracker.image.v1"
	KernelMediaType = "application/vnd.pipelineorbit.firecracker.kernel.v1+zstd"
	RootfsMediaType = "application/vnd.pipelineorbit.firecracker.rootfs.ext4.v1+zstd"
	InfoMediaType   = "application/vnd.pipelineorbit.firecracker.image-info.v1+json"
)

// File names in an image directory, whether pulled or built locally.
const (
	KernelFile = "vmlinux"
	RootfsFile = "rootfs.ext4"
	InfoFile   = "image.json"
)

// Info is image.json: what the image is and what it contains.
type Info struct {
	Image         string            `json:"image"`
	Version       string            `json:"version"`
	Commit        string            `json:"commit"`
	UbuntuVersion string            `json:"ubuntu_version"`
	KernelVersion string            `json:"kernel_version"`
	Tools         map[string]string `json:"tools"`
}

// Image is a guest image in the store.
type Image struct {
	// Key identifies the image in the store: sha256-<manifest digest> for a
	// pulled image, local-<hash> for a local directory.
	Key    string
	Source string
	Kernel string
	Rootfs string
	Info   Info
}

// Store keeps pulled images and prepared root file systems under Dir.
type Store struct {
	Dir    string
	Run    network.Runner
	Logger *slog.Logger
	// User, if set, prepares root file systems instead of root. An image's
	// file system comes from a registry, so e2fsck and resize2fs parse it
	// as an unprivileged user, on a file that user owns, and a bug in them
	// can only be exploited as that user.
	User *syscall.Credential
	// RunAs runs a command as User; tests replace it.
	RunAs func(ctx context.Context, user *syscall.Credential, name string, args ...string) ([]byte, error)
}

// preparationEnv is the whole environment of commands run as Store.User.
var preparationEnv = []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "LC_ALL=C"}

// mkdirStore creates the store's directory. With a User, the mode is set
// whatever the umask, since the user has to reach the images in it.
func (s *Store) mkdirStore() error {
	if err := os.MkdirAll(s.Dir, 0o755); err != nil {
		return err
	}
	if s.User != nil {
		return os.Chmod(s.Dir, 0o755)
	}
	return nil
}

// reachable lets User reach an image's directory and read its files,
// whatever the umask they were made with. Without a User, modes stay as
// the umask made them.
func (s *Store) reachable(dir string) error {
	if s.User == nil {
		return nil
	}
	if err := os.Chmod(s.Dir, 0o755); err != nil {
		return err
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		return err
	}
	for _, name := range []string{KernelFile, RootfsFile, InfoFile} {
		if err := os.Chmod(filepath.Join(dir, name), 0o644); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

// execAs runs a command as user, as network.ExecRunner does as root.
func execAs(ctx context.Context, user *syscall.Credential, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	// Groups is empty, so supplementary groups are dropped too, and nothing
	// of the caller's environment, which may hold credentials, crosses over.
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: user.Uid, Gid: user.Gid, Groups: []uint32{}}}
	cmd.Env = preparationEnv
	out, err := cmd.CombinedOutput()
	if err != nil {
		return out, fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, bytes.TrimSpace(out))
	}
	return out, nil
}

func (s *Store) logger() *slog.Logger {
	if s.Logger == nil {
		return slog.New(slog.DiscardHandler)
	}
	return s.Logger
}

// Get returns the image named by source: a directory containing vmlinux and
// rootfs.ext4 (as fc-runner-images' build.sh writes them), or an OCI reference
// such as ghcr.io/pipelineorbit/fc-runner-images/ubuntu-24.04:latest.
func (s *Store) Get(ctx context.Context, source string) (*Image, error) {
	if info, err := os.Stat(source); err == nil && info.IsDir() {
		return s.Local(source)
	}
	target, reference, err := NewRemote(source)
	if err != nil {
		return nil, err
	}
	return s.Pull(ctx, target, source, reference)
}

// Local returns an image from a directory, without copying it.
func (s *Store) Local(dir string) (*Image, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	img := &Image{Source: dir, Kernel: filepath.Join(dir, KernelFile), Rootfs: filepath.Join(dir, RootfsFile)}
	rootfs, err := os.Stat(img.Rootfs)
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(img.Kernel); err != nil {
		return nil, err
	}
	// A rebuilt image gets a new key, so its prepared copies are made again.
	sum := sha256.Sum256(fmt.Appendf(nil, "%s|%d|%d", dir, rootfs.Size(), rootfs.ModTime().UnixNano()))
	img.Key = "local-" + hex.EncodeToString(sum[:8])
	if err := readInfo(filepath.Join(dir, InfoFile), &img.Info); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	return img, nil
}

// NewRemote returns a registry repository for an OCI reference, using
// credentials from the Docker config file (as written by `docker login` or
// `oras login`) when there are any, and anonymous access otherwise.
func NewRemote(source string) (oras.ReadOnlyTarget, string, error) {
	repo, reference, err := NewRepository(source)
	if err != nil {
		return nil, "", err
	}
	return repo, reference, nil
}

// NewRepository is NewRemote for pushing too.
func NewRepository(source string) (*remote.Repository, string, error) {
	ref, err := registry.ParseReference(source)
	if err != nil {
		return nil, "", fmt.Errorf("%q is neither a directory nor an OCI reference: %w", source, err)
	}
	repo, err := remote.NewRepository(ref.Registry + "/" + ref.Repository)
	if err != nil {
		return nil, "", err
	}
	client := &auth.Client{Client: retry.DefaultClient, Cache: auth.NewCache()}
	if path := DockerConfigPath(os.Getenv, user.Current); path != "" {
		if store, err := credentials.NewStore(path, credentials.StoreOptions{}); err == nil {
			client.Credential = credentials.Credential(store)
		}
	}
	repo.Client = client
	host, _, err := net.SplitHostPort(ref.Registry)
	if err != nil {
		host = ref.Registry
	}
	// Plain HTTP only for a registry on this machine, for testing.
	repo.PlainHTTP = host == "localhost" || host == "127.0.0.1"
	return repo, ref.ReferenceOrDefault(), nil
}

// Export copies the image's kernel, root file system (sparse) and image info,
// if it has any, into dir, the layout fc-runner-images' build.sh writes. It
// refuses to replace files that are already there.
func (img *Image) Export(ctx context.Context, dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	files := map[string]string{img.Kernel: KernelFile, img.Rootfs: RootfsFile}
	info := filepath.Join(filepath.Dir(img.Rootfs), InfoFile)
	if _, err := os.Stat(info); err == nil {
		files[info] = InfoFile
	}
	for src, name := range files {
		if err := copySparse(ctx, src, filepath.Join(dir, name)); err != nil {
			return fmt.Errorf("failed to export %s: %w", name, err)
		}
	}
	return nil
}

// copySparse copies src to a new file dst, leaving holes for blocks of
// zeros. A copy that fails or is cancelled is deleted.
func copySparse(ctx context.Context, src, dst string) (err error) {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			os.Remove(dst)
		}
	}()
	w := &sparseWriter{f: out}
	if _, err := io.Copy(w, contextReader{ctx, in}); err != nil {
		out.Close()
		return err
	}
	return w.Close()
}

// contextReader stops a long copy once ctx ends.
type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (c contextReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// DockerConfigPath returns the Docker config file that holds registry
// credentials: $DOCKER_CONFIG/config.json, else ~/.docker/config.json. systemd
// doesn't set HOME for system services, so the home directory falls back to
// the user database (/root for the service), where `sudo oras login` and
// `sudo docker login` write. Empty if neither is known.
func DockerConfigPath(getenv func(string) string, current func() (*user.User, error)) string {
	if dir := getenv("DOCKER_CONFIG"); dir != "" {
		return filepath.Join(dir, "config.json")
	}
	home := getenv("HOME")
	if home == "" {
		if u, err := current(); err == nil {
			home = u.HomeDir
		}
	}
	if home == "" {
		return ""
	}
	return filepath.Join(home, ".docker", "config.json")
}

// Pull resolves reference in src, checks that it's a runner image, and
// stores it, unless the store already has that manifest digest. Each layer is
// checked against its digest and size, and may decompress to no more than it
// declares.
func (s *Store) Pull(ctx context.Context, src oras.ReadOnlyTarget, source, reference string) (*Image, error) {
	desc, err := src.Resolve(ctx, reference)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve %s: %w", source, err)
	}
	key := strings.ReplaceAll(desc.Digest.String(), ":", "-")
	dir := filepath.Join(s.Dir, key)
	// Source names the digest once, whether or not the reference did.
	pinned := source
	if !strings.HasSuffix(source, "@"+desc.Digest.String()) {
		pinned = source + "@" + desc.Digest.String()
	}
	img := &Image{Key: key, Source: pinned, Kernel: filepath.Join(dir, KernelFile), Rootfs: filepath.Join(dir, RootfsFile)}
	// Checked before a cached copy is used too, so an image an older
	// release accepted doesn't escape the contract.
	m, err := fetchManifest(ctx, src, desc)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", source, err)
	}
	// The directory only appears, by a rename, once the image is complete.
	if _, err := os.Stat(img.Rootfs); err == nil {
		s.logger().Info("Image is already in the store", slog.String("image", img.Source))
		// It may have been pulled without a User, under another umask.
		if err := s.reachable(dir); err != nil {
			return nil, err
		}
		if err := readInfo(filepath.Join(dir, InfoFile), &img.Info); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		return img, nil
	}

	if err := s.mkdirStore(); err != nil {
		return nil, err
	}
	tmp, err := os.MkdirTemp(s.Dir, ".pull-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)

	s.logger().Info("Pulling image", slog.String("image", img.Source),
		slog.Int64("bytes", m.Kernel.Size+m.Rootfs.Size),
		slog.Int64("uncompressed", m.Kernel.Uncompressed+m.Rootfs.Uncompressed))
	if err := fetchDecompressed(ctx, src, m.Kernel, filepath.Join(tmp, KernelFile)); err != nil {
		return nil, fmt.Errorf("kernel: %w", err)
	}
	if err := fetchDecompressed(ctx, src, m.Rootfs, filepath.Join(tmp, RootfsFile)); err != nil {
		return nil, fmt.Errorf("root file system: %w", err)
	}
	if m.Info != nil {
		info, err := content.FetchAll(ctx, src, *m.Info)
		if err != nil {
			return nil, fmt.Errorf("image info: %w", err)
		}
		if err := json.Unmarshal(info, &img.Info); err != nil {
			return nil, fmt.Errorf("image info: %w", err)
		}
		if err := os.WriteFile(filepath.Join(tmp, InfoFile), info, 0o644); err != nil {
			return nil, err
		}
	}
	if err := s.reachable(tmp); err != nil {
		return nil, err
	}
	if err := os.Chmod(tmp, 0o755); err != nil {
		return nil, err
	}
	if err := os.RemoveAll(dir); err != nil {
		return nil, err
	}
	if err := os.Rename(tmp, dir); err != nil {
		return nil, err
	}
	return img, nil
}

func manifestArtifactType(m ocispec.Manifest) string {
	if m.ArtifactType != "" {
		return m.ArtifactType
	}
	return m.Config.MediaType
}

// fetchDecompressed streams a zstd layer into path as a sparse file. It checks
// the blob's digest and size, and that it decompresses to exactly the size the
// layer declares: a layer that tries to write more is stopped there.
func fetchDecompressed(ctx context.Context, src content.Fetcher, layer Layer, path string) error {
	rc, err := src.Fetch(ctx, layer.Descriptor)
	if err != nil {
		return err
	}
	defer rc.Close()
	verify := content.NewVerifyReader(rc, layer.Descriptor)
	dec, err := zstd.NewReader(verify, zstd.WithDecoderConcurrency(0), zstd.WithDecoderMaxMemory(1<<30))
	if err != nil {
		return err
	}
	defer dec.Close()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	w := &limitedWriter{w: &sparseWriter{f: f}, limit: layer.Uncompressed}
	if _, err := io.Copy(w, dec); err != nil {
		f.Close()
		if errors.Is(err, errTooBig) {
			return fmt.Errorf("%w (%d bytes)", err, layer.Uncompressed)
		}
		return err
	}
	if err := w.w.(*sparseWriter).Close(); err != nil {
		return err
	}
	if w.written != layer.Uncompressed {
		return fmt.Errorf("decompresses to %d bytes, but the layer declares %d", w.written, layer.Uncompressed)
	}
	return verify.Verify()
}

func readInfo(path string, info *Info) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, info)
}

// Prepare returns a copy of the image's root file system grown to diskSize
// bytes, making it the first time. Each microVM gets a copy of this file.
func (s *Store) Prepare(ctx context.Context, img *Image, diskSize int64) (string, error) {
	dir := filepath.Join(s.Dir, img.Key)
	path := filepath.Join(dir, "rootfs-"+strconv.FormatInt(diskSize, 10)+".ext4")
	if _, err := os.Stat(path); err == nil {
		return path, nil
	}
	info, err := os.Stat(img.Rootfs)
	if err != nil {
		return "", err
	}
	if diskSize < info.Size() {
		return "", fmt.Errorf("disk size %d is smaller than the image's root file system (%d bytes)", diskSize, info.Size())
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	// A local image's directory here is made by MkdirAll, under the umask.
	if err := s.reachable(dir); err != nil {
		return "", err
	}
	// A file of its own, so several sizes can be prepared at once.
	f, err := os.CreateTemp(dir, ".prepare-*.ext4")
	if err != nil {
		return "", err
	}
	tmp := f.Name()
	f.Close()
	defer os.Remove(tmp)
	run := s.Run
	if s.User != nil {
		if err := os.Chown(tmp, int(s.User.Uid), int(s.User.Gid)); err != nil {
			return "", err
		}
		runAs := s.RunAs
		if runAs == nil {
			runAs = execAs
		}
		run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
			return runAs(ctx, s.User, name, args...)
		}
	}
	s.logger().Info("Preparing the root file system", slog.String("path", path), slog.Int64("bytes", diskSize))
	steps := [][]string{
		{"cp", "--reflink=auto", "--sparse=always", img.Rootfs, tmp},
		{"truncate", "--size", strconv.FormatInt(diskSize, 10), tmp},
		{"e2fsck", "-f", "-p", tmp},
		{"resize2fs", tmp},
	}
	for _, step := range steps {
		if _, err := run(ctx, step[0], step[1:]...); err != nil {
			return "", err
		}
	}
	// Root's again, so the unprivileged user can't change it once it's used.
	if err := os.Chown(tmp, os.Getuid(), os.Getgid()); err != nil {
		return "", err
	}
	if err := os.Chmod(tmp, 0o644); err != nil {
		return "", err
	}
	return path, os.Rename(tmp, path)
}

// Prune removes every image and prepared file system except those of keep.
func (s *Store) Prune(keep ...*Image) error {
	kept := map[string]bool{}
	for _, img := range keep {
		kept[img.Key] = true
	}
	entries, err := os.ReadDir(s.Dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	var errs []error
	for _, entry := range entries {
		if !entry.IsDir() || kept[entry.Name()] {
			continue
		}
		s.logger().Info("Removing an unused image", slog.String("key", entry.Name()))
		if err := os.RemoveAll(filepath.Join(s.Dir, entry.Name())); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
