package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2/registry"

	"github.com/pipelineorbit/fc-scaleset/internal/image"
	"github.com/pipelineorbit/fc-scaleset/internal/store"
	"github.com/pipelineorbit/fc-scaleset/internal/store/db"
)

const (
	// resolveEvery is how often image tags are resolved again.
	resolveEvery = time.Hour
	// resolveTimeout bounds resolving and checking one image.
	resolveTimeout = time.Minute
	// recentDigests is how many digests a scale set remembers, so each
	// server can keep the newest it has ready during a rollout.
	recentDigests = 5
)

// fetchManifest resolves an image reference to its digest and checked
// manifest; tests replace it.
type fetchManifest func(ctx context.Context, ref string) (ocispec.Descriptor, *image.Manifest, error)

// remoteManifest fetches from the image's registry, with the credentials
// the service has always used (DOCKER_CONFIG, else ~/.docker/config.json).
func remoteManifest(ctx context.Context, ref string) (ocispec.Descriptor, *image.Manifest, error) {
	src, reference, err := image.NewRemote(ref)
	if err != nil {
		return ocispec.Descriptor{}, nil, err
	}
	return image.FetchManifest(ctx, src, reference)
}

// imageResolver keeps each scale set's image digest current
// (docs/design/02-controller.md#images-and-firecracker): it resolves the
// configured reference, checks the image meets the runner contract and
// fits the scale set's disk, and only then rolls it out.
type imageResolver struct {
	passMu sync.Mutex
	store  *store.Store
	fetch  fetchManifest
	notify *notifier
	logger *slog.Logger
	now    func() time.Time
	// rolledOut, if set, is told when a scale set has a new digest.
	rolledOut func(scaleSet string)
	// every is resolveEvery; tests shorten it.
	every time.Duration
}

// rejection is a digest that failed the image check, kept in the scale
// set's rejected_digest for the UI.
type rejection struct {
	Digest string `json:"digest,omitempty"`
	Reason string `json:"reason"`
	At     int64  `json:"at"`
}

type imageMetadata struct {
	Version string `json:"version,omitempty"`
	Source  string `json:"source,omitempty"`
}

// pinnedDigest is the digest an image reference names, if it names one.
func pinnedDigest(ref string) string {
	r, err := registry.ParseReference(ref)
	if err != nil {
		return ""
	}
	if strings.HasPrefix(r.Reference, "sha256:") {
		return r.Reference
	}
	return ""
}

// resolve brings one scale set's image up to date. A failure to reach the
// registry changes nothing; an image that fails the check is recorded as
// rejected, and the scale set keeps the digest it has.
func (r *imageResolver) resolve(ctx context.Context, cfg ScaleSetConfig) error {
	r.passMu.Lock()
	defer r.passMu.Unlock()
	row, err := r.store.Read.GetScaleSet(ctx, cfg.Name)
	if err != nil {
		return err
	}
	var currentConfig ScaleSetConfig
	if err := json.Unmarshal([]byte(row.Config), &currentConfig); err != nil {
		return err
	}
	// A list captured before reload may still be queued behind passMu.
	// Never publish a resolution for the previous image or disk shape.
	if row.RemovedAt != nil || currentConfig.Image != cfg.Image || currentConfig.DiskGiB != cfg.DiskGiB {
		return nil
	}
	pinned := pinnedDigest(cfg.Image)
	repo := repositoryOf(cfg.Image)
	if repo == "" {
		return fmt.Errorf("image reference %q doesn't parse", cfg.Image)
	}
	// What's running is unchanged only if it's the same digest from the
	// configured repository: an image copied to another repository moves
	// there, since the old one may be retired.
	current := currentRef(row, repo)
	unchanged := func(digest string) bool { return digest == row.ImageDigest && current == repo+"@"+digest }
	// A digest is never resolved again once it's in use.
	if pinned != "" && unchanged(pinned) {
		return r.clearRejection(ctx, cfg.Name, row)
	}
	ctx, cancel := context.WithTimeout(ctx, resolveTimeout)
	defer cancel()
	desc, m, err := r.fetch(ctx, cfg.Image)
	switch {
	case errors.Is(err, image.ErrNotRunnerImage):
		return r.reject(ctx, cfg.Name, row, desc.Digest.String(), err.Error())
	case err != nil:
		return fmt.Errorf("failed to resolve %s: %w", cfg.Image, err)
	}
	digest := desc.Digest.String()
	if pinned != "" && pinned != digest {
		return r.reject(ctx, cfg.Name, row, digest, fmt.Sprintf("the registry returned %s for %s", digest, pinned))
	}
	metadata := imageMetadata{Version: webClean(m.Version()), Source: webLink(m.Source())}
	metaJSON, _ := json.Marshal(metadata)
	if unchanged(digest) {
		// The configuration resolves to what's running: a rejection of
		// something else no longer applies.
		if row.ImageMetadata == "" {
			if err := r.store.Tx(ctx, func(q *db.Queries) error {
				return q.SetScaleSetImageMetadata(ctx, db.SetScaleSetImageMetadataParams{ImageMetadata: string(metaJSON), Name: cfg.Name, ImageDigest: digest})
			}); err != nil {
				return err
			}
		}
		return r.clearRejection(ctx, cfg.Name, row)
	}
	if limit := int64(cfg.DiskGiB) << 30; m.Rootfs.Uncompressed > limit {
		return r.reject(ctx, cfg.Name, row, digest, fmt.Sprintf("its root file system is %d bytes, more than the scale set's %d GiB disk", m.Rootfs.Uncompressed, cfg.DiskGiB))
	}

	// Kept as full references: the configured repository can change, and
	// an earlier digest is only found under the one it was accepted from.
	var recent []string
	_ = json.Unmarshal([]byte(row.RecentDigests), &recent)
	recent = slices.DeleteFunc(recent, func(r string) bool { return r == digest || digestOf(r) == digest })
	recent = append([]string{repo + "@" + digest}, recent...)
	recent = recent[:min(len(recent), recentDigests)]
	raw, _ := json.Marshal(recent)
	now := r.now()
	if err := r.store.Tx(ctx, func(q *db.Queries) error {
		if err := q.SetScaleSetImage(ctx, db.SetScaleSetImageParams{
			ImageDigest: digest, ImageRootfsBytes: m.Rootfs.Uncompressed, RecentDigests: string(raw), ImageMetadata: string(metaJSON), Name: cfg.Name,
		}); err != nil {
			return err
		}
		msg := fmt.Sprintf("%s rolls out as %s", cfg.Image, digest)
		if v := metadata.Version; v != "" {
			msg += ", version " + v
		}
		return recordEvent(ctx, q, now, event{severity: "info", kind: "image-rollout", object: "scaleset/" + cfg.Name, message: msg})
	}); err != nil {
		return err
	}
	r.logger.Info("rolling out a new image", "scaleSet", cfg.Name, "image", cfg.Image, "digest", digest, "version", metadata.Version)
	// Every server's assignments list images: they all hear about it.
	r.notify.changedAll()
	if r.rolledOut != nil {
		r.rolledOut(cfg.Name)
	}
	return nil
}

