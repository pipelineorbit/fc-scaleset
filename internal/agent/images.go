package agent

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/pipelineorbit/fc-scaleset/internal/agentapi"
	"github.com/pipelineorbit/fc-scaleset/internal/image"
)

// imagesInterval is how often the images loop runs without being woken.
const imagesInterval = 5 * time.Minute

// imageSync installs Firecracker and keeps the images the assignments list
// ready, at each disk size they list.
type imageSync struct {
	agent *Agent
	host  *hostView
	store *image.Store
	// inUse is the digests of the images every runner the agent holds
	// uses, queued or running: they're kept.
	inUse func() map[string]bool
	// freeGiB is the disk a pull or preparation may use: what's free, less
	// the host's headroom and what taken runners will copy.
	freeGiB func() int
	// lookupUser finds the user that prepares images; tests replace it.
	lookupUser func() (*syscall.Credential, error)

	// now is the clock; tests replace it.
	now func() time.Time

	mu          sync.Mutex
	firecracker string
	images      []agentapi.ImageSpec
	wake        chan struct{}
}

func newImageSync(a *Agent, host *hostView, store *image.Store, inUse func() map[string]bool) *imageSync {
	return &imageSync{
		agent: a, host: host, store: store, inUse: inUse, now: time.Now, wake: make(chan struct{}, 1),
		freeGiB: func() int { return 1 << 30 }, lookupUser: imageUser,
	}
}

// want sets what the server should have, from an assignments answer.
func (s *imageSync) want(fc agentapi.FirecrackerSpec, images []agentapi.ImageSpec) {
	s.mu.Lock()
	s.firecracker, s.images = fc.Version, images
	s.mu.Unlock()
	wake(s.wake)
}

func (s *imageSync) loop(ctx context.Context) {
	t := time.NewTicker(imagesInterval)
	defer t.Stop()
	for {
		s.sync(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-s.wake:
		}
	}
}

func (s *imageSync) sync(ctx context.Context) {
	s.mu.Lock()
	version, specs := s.firecracker, s.images
	s.mu.Unlock()
	s.syncFirecracker(ctx, version)

	listed := map[imageKey]bool{}
	keep := map[string]bool{}
	for _, spec := range specs {
		digest := digestOf(spec.Reference)
		keep[digest] = true
		for _, disk := range spec.DiskGiB {
			key := imageKey{digest, disk}
			listed[key] = true
			if ctx.Err() != nil {
				return
			}
			s.prepare(ctx, spec.Reference, key)
		}
	}
	// First, no new runner may take what's no longer listed: then the
	// images of the runners already taken are known, and kept.
	s.host.mu.Lock()
	for key, st := range s.host.images {
		st.draining = !listed[key]
	}
	s.host.mu.Unlock()
	for digest := range s.inUse() {
		keep[digest] = true
	}
	s.host.mu.Lock()
	for key := range s.host.images {
		if !listed[key] && !keep[key.digest] {
			delete(s.host.images, key)
		}
	}
	s.host.mu.Unlock()
	var kept []*image.Image
	for digest := range keep {
		kept = append(kept, &image.Image{Key: strings.ReplaceAll(digest, ":", "-")})
	}
	// Only once the assignments have said what to keep.
	if specs != nil {
		if err := s.store.Prune(kept...); err != nil {
			s.agent.logger.Warn("failed to delete unused images", "error", err)
		}
	}
}

func (s *imageSync) setImage(key imageKey, st *imageState) {
	s.host.mu.Lock()
	s.host.images[key] = st
	s.host.mu.Unlock()
}

