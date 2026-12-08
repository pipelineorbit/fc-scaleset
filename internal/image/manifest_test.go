package image

import (
	"bytes"
	"context"
	"debug/elf"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"oras.land/oras-go/v2/content/memory"
)

func TestPullChecksTheContract(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		change func(a *artifact)
		want   string
	}{
		"a newer contract version": {
			change: func(a *artifact) { a.artifactType = "application/vnd.pipelineorbit.firecracker.image.v2" },
			want:   `artifact type "application/vnd.pipelineorbit.firecracker.image.v2" isn't a runner contract version this build knows`,
		},
		"no declared size": {
			change: func(a *artifact) { delete(a.uncompressed, RootfsMediaType) },
			want:   "root file system: no " + UncompressedSizeAnnotation + " annotation",
		},
		"a size that isn't a number": {
			change: func(a *artifact) { a.uncompressed[KernelMediaType] = "6 bytes" },
			want:   "isn't a positive number of bytes",
		},
		"a kernel bigger than any kernel": {
			change: func(a *artifact) { a.uncompressed[KernelMediaType] = strconv.Itoa(1 << 30) },
			want:   "more than",
		},
	} {
		t.Run(name, func(t *testing.T) {
			a := validArtifact(t)
			tc.change(&a)
			s := &Store{Dir: t.TempDir()}
			_, err := s.Pull(ctx, pushArtifact(t, a), "x", "latest")
			require.ErrorIs(t, err, ErrNotRunnerImage)
			assert.ErrorContains(t, err, tc.want)
			entries, _ := os.ReadDir(s.Dir)
			assert.Empty(t, entries, "nothing is fetched or written")
		})
	}
}

func TestPullChecksACachedImage(t *testing.T) {
	// An image an older release pulled, before sizes were declared.
	ctx := context.Background()
	a := validArtifact(t)
	delete(a.uncompressed, RootfsMediaType)
	registry := pushArtifact(t, a)
	desc, err := registry.Resolve(ctx, "latest")
	require.NoError(t, err)
	s := &Store{Dir: t.TempDir()}
	cached := filepath.Join(s.Dir, strings.ReplaceAll(desc.Digest.String(), ":", "-"))
	require.NoError(t, os.MkdirAll(cached, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(cached, RootfsFile), []byte("ext4"), 0o644))

	_, err = s.Pull(ctx, registry, "x", "latest")
	require.ErrorIs(t, err, ErrNotRunnerImage)
}

func TestPullStopsAtTheDeclaredSize(t *testing.T) {
	ctx := context.Background()

	tooBig := validArtifact(t)
	// A root file system that decompresses to far more than it declares.
	tooBig.layers[RootfsMediaType] = compress(t, make([]byte, 8<<20))
	tooBig.uncompressed[RootfsMediaType] = "4096"
	s := &Store{Dir: t.TempDir()}
	_, err := s.Pull(ctx, pushArtifact(t, tooBig), "x", "latest")
	require.ErrorContains(t, err, "root file system: decompresses to more than the layer declares (4096 bytes)")
	entries, _ := os.ReadDir(s.Dir)
	assert.Empty(t, entries, "the partial download is deleted")

	tooSmall := validArtifact(t)
	tooSmall.uncompressed[KernelMediaType] = "7"
	_, err = (&Store{Dir: t.TempDir()}).Pull(ctx, pushArtifact(t, tooSmall), "x", "latest")
	require.ErrorContains(t, err, "kernel: decompresses to 6 bytes, but the layer declares 7")
}

func TestPullWithoutImageInfo(t *testing.T) {
	a := validArtifact(t)
	delete(a.layers, InfoMediaType)
	s := &Store{Dir: t.TempDir()}
	img, err := s.Pull(context.Background(), pushArtifact(t, a), "x", "latest")
	require.NoError(t, err)
	assert.Empty(t, img.Info.Version)

	again, err := s.Pull(context.Background(), pushArtifact(t, a), "x", "latest")
	require.NoError(t, err, "a stored image without info is still complete")
	assert.Equal(t, img.Key, again.Key)
}

