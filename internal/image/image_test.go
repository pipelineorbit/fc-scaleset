package image

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/opencontainers/image-spec/specs-go"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"oras.land/oras-go/v2/content"
	"oras.land/oras-go/v2/content/memory"
)

func TestSparseWriter(t *testing.T) {
	path := filepath.Join(t.TempDir(), "out")
	f, err := os.Create(path)
	require.NoError(t, err)

	// Data, a long run of zeros, data that isn't block-aligned, trailing zeros.
	var want bytes.Buffer
	want.WriteString("head")
	want.Write(make([]byte, 3*sparseBlock+100))
	want.WriteString("middle")
	want.Write(make([]byte, 2*sparseBlock))

	w := &sparseWriter{f: f}
	// Odd write sizes, as a decompressor produces them.
	src := want.Bytes()
	for len(src) > 0 {
		n := min(len(src), 1000)
		written, err := w.Write(src[:n])
		require.NoError(t, err)
		require.Equal(t, n, written)
		src = src[n:]
	}
	require.NoError(t, w.Close())

	got, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, want.Bytes(), got)
}

func compress(t *testing.T, data []byte) []byte {
	t.Helper()
	enc, err := zstd.NewWriter(nil)
	require.NoError(t, err)
	return enc.EncodeAll(data, nil)
}

type artifact struct {
	artifactType string
	layers       map[string][]byte
	// uncompressed holds each layer's declared size, by media type.
	uncompressed map[string]string
}

// pushArtifact stores an artifact in an in-memory registry, tagged "latest".
func pushArtifact(t *testing.T, a artifact) *memory.Store {
	t.Helper()
	ctx := context.Background()
	store := memory.New()
	push := func(mediaType string, data []byte) ocispec.Descriptor {
		desc := content.NewDescriptorFromBytes(mediaType, data)
		require.NoError(t, store.Push(ctx, desc, bytes.NewReader(data)))
		return desc
	}
	manifest := ocispec.Manifest{
		Versioned:    specs.Versioned{SchemaVersion: 2},
		MediaType:    ocispec.MediaTypeImageManifest,
		ArtifactType: a.artifactType,
		Config:       push(ocispec.MediaTypeEmptyJSON, []byte("{}")),
	}
	for _, mediaType := range []string{KernelMediaType, RootfsMediaType, InfoMediaType} {
		if data, ok := a.layers[mediaType]; ok {
			desc := push(mediaType, data)
			if size, ok := a.uncompressed[mediaType]; ok {
				desc.Annotations = map[string]string{UncompressedSizeAnnotation: size}
			}
			manifest.Layers = append(manifest.Layers, desc)
		}
	}
	raw, err := json.Marshal(manifest)
	require.NoError(t, err)
	desc := push(ocispec.MediaTypeImageManifest, raw)
	require.NoError(t, store.Tag(ctx, desc, "latest"))
	return store
}

func validArtifact(t *testing.T) artifact {
	rootfs := append([]byte("ext4"), make([]byte, 64<<10)...)
	return artifact{
		artifactType: ArtifactType,
		layers: map[string][]byte{
			KernelMediaType: compress(t, []byte("kernel")),
			RootfsMediaType: compress(t, rootfs),
			InfoMediaType:   []byte(`{"image":"ubuntu-24.04","version":"20261130.1","kernel_version":"6.18.66","tools":{"actions-runner":"2.338.2"}}`),
		},
		uncompressed: map[string]string{
			KernelMediaType: "6",
			RootfsMediaType: strconv.Itoa(len(rootfs)),
		},
	}
}

// countingTarget counts blob fetches.
type countingTarget struct {
	*memory.Store
	fetches int
}

func (c *countingTarget) Fetch(ctx context.Context, desc ocispec.Descriptor) (io.ReadCloser, error) {
	c.fetches++
	return c.Store.Fetch(ctx, desc)
}

