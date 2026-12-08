package image

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"

	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2"
	"oras.land/oras-go/v2/content"
)

// UncompressedSizeAnnotation holds a layer's size uncompressed, in bytes as a
// decimal string. Hosts set that much disk aside before they pull, and stop a
// layer that decompresses to more. See docs/design/09-runner-images.md.
const UncompressedSizeAnnotation = "vnd.pipelineorbit.firecracker.uncompressed-size"

// contractVersions maps the artifact types this build can run to the
// version of the runner contract each one carries.
var contractVersions = map[string]int{
	ArtifactType: 1,
}

// Limits on what a registry can make a host fetch or write.
const (
	maxManifestBytes = 4 << 20
	maxInfoBytes     = 1 << 20
	maxKernelBytes   = 512 << 20
	// The largest disk a runner can have (diskGiB up to 16384).
	maxRootfsBytes = 16 << 40
)

// ErrNotRunnerImage means a manifest isn't an image this build can run.
var ErrNotRunnerImage = errors.New("not a runner image")

// Layer is a compressed layer and its size uncompressed.
type Layer struct {
	ocispec.Descriptor
	Uncompressed int64
}

// Manifest is a checked runner image manifest.
type Manifest struct {
	// ContractVersion is the runner contract the image meets.
	ContractVersion int
	Kernel          Layer
	Rootfs          Layer
	// Info is the optional image info layer.
	Info        *ocispec.Descriptor
	Annotations map[string]string
}

// Version is the manifest's org.opencontainers.image.version annotation.
func (m *Manifest) Version() string { return m.Annotations[ocispec.AnnotationVersion] }

// Source is the manifest's org.opencontainers.image.source annotation.
func (m *Manifest) Source() string { return m.Annotations[ocispec.AnnotationSource] }

// CheckManifest checks that a manifest is a runner image this build knows:
// a contract version it can run, one kernel and one root file system layer,
// each declaring a plausible size uncompressed, and at most one image info
// layer. It reads nothing but the manifest.
func CheckManifest(m ocispec.Manifest) (*Manifest, error) {
	artifactType := manifestArtifactType(m)
	version, ok := contractVersions[artifactType]
	if !ok {
		return nil, fmt.Errorf("%w: artifact type %q isn't a runner contract version this build knows (%q)", ErrNotRunnerImage, artifactType, ArtifactType)
	}
	out := &Manifest{ContractVersion: version, Annotations: m.Annotations}
	seen := map[string]bool{}
	for _, layer := range m.Layers {
		if seen[layer.MediaType] {
			return nil, fmt.Errorf("%w: more than one %s layer", ErrNotRunnerImage, layer.MediaType)
		}
		seen[layer.MediaType] = true
		switch layer.MediaType {
		case KernelMediaType:
			size, err := declaredSize(layer, maxKernelBytes)
			if err != nil {
				return nil, fmt.Errorf("%w: kernel: %w", ErrNotRunnerImage, err)
			}
			out.Kernel = Layer{Descriptor: layer, Uncompressed: size}
		case RootfsMediaType:
			size, err := declaredSize(layer, maxRootfsBytes)
			if err != nil {
				return nil, fmt.Errorf("%w: root file system: %w", ErrNotRunnerImage, err)
			}
			out.Rootfs = Layer{Descriptor: layer, Uncompressed: size}
		case InfoMediaType:
			if layer.Size > maxInfoBytes {
				return nil, fmt.Errorf("%w: image info is %d bytes, more than %d", ErrNotRunnerImage, layer.Size, maxInfoBytes)
			}
			info := layer
			out.Info = &info
		}
	}
	for mediaType, layer := range map[string]Layer{KernelMediaType: out.Kernel, RootfsMediaType: out.Rootfs} {
		if layer.MediaType == "" {
			return nil, fmt.Errorf("%w: no %s layer", ErrNotRunnerImage, mediaType)
		}
	}
	return out, nil
}

func declaredSize(layer ocispec.Descriptor, limit int64) (int64, error) {
	raw, ok := layer.Annotations[UncompressedSizeAnnotation]
	if !ok {
		return 0, fmt.Errorf("no %s annotation: build the image with a newer build.sh or fc-scaleset image push", UncompressedSizeAnnotation)
	}
	size, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || size <= 0 {
		return 0, fmt.Errorf("%s annotation %q isn't a positive number of bytes", UncompressedSizeAnnotation, raw)
	}
	if size > limit {
		return 0, fmt.Errorf("declares %d bytes uncompressed, more than %d", size, limit)
	}
	if layer.Size <= 0 {
		return 0, fmt.Errorf("its descriptor has no size")
	}
	// zstd adds little to data it can't compress, and a pull reads the
	// whole part before it checks the digest, so a bigger part is refused
	// before anything is fetched. Skippable frames would otherwise let a
	// part declared small run to terabytes without producing any output.
	if limit := maxCompressed(size); layer.Size > limit {
		return 0, fmt.Errorf("is %d bytes compressed, more than the %d it could take for %d bytes uncompressed", layer.Size, limit, size)
	}
	return size, nil
}

// maxCompressed is the most a part of uncompressed bytes may take
// compressed: far above zstd's worst case, which adds a few bytes for each
// 128 KiB block.
func maxCompressed(uncompressed int64) int64 {
	return uncompressed + uncompressed/64 + 64<<10
}

// FetchManifest resolves reference in src and checks its manifest.
func FetchManifest(ctx context.Context, src oras.ReadOnlyTarget, reference string) (ocispec.Descriptor, *Manifest, error) {
	desc, err := src.Resolve(ctx, reference)
	if err != nil {
		return ocispec.Descriptor{}, nil, fmt.Errorf("failed to resolve %s: %w", reference, err)
	}
	m, err := fetchManifest(ctx, src, desc)
	return desc, m, err
}

// fetchManifest fetches the manifest desc names, at most 4 MiB, and checks it.
func fetchManifest(ctx context.Context, src content.Fetcher, desc ocispec.Descriptor) (*Manifest, error) {
	if desc.MediaType != ocispec.MediaTypeImageManifest {
		return nil, fmt.Errorf("%w: it's a %s, not an image manifest", ErrNotRunnerImage, desc.MediaType)
	}
	if desc.Size <= 0 || desc.Size > maxManifestBytes {
		return nil, fmt.Errorf("%w: the manifest is %d bytes", ErrNotRunnerImage, desc.Size)
	}
	raw, err := content.FetchAll(ctx, src, desc)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch the manifest: %w", err)
	}
	var m ocispec.Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("%w: failed to parse the manifest: %w", ErrNotRunnerImage, err)
	}
	return CheckManifest(m)
}

// limitedWriter fails a write that would take it past its limit.
type limitedWriter struct {
	w       io.Writer
	limit   int64
	written int64
}

var errTooBig = errors.New("decompresses to more than the layer declares")

func (l *limitedWriter) Write(p []byte) (int, error) {
	if l.written+int64(len(p)) > l.limit {
		return 0, errTooBig
	}
	n, err := l.w.Write(p)
	l.written += int64(n)
	return n, err
}