func TestCheckManifest(t *testing.T) {
	m := ocispec.Manifest{
		ArtifactType: ArtifactType,
		Annotations:  map[string]string{ocispec.AnnotationVersion: "20261208.3", ocispec.AnnotationSource: "https://github.com/acme/images"},
		Layers: []ocispec.Descriptor{
			{MediaType: KernelMediaType, Size: 10, Annotations: map[string]string{UncompressedSizeAnnotation: "30"}},
			{MediaType: RootfsMediaType, Size: 20, Annotations: map[string]string{UncompressedSizeAnnotation: "4096"}},
			{MediaType: "application/vnd.example.extra", Size: 1},
		},
	}
	checked, err := CheckManifest(m)
	require.NoError(t, err)
	assert.Equal(t, 1, checked.ContractVersion)
	assert.Equal(t, int64(30), checked.Kernel.Uncompressed)
	assert.Equal(t, int64(4096), checked.Rootfs.Uncompressed)
	assert.Nil(t, checked.Info)
	assert.Equal(t, "20261208.3", checked.Version())
	assert.Equal(t, "https://github.com/acme/images", checked.Source())

	huge := m
	huge.Layers = slices.Clone(m.Layers)
	huge.Layers[0].Size = 1 << 40
	_, err = CheckManifest(huge)
	require.ErrorIs(t, err, ErrNotRunnerImage)
	require.ErrorContains(t, err, "kernel: is 1099511627776 bytes compressed")

	m.Layers = append(m.Layers, m.Layers[0])
	_, err = CheckManifest(m)
	require.ErrorContains(t, err, "more than one "+KernelMediaType)
}

// testKernel writes the header of an ELF file for machine.
func testKernel(t *testing.T, path string, machine elf.Machine) {
	t.Helper()
	h := elf.Header64{
		Ident:   [elf.EI_NIDENT]byte{0x7f, 'E', 'L', 'F', byte(elf.ELFCLASS64), byte(elf.ELFDATA2LSB), byte(elf.EV_CURRENT)},
		Type:    uint16(elf.ET_EXEC),
		Machine: uint16(machine),
		Version: uint32(elf.EV_CURRENT),
		Ehsize:  64,
	}
	var buf bytes.Buffer
	require.NoError(t, binary.Write(&buf, binary.LittleEndian, h))
	buf.Write(make([]byte, 4096))
	require.NoError(t, os.WriteFile(path, buf.Bytes(), 0o644))
}

// testRootfs writes a sparse file with ext4's superblock magic.
func testRootfs(t *testing.T, path string, size int64) {
	t.Helper()
	f, err := os.Create(path)
	require.NoError(t, err)
	_, err = f.WriteAt([]byte{0x53, 0xEF}, 1080)
	require.NoError(t, err)
	require.NoError(t, f.Truncate(size))
	require.NoError(t, f.Close())
}

func TestPushPullExport(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	testKernel(t, filepath.Join(dir, KernelFile), elf.EM_X86_64)
	testRootfs(t, filepath.Join(dir, RootfsFile), 64<<20)
	require.NoError(t, os.WriteFile(filepath.Join(dir, InfoFile), []byte(`{"version":"20261208.1","tools":{"actions-runner":"2.338.2"}}`), 0o644))

	registry := memory.New()
	now := func() time.Time { return time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC) }
	desc, err := Push(ctx, dir, registry, "dev", PushOptions{Now: now, Annotations: map[string]string{ocispec.AnnotationSource: "https://github.com/acme/images"}})
	require.NoError(t, err)

	_, m, err := FetchManifest(ctx, registry, "dev")
	require.NoError(t, err)
	assert.Equal(t, int64(64<<20), m.Rootfs.Uncompressed)
	assert.Equal(t, "20261208.1", m.Version(), "the version comes from image.json")
	assert.Equal(t, "https://github.com/acme/images", m.Source())
	assert.Equal(t, "2026-12-08T12:00:00Z", m.Annotations[ocispec.AnnotationCreated])
	assert.Less(t, m.Rootfs.Size, int64(1<<20), "a sparse root file system compresses to almost nothing")

	again, err := Push(ctx, dir, registry, "dev", PushOptions{Now: now, Annotations: map[string]string{ocispec.AnnotationSource: "https://github.com/acme/images"}})
	require.NoError(t, err)
	assert.Equal(t, desc.Digest, again.Digest, "pushing the same files again gives the same manifest")

	s := &Store{Dir: t.TempDir()}
	img, err := s.Pull(ctx, registry, "registry.example/acme/images:dev", "dev")
	require.NoError(t, err)
	assert.Equal(t, "20261208.1", img.Info.Version)

	out := filepath.Join(t.TempDir(), "exported")
	require.NoError(t, img.Export(context.Background(), out))
	for _, name := range []string{KernelFile, RootfsFile, InfoFile} {
		want, err := os.ReadFile(filepath.Join(dir, name))
		require.NoError(t, err)
		got, err := os.ReadFile(filepath.Join(out, name))
		require.NoError(t, err)
		assert.True(t, bytes.Equal(want, got), name)
	}
	err = img.Export(context.Background(), out)
	require.Error(t, err, "export never replaces files")
	assert.True(t, errors.Is(err, os.ErrExist))
}