func TestPull(t *testing.T) {
	ctx := context.Background()
	target := &countingTarget{Store: pushArtifact(t, validArtifact(t))}
	s := &Store{Dir: t.TempDir()}

	img, err := s.Pull(ctx, target, "registry.example/images/ubuntu-24.04:latest", "latest")
	require.NoError(t, err)

	assert.True(t, strings.HasPrefix(img.Key, "sha256-"))
	digest := strings.Replace(img.Key, "-", ":", 1)
	assert.Equal(t, "registry.example/images/ubuntu-24.04:latest@"+digest, img.Source)
	assert.Equal(t, filepath.Join(s.Dir, img.Key, KernelFile), img.Kernel)
	kernel, err := os.ReadFile(img.Kernel)
	require.NoError(t, err)
	assert.Equal(t, "kernel", string(kernel))
	rootfs, err := os.ReadFile(img.Rootfs)
	require.NoError(t, err)
	assert.Equal(t, append([]byte("ext4"), make([]byte, 64<<10)...), rootfs)
	assert.Equal(t, "20261130.1", img.Info.Version)
	assert.Equal(t, "2.338.2", img.Info.Tools["actions-runner"])

	// A second pull of the same digest uses the store, after checking the
	// manifest again.
	fetches := target.fetches
	again, err := s.Pull(ctx, target, "registry.example/images/ubuntu-24.04:latest", "latest")
	require.NoError(t, err)
	assert.Equal(t, img.Key, again.Key)
	assert.Equal(t, "6.18.66", again.Info.KernelVersion)
	assert.Equal(t, fetches+1, target.fetches, "only the manifest")
	// A source that already names the digest names it once. (The test
	// registry resolves tags only, so the reference is the tag.)
	pinned, err := s.Pull(ctx, target, "registry.example/images/ubuntu-24.04@"+digest, "latest")
	require.NoError(t, err)
	assert.Equal(t, "registry.example/images/ubuntu-24.04@"+digest, pinned.Source)

	entries, err := os.ReadDir(s.Dir)
	require.NoError(t, err)
	assert.Len(t, entries, 1, "no temporary directories left behind")
}

func TestPullRejectsOtherArtifacts(t *testing.T) {
	ctx := context.Background()

	wrongType := validArtifact(t)
	wrongType.artifactType = "application/vnd.example.other"
	_, err := (&Store{Dir: t.TempDir()}).Pull(ctx, pushArtifact(t, wrongType), "x", "latest")
	assert.ErrorContains(t, err, "artifact type")

	missing := validArtifact(t)
	delete(missing.layers, RootfsMediaType)
	_, err = (&Store{Dir: t.TempDir()}).Pull(ctx, pushArtifact(t, missing), "x", "latest")
	assert.ErrorContains(t, err, "no "+RootfsMediaType)

	notZstd := validArtifact(t)
	notZstd.layers[KernelMediaType] = []byte("plain")
	s := &Store{Dir: t.TempDir()}
	_, err = s.Pull(ctx, pushArtifact(t, notZstd), "x", "latest")
	assert.ErrorContains(t, err, "kernel")
	entries, _ := os.ReadDir(s.Dir)
	assert.Empty(t, entries, "a failed pull leaves nothing behind")
}

func TestLocal(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, KernelFile), []byte("k"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, RootfsFile), []byte("r"), 0o644))
	s := &Store{Dir: t.TempDir()}

	img, err := s.Get(context.Background(), dir)
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(dir, KernelFile), img.Kernel)
	assert.True(t, strings.HasPrefix(img.Key, "local-"))

	// A rebuilt root file system gets a new key.
	later := time.Now().Add(time.Minute)
	require.NoError(t, os.Chtimes(filepath.Join(dir, RootfsFile), later, later))
	rebuilt, err := s.Local(dir)
	require.NoError(t, err)
	assert.NotEqual(t, img.Key, rebuilt.Key)

	require.NoError(t, os.Remove(filepath.Join(dir, KernelFile)))
	_, err = s.Local(dir)
	assert.Error(t, err)
}

func TestPrepare(t *testing.T) {
	dir := t.TempDir()
	rootfs := filepath.Join(dir, RootfsFile)
	require.NoError(t, os.WriteFile(rootfs, make([]byte, 4096), 0o644))
	var calls []string
	s := &Store{Dir: filepath.Join(dir, "store"), Run: func(_ context.Context, name string, args ...string) ([]byte, error) {
		calls = append(calls, name)
		if name == "cp" {
			data, err := os.ReadFile(args[len(args)-2])
			if err != nil {
				return nil, err
			}
			return nil, os.WriteFile(args[len(args)-1], data, 0o600)
		}
		return nil, nil
	}}
	img := &Image{Key: "sha256-abc", Rootfs: rootfs}

	path, err := s.Prepare(context.Background(), img, 1<<30)
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(s.Dir, "sha256-abc", "rootfs-1073741824.ext4"), path)
	assert.Equal(t, []string{"cp", "truncate", "e2fsck", "resize2fs"}, calls)
	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o644), info.Mode().Perm())

	// Prepared once per size.
	calls = nil
	_, err = s.Prepare(context.Background(), img, 1<<30)
	require.NoError(t, err)
	assert.Empty(t, calls)

	_, err = s.Prepare(context.Background(), img, 1024)
	assert.ErrorContains(t, err, "smaller")
}

