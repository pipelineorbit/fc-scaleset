package image

import (
	"bytes"
	"context"
	"crypto/sha256"
	"debug/elf"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2"
	"oras.land/oras-go/v2/content"
)

// PushOptions configure Push.
type PushOptions struct {
	// Annotations are added to the manifest's, replacing any of the same
	// name. org.opencontainers.image.created defaults to now, and
	// org.opencontainers.image.version to image.json's version.
	Annotations map[string]string
	Logger      *slog.Logger
	// Now returns the time; time.Now if nil.
	Now func() time.Time
}

// Push makes a runner image artifact from a directory with vmlinux,
// rootfs.ext4 and, optionally, image.json (the layout fc-runner-images'
// build.sh writes), pushes it to dst and tags it. It checks that the kernel
// is an x86_64 ELF file and the root file system is ext4, and declares each
// layer's size uncompressed.
func Push(ctx context.Context, dir string, dst oras.Target, tag string, opts PushOptions) (ocispec.Descriptor, error) {
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	kernel := filepath.Join(dir, KernelFile)
	rootfs := filepath.Join(dir, RootfsFile)
	if err := checkKernel(kernel); err != nil {
		return ocispec.Descriptor{}, err
	}
	if err := checkRootfs(rootfs); err != nil {
		return ocispec.Descriptor{}, err
	}
	// Refused before anything is compressed or pushed: CheckManifest would
	// refuse the image anyway.
	for path, limit := range map[string]int64{kernel: maxKernelBytes, rootfs: maxRootfsBytes} {
		if fi, err := os.Stat(path); err != nil {
			return ocispec.Descriptor{}, err
		} else if fi.Size() > limit {
			return ocispec.Descriptor{}, fmt.Errorf("%s is %d bytes, more than the %d a runner image may have", path, fi.Size(), limit)
		}
	}
	annotations := map[string]string{ocispec.AnnotationCreated: opts.Now().UTC().Format(time.RFC3339)}
	var info []byte
	switch raw, err := readLimited(filepath.Join(dir, InfoFile), maxInfoBytes+1); {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return ocispec.Descriptor{}, err
	default:
		var parsed Info
		if len(raw) > maxInfoBytes {
			return ocispec.Descriptor{}, fmt.Errorf("%s is more than %d bytes", InfoFile, maxInfoBytes)
		}
		if err := json.Unmarshal(raw, &parsed); err != nil {
			return ocispec.Descriptor{}, fmt.Errorf("%s isn't a JSON object: %w", InfoFile, err)
		}
		if parsed.Version != "" {
			annotations[ocispec.AnnotationVersion] = parsed.Version
		}
		info = raw
	}
	maps.Copy(annotations, opts.Annotations)

	tmp, err := os.MkdirTemp("", "fc-scaleset-push-")
	if err != nil {
		return ocispec.Descriptor{}, err
	}
	defer os.RemoveAll(tmp)

	var layers []ocispec.Descriptor
	for _, l := range []struct{ path, mediaType string }{{kernel, KernelMediaType}, {rootfs, RootfsMediaType}} {
		opts.Logger.Info("Compressing", slog.String("file", l.path))
		desc, err := pushCompressed(ctx, dst, l.path, l.mediaType, tmp)
		if err != nil {
			return ocispec.Descriptor{}, fmt.Errorf("failed to push %s: %w", filepath.Base(l.path), err)
		}
		layers = append(layers, desc)
	}
	if info != nil {
		desc := content.NewDescriptorFromBytes(InfoMediaType, info)
		if exists, err := dst.Exists(ctx, desc); err != nil || !exists {
			if err := dst.Push(ctx, desc, bytes.NewReader(info)); err != nil {
				return ocispec.Descriptor{}, fmt.Errorf("failed to push %s: %w", InfoFile, err)
			}
		}
		desc.Annotations = map[string]string{ocispec.AnnotationTitle: InfoFile}
		layers = append(layers, desc)
	}
	// A push that succeeds never replaces a tag with an image this build
	// would refuse.
	if _, err := CheckManifest(ocispec.Manifest{MediaType: ocispec.MediaTypeImageManifest, ArtifactType: ArtifactType, Layers: layers}); err != nil {
		return ocispec.Descriptor{}, err
	}
	manifest, err := oras.PackManifest(ctx, dst, oras.PackManifestVersion1_1, ArtifactType, oras.PackManifestOptions{
		Layers:              layers,
		ManifestAnnotations: annotations,
	})
	if err != nil {
		return ocispec.Descriptor{}, fmt.Errorf("failed to push the manifest: %w", err)
	}
	if err := dst.Tag(ctx, manifest, tag); err != nil {
		return ocispec.Descriptor{}, fmt.Errorf("failed to tag the manifest %s: %w", tag, err)
	}
	return manifest, nil
}

// pushCompressed compresses path with zstd into a temporary file, then pushes
// it with its size uncompressed in an annotation. Root file systems run to
// gigabytes, so nothing is held in memory.
func pushCompressed(ctx context.Context, dst oras.Target, path, mediaType, tmpDir string) (ocispec.Descriptor, error) {
	in, err := os.Open(path)
	if err != nil {
		return ocispec.Descriptor{}, err
	}
	defer in.Close()
	out, err := os.CreateTemp(tmpDir, "layer-")
	if err != nil {
		return ocispec.Descriptor{}, err
	}
	defer out.Close()
	hash := sha256.New()
	enc, err := zstd.NewWriter(io.MultiWriter(out, hash), zstd.WithEncoderLevel(zstd.SpeedBetterCompression))
	if err != nil {
		return ocispec.Descriptor{}, err
	}
	uncompressed, err := io.Copy(enc, contextReader{ctx, in})
	if err != nil {
		enc.Close()
		return ocispec.Descriptor{}, err
	}
	if err := enc.Close(); err != nil {
		return ocispec.Descriptor{}, err
	}
	size, err := out.Seek(0, io.SeekCurrent)
	if err != nil {
		return ocispec.Descriptor{}, err
	}
	if _, err := out.Seek(0, io.SeekStart); err != nil {
		return ocispec.Descriptor{}, err
	}
	desc := ocispec.Descriptor{
		MediaType: mediaType,
		Digest:    digest.NewDigestFromEncoded(digest.SHA256, hex.EncodeToString(hash.Sum(nil))),
		Size:      size,
		Annotations: map[string]string{
			ocispec.AnnotationTitle:    filepath.Base(path) + ".zst",
			UncompressedSizeAnnotation: strconv.FormatInt(uncompressed, 10),
		},
	}
	if exists, err := dst.Exists(ctx, desc); err == nil && exists {
		return desc, nil
	}
	return desc, dst.Push(ctx, desc, out)
}

func checkKernel(path string) error {
	f, err := elf.Open(path)
	if err != nil {
		return fmt.Errorf("%s isn't an ELF kernel (Firecracker boots an uncompressed vmlinux): %w", path, err)
	}
	defer f.Close()
	if f.Machine != elf.EM_X86_64 {
		return fmt.Errorf("%s is a kernel for %s, not x86_64", path, f.Machine)
	}
	return nil
}

// ext4 (and ext2 and ext3) keep the magic number 0xEF53 at byte 1080, in the
// superblock.
func checkRootfs(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	magic := make([]byte, 2)
	if _, err := f.ReadAt(magic, 1080); err != nil || magic[0] != 0x53 || magic[1] != 0xEF {
		return fmt.Errorf("%s isn't an ext4 file system", path)
	}
	return nil
}

// readLimited reads at most limit bytes of a file, so a huge or sparse file
// can't exhaust memory before its size is checked.
func readLimited(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, limit))
}