func (s *imageSync) prepare(ctx context.Context, reference string, key imageKey) {
	s.host.mu.Lock()
	current := s.host.images[key]
	s.host.mu.Unlock()
	if current != nil && current.status.State == agentapi.ImageReady {
		return
	}
	// A failed image is retried with backoff, not at every answer.
	failures := 0
	if current != nil && current.status.State == agentapi.ImageFailed {
		if s.now().Before(current.retryAt) {
			return
		}
		failures = current.failures
	}
	status := agentapi.ImageStatus{Digest: key.digest, DiskGiB: key.diskGiB, State: agentapi.ImagePulling}
	s.setImage(key, &imageState{status: status, failures: failures})
	fail := func(err error) {
		failures++
		wait := min(time.Minute<<min(failures-1, 5), 30*time.Minute)
		s.agent.logger.Warn("failed to prepare an image", "image", reference, "diskGiB", key.diskGiB, "error", err, "retryIn", wait)
		status.State, status.Error = agentapi.ImageFailed, agentapi.Sanitize(err.Error(), agentapi.MaxErrorBytes)
		s.setImage(key, &imageState{status: status, failures: failures, retryAt: s.now().Add(wait)})
	}
	// Never as root: an image's file system comes from a registry. The
	// user may have been created since the agent started.
	if s.store.User == nil {
		user, err := s.lookupUser()
		if err != nil {
			fail(err)
			return
		}
		s.store.User = user
	}
	if need, err := s.spaceNeeded(ctx, reference); err != nil {
		fail(err)
		return
	} else if free := s.freeGiB(); need > free {
		fail(fmt.Errorf("no space: needs %d GiB, %d GiB free", need, max(free, 0)))
		return
	}
	img, err := s.store.Get(ctx, reference)
	if err != nil {
		fail(err)
		return
	}
	rootfs, err := s.store.Prepare(ctx, img, int64(key.diskGiB)<<30)
	if err != nil {
		fail(err)
		return
	}
	status.State = agentapi.ImageReady
	s.setImage(key, &imageState{status: status, kernel: img.Kernel, rootfs: rootfs})
	s.agent.logger.Info("image ready", "image", reference, "diskGiB", key.diskGiB)
}

var firecrackerVersionOutput = regexp.MustCompile(`Firecracker v([0-9]+\.[0-9]+\.[0-9]+)`)

// syncFirecracker installs the release the controller pins, or uses the
// binaries the configuration names.
func (s *imageSync) syncFirecracker(ctx context.Context, version string) {
	cfg := s.agent.cfg.Firecracker
	var bins FirecrackerBins
	var err error
	switch {
	case cfg.FirecrackerBin != "":
		bins = FirecrackerBins{Firecracker: cfg.FirecrackerBin, Jailer: cfg.JailerBin}
		out, cerr := exec.CommandContext(ctx, cfg.FirecrackerBin, "--version").Output()
		_, jerr := exec.CommandContext(ctx, cfg.JailerBin, "--version").Output()
		switch m := firecrackerVersionOutput.FindSubmatch(out); {
		case cerr != nil:
			err = fmt.Errorf("%s --version failed: %w", cfg.FirecrackerBin, cerr)
		case jerr != nil:
			err = fmt.Errorf("%s --version failed: %w", cfg.JailerBin, jerr)
		case m == nil:
			// It runs, but says its version in a way this agent doesn't know.
			bins.Version = "unknown"
		default:
			bins.Version = string(m[1])
		}
	case version == "":
		return
	default:
		bins, err = s.agent.installFirecracker(ctx, version)
	}
	s.host.mu.Lock()
	defer s.host.mu.Unlock()
	if err != nil {
		s.agent.logger.Warn("failed to install Firecracker", "error", err)
		s.host.firecrackerErr = err.Error()
		return
	}
	s.host.firecracker, s.host.firecrackerErr = bins, ""
}

// spaceNeeded is the disk, in GiB, that preparing reference at one more
// disk size takes: the pull, if the image isn't in the store yet, and a
// copy of its root file system, from the sizes it declares.
func (s *imageSync) spaceNeeded(ctx context.Context, reference string) (int, error) {
	dir := filepath.Join(s.store.Dir, strings.ReplaceAll(digestOf(reference), ":", "-"))
	if info, err := os.Stat(filepath.Join(dir, image.RootfsFile)); err == nil {
		return gibCeil(info.Size()), nil
	}
	src, ref, err := image.NewRemote(reference)
	if err != nil {
		return 0, err
	}
	_, m, err := image.FetchManifest(ctx, src, ref)
	if err != nil {
		return 0, err
	}
	return gibCeil(m.Kernel.Uncompressed + 2*m.Rootfs.Uncompressed), nil
}

func gibCeil(bytes int64) int {
	return int((bytes + 1<<30 - 1) >> 30)
}

// usedGiB is the disk the store's images take, counted in the blocks they
// use: prepared root file systems are sparse.
func usedGiB(dir string) int {
	var blocks int64
	_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if info, err := d.Info(); err == nil {
			if st, ok := info.Sys().(*syscall.Stat_t); ok {
				blocks += st.Blocks
			}
		}
		return nil
	})
	return int(blocks * 512 >> 30)
}