func TestPrepareAsAnUnprivilegedUser(t *testing.T) {
	dir := t.TempDir()
	rootfs := filepath.Join(dir, RootfsFile)
	require.NoError(t, os.WriteFile(rootfs, make([]byte, 4096), 0o644))
	// The test's own user, since only root can give a file away.
	user := &syscall.Credential{Uid: uint32(os.Getuid()), Gid: uint32(os.Getgid())}
	var mu sync.Mutex
	var users []*syscall.Credential
	s := &Store{
		Dir:  filepath.Join(dir, "store"),
		User: user,
		Run: func(context.Context, string, ...string) ([]byte, error) {
			t.Error("nothing runs as root")
			return nil, nil
		},
		RunAs: func(_ context.Context, cred *syscall.Credential, name string, args ...string) ([]byte, error) {
			mu.Lock()
			users = append(users, cred)
			mu.Unlock()
			if name == "cp" {
				data, err := os.ReadFile(args[len(args)-2])
				if err != nil {
					return nil, err
				}
				return nil, os.WriteFile(args[len(args)-1], data, 0o600)
			}
			return nil, nil
		},
	}
	img := &Image{Key: "sha256-abc", Rootfs: rootfs}
	// Two sizes at once, each in a file of its own.
	var wg sync.WaitGroup
	for _, size := range []int64{1 << 30, 2 << 30} {
		wg.Go(func() {
			_, err := s.Prepare(context.Background(), img, size)
			assert.NoError(t, err)
		})
	}
	wg.Wait()
	assert.Len(t, users, 8)
	for _, u := range users {
		assert.Same(t, user, u)
	}
	entries, err := os.ReadDir(filepath.Join(s.Dir, "sha256-abc"))
	require.NoError(t, err)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	assert.Equal(t, []string{"rootfs-1073741824.ext4", "rootfs-2147483648.ext4"}, names, "no temporary files left")
}

func TestDockerConfigPath(t *testing.T) {
	env := func(vars map[string]string) func(string) string {
		return func(k string) string { return vars[k] }
	}
	root := func() (*user.User, error) { return &user.User{HomeDir: "/root"}, nil }
	noUser := func() (*user.User, error) { return nil, os.ErrNotExist }

	assert.Equal(t, "/etc/fcs/docker/config.json", DockerConfigPath(env(map[string]string{"DOCKER_CONFIG": "/etc/fcs/docker", "HOME": "/home/x"}), root))
	assert.Equal(t, "/home/x/.docker/config.json", DockerConfigPath(env(map[string]string{"HOME": "/home/x"}), root))
	assert.Equal(t, "/root/.docker/config.json", DockerConfigPath(env(nil), root), "systemd services have no HOME")
	assert.Empty(t, DockerConfigPath(env(nil), noUser))
}

func TestPrune(t *testing.T) {
	s := &Store{Dir: t.TempDir()}
	for _, name := range []string{"sha256-keep", "sha256-old", "local-old", ".pull-123"} {
		require.NoError(t, os.MkdirAll(filepath.Join(s.Dir, name), 0o755))
	}
	require.NoError(t, os.MkdirAll(filepath.Join(s.Dir, "sha256-also"), 0o755))
	require.NoError(t, s.Prune(&Image{Key: "sha256-keep"}, &Image{Key: "sha256-also"}))
	entries, err := os.ReadDir(s.Dir)
	require.NoError(t, err)
	require.Len(t, entries, 2)
	assert.Equal(t, "sha256-also", entries[0].Name())
	assert.Equal(t, "sha256-keep", entries[1].Name())
}

func TestExecAsPassesNoEnvironment(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "ghp_fake-test-token")
	self := &syscall.Credential{Uid: uint32(os.Getuid()), Gid: uint32(os.Getgid())}
	if os.Getuid() != 0 {
		// Only root may set its supplementary groups, even to none.
		t.Skip("needs root")
	}
	out, err := execAs(context.Background(), self, "env")
	require.NoError(t, err)
	assert.Equal(t, "PATH=/usr/sbin:/usr/bin:/sbin:/bin\nLC_ALL=C\n", string(out))
}