func TestPushChecksTheFiles(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	testKernel(t, filepath.Join(dir, KernelFile), elf.EM_AARCH64)
	testRootfs(t, filepath.Join(dir, RootfsFile), 1<<20)
	_, err := Push(ctx, dir, memory.New(), "dev", PushOptions{})
	require.ErrorContains(t, err, "not x86_64")

	testKernel(t, filepath.Join(dir, KernelFile), elf.EM_X86_64)
	require.NoError(t, os.WriteFile(filepath.Join(dir, RootfsFile), make([]byte, 4096), 0o644))
	_, err = Push(ctx, dir, memory.New(), "dev", PushOptions{})
	require.ErrorContains(t, err, "isn't an ext4 file system")

	testRootfs(t, filepath.Join(dir, RootfsFile), 1<<20)
	require.NoError(t, os.WriteFile(filepath.Join(dir, InfoFile), []byte("not json"), 0o644))
	_, err = Push(ctx, dir, memory.New(), "dev", PushOptions{})
	require.ErrorContains(t, err, "isn't a JSON object")

	// A huge, sparse image.json is refused without being read into memory.
	require.NoError(t, os.Truncate(filepath.Join(dir, InfoFile), 8<<30))
	_, err = Push(ctx, dir, memory.New(), "dev", PushOptions{})
	require.ErrorContains(t, err, "more than")
	require.NoError(t, os.Remove(filepath.Join(dir, InfoFile)))

	// A kernel CheckManifest would refuse is never pushed.
	registry := memory.New()
	require.NoError(t, os.Truncate(filepath.Join(dir, KernelFile), maxKernelBytes+1))
	_, err = Push(ctx, dir, registry, "dev", PushOptions{})
	require.ErrorContains(t, err, "more than")
	_, err = registry.Resolve(ctx, "dev")
	require.Error(t, err, "no tag was pushed")
}

func TestPushAndExportStopWhenCancelled(t *testing.T) {
	dir := t.TempDir()
	testKernel(t, filepath.Join(dir, KernelFile), elf.EM_X86_64)
	testRootfs(t, filepath.Join(dir, RootfsFile), 64<<20)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := Push(ctx, dir, memory.New(), "dev", PushOptions{})
	require.ErrorIs(t, err, context.Canceled)

	img := &Image{Kernel: filepath.Join(dir, KernelFile), Rootfs: filepath.Join(dir, RootfsFile)}
	out := t.TempDir()
	require.ErrorIs(t, img.Export(ctx, out), context.Canceled)
	entries, err := os.ReadDir(out)
	require.NoError(t, err)
	assert.Empty(t, entries, "an incomplete file is deleted")

	require.NoError(t, os.WriteFile(filepath.Join(dir, KernelFile), []byte("bzImage"), 0o644))
	_, err = Push(ctx, dir, memory.New(), "dev", PushOptions{})
	require.ErrorContains(t, err, "isn't an ELF kernel")
}