// currentRef is the full reference of a scale set's current image, a bare
// digest being under repo.
func currentRef(row db.ScaleSet, repo string) string {
	var recent []string
	_ = json.Unmarshal([]byte(row.RecentDigests), &recent)
	if len(recent) == 0 || row.ImageDigest == "" {
		return ""
	}
	if strings.Contains(recent[0], "@") {
		return recent[0]
	}
	return repo + "@" + recent[0]
}

// clearRejection forgets a rejection that no longer applies.
func (r *imageResolver) clearRejection(ctx context.Context, scaleSet string, row db.ScaleSet) error {
	if row.RejectedDigest == "{}" || row.RejectedDigest == "" {
		return nil
	}
	return r.store.Tx(ctx, func(q *db.Queries) error {
		return q.SetScaleSetRejectedDigest(ctx, db.SetScaleSetRejectedDigestParams{RejectedDigest: "{}", Name: scaleSet})
	})
}

// reject records a digest that failed the image check. Its event is
// recorded once per digest: the reason can vary between fetches, and the
// stored one is kept current.
func (r *imageResolver) reject(ctx context.Context, scaleSet string, row db.ScaleSet, digest, reason string) error {
	var prev rejection
	_ = json.Unmarshal([]byte(row.RejectedDigest), &prev)
	if prev.Digest == digest && prev.Reason == reason {
		return nil
	}
	now := r.now()
	raw, _ := json.Marshal(rejection{Digest: digest, Reason: reason, At: now.UnixMilli()})
	newDigest := prev.Digest != digest
	if newDigest {
		r.logger.Warn("an image failed the image check and isn't rolled out", "scaleSet", scaleSet, "digest", digest, "reason", reason)
	}
	return r.store.Tx(ctx, func(q *db.Queries) error {
		if err := q.SetScaleSetRejectedDigest(ctx, db.SetScaleSetRejectedDigestParams{RejectedDigest: string(raw), Name: scaleSet}); err != nil {
			return err
		}
		if !newDigest {
			return nil
		}
		return recordEvent(ctx, q, now, event{severity: "warning", kind: "image-rejected", object: "scaleset/" + scaleSet, reason: digest, message: reason})
	})
}

// run resolves every scale set's image now and then every hour, and
// whenever a reload asks.
func (r *imageResolver) run(ctx context.Context, scaleSets func() []ScaleSetConfig, again <-chan struct{}) {
	every := r.every
	if every <= 0 {
		every = resolveEvery
	}
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		for _, cfg := range scaleSets() {
			if err := r.resolve(ctx, cfg); err != nil && ctx.Err() == nil {
				r.logger.Error("failed to resolve a scale set's image", "scaleSet", cfg.Name, "error", err)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-again:
		}
	}
}