func TestPullSetsModesWhateverTheUmask(t *testing.T) {
	old := syscall.Umask(0o077)
	defer syscall.Umask(old)
	s := &Store{Dir: filepath.Join(t.TempDir(), "images"), User: &syscall.Credential{Uid: uint32(os.Getuid()), Gid: uint32(os.Getgid())}}
	img, err := s.Pull(context.Background(), pushArtifact(t, validArtifact(t)), "x", "latest")
	require.NoError(t, err)
	// The unprivileged preparer has to reach and read them.
	for path, want := range map[string]os.FileMode{
		s.Dir:                    0o755,
		filepath.Dir(img.Rootfs): 0o755,
		img.Rootfs:               0o644,
		img.Kernel:               0o644,
		filepath.Join(filepath.Dir(img.Rootfs), InfoFile): 0o644,
	} {
		info, err := os.Stat(path)
		require.NoError(t, err)
		assert.Equal(t, want, info.Mode().Perm(), path)
	}
}

func TestConcurrentPreparesOfTheSameSize(t *testing.T) {
	dir := t.TempDir()
	rootfs := filepath.Join(dir, RootfsFile)
	require.NoError(t, os.WriteFile(rootfs, make([]byte, 4096), 0o644))
	var mu sync.Mutex
	temps := map[string]bool{}
	arrived := make(chan struct{}, 2)
	both := make(chan struct{})
	s := &Store{Dir: filepath.Join(dir, "store"), Run: func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name != "cp" {
			return nil, nil
		}
		dst := args[len(args)-1]
		mu.Lock()
		temps[dst] = true
		mu.Unlock()
		// Both preparations are in cp at once.
		arrived <- struct{}{}
		<-both
		return nil, os.WriteFile(dst, make([]byte, 4096), 0o600)
	}}
	go func() { <-arrived; <-arrived; close(both) }()
	img := &Image{Key: "sha256-abc", Rootfs: rootfs}
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			path, err := s.Prepare(context.Background(), img, 1<<30)
			assert.NoError(t, err)
			assert.Equal(t, filepath.Join(s.Dir, "sha256-abc", "rootfs-1073741824.ext4"), path)
		})
	}
	wg.Wait()
	assert.Len(t, temps, 2, "each in a file of its own")
	entries, err := os.ReadDir(filepath.Join(s.Dir, "sha256-abc"))
	require.NoError(t, err)
	require.Len(t, entries, 1, "no temporary files left")
}

func TestExecAsSwitchesUser(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("needs root")
	}
	nobody := &syscall.Credential{Uid: 65534, Gid: 65534}
	out, err := execAs(context.Background(), nobody, "sh", "-c", "id -u; id -g; id -G")
	require.NoError(t, err)
	assert.Equal(t, "65534\n65534\n65534\n", string(out), "the user, its group, and no supplementary groups")
}

func TestModesWithoutAUserFollowTheUmask(t *testing.T) {
	old := syscall.Umask(0o077)
	defer syscall.Umask(old)
	s := &Store{Dir: filepath.Join(t.TempDir(), "images")}
	img, err := s.Pull(context.Background(), pushArtifact(t, validArtifact(t)), "x", "latest")
	require.NoError(t, err)
	info, err := os.Stat(img.Rootfs)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm(), "the single service keeps its umask")

	// Later with a User, the cached image is made reachable.
	s.User = &syscall.Credential{Uid: uint32(os.Getuid()), Gid: uint32(os.Getgid())}
	again, err := s.Pull(context.Background(), pushArtifact(t, validArtifact(t)), "x", "latest")
	require.NoError(t, err)
	for path, want := range map[string]os.FileMode{s.Dir: 0o755, filepath.Dir(again.Rootfs): 0o755, again.Rootfs: 0o644, again.Kernel: 0o644} {
		info, err := os.Stat(path)
		require.NoError(t, err)
		assert.Equal(t, want, info.Mode().Perm(), path)
	}
}

func TestPrepareALocalImageAsAUserWhateverTheUmask(t *testing.T) {
	old := syscall.Umask(0o077)
	defer syscall.Umask(old)
	dir := t.TempDir()
	s := &Store{
		Dir:   filepath.Join(dir, "store"),
		User:  &syscall.Credential{Uid: uint32(os.Getuid()), Gid: uint32(os.Getgid())},
		RunAs: func(context.Context, *syscall.Credential, string, ...string) ([]byte, error) { return nil, nil },
	}
	rootfs := filepath.Join(dir, RootfsFile)
	require.NoError(t, os.WriteFile(rootfs, make([]byte, 4096), 0o644))
	_, err := s.Prepare(context.Background(), &Image{Key: "local-abc", Rootfs: rootfs}, 1<<30)
	require.NoError(t, err)
	for _, path := range []string{s.Dir, filepath.Join(s.Dir, "local-abc")} {
		info, err := os.Stat(path)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o755), info.Mode().Perm(), path)
	}
}
