package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"sync"
	"time"

	"github.com/pipelineorbit/fc-scaleset/internal/agentapi"
	"github.com/pipelineorbit/fc-scaleset/internal/firecracker"
	"github.com/pipelineorbit/fc-scaleset/internal/network"
)

// ListeningLine is what a guest's fc-runner prints on the console once its
// runner is listening for jobs (docs/design/09-runner-images.md).
const ListeningLine = "fc-runner: listening"

// stopGrace is how long a guest has to shut down after Ctrl+Alt+Del.
const stopGrace = 10 * time.Second

// fcLauncher boots runners in Firecracker microVMs, each in a network slot
// of its own.
type fcLauncher struct {
	fc     *firecracker.Launcher
	slots  *network.Allocator
	host   *hostView
	logger *slog.Logger
	// ensureRules puts the network rules back if they're gone, before every
	// boot.
	ensureRules func(context.Context) error

	mu sync.Mutex
	// digests counts the microVMs using each image.
	digests map[string]int
}

func (l *fcLauncher) Launch(ctx context.Context, spec VMSpec) (VM, error) {
	kernel, rootfs, ok := l.host.prepared(spec.Image, spec.DiskGiB)
	if !ok {
		return nil, fmt.Errorf("image %s isn't ready at %d GiB", spec.Image, spec.DiskGiB)
	}
	bins := l.host.firecrackerBins()
	if bins.Jailer == "" {
		return nil, errors.New("Firecracker isn't installed")
	}
	if err := l.ensureRules(ctx); err != nil {
		return nil, fmt.Errorf("the network rules aren't in place: %w", err)
	}
	slot, err := l.slots.Acquire()
	if err != nil {
		return nil, err
	}
	digest := digestOf(spec.Image)
	l.mu.Lock()
	l.digests[digest]++
	l.mu.Unlock()
	release := func() {
		l.slots.Release(slot)
		l.mu.Lock()
		if l.digests[digest]--; l.digests[digest] <= 0 {
			delete(l.digests, digest)
		}
		l.mu.Unlock()
	}

	runner := map[string]string{"jitconfig": spec.JITConfig}
	if spec.CACerts != "" {
		runner["caCerts"] = spec.CACerts
	}
	scanner := &lineScanner{line: []byte(ListeningLine), found: make(chan struct{})}
	m, err := l.fc.Start(ctx, firecracker.Spec{
		ID:             spec.Name,
		Kernel:         kernel,
		Rootfs:         rootfs,
		Slot:           slot,
		Metadata:       map[string]any{"runner": runner},
		Console:        scanner,
		VCPUs:          spec.VCPUs,
		MemoryMiB:      spec.MemoryMiB,
		ExtraBootArgs:  spec.BootArgs,
		FirecrackerBin: bins.Firecracker,
		JailerBin:      bins.Jailer,
	})
	if err != nil {
		release()
		return nil, err
	}
	v := &fcVM{m: m, listening: scanner.found, done: make(chan struct{})}
	go func() {
		<-m.Done()
		release()
		close(v.done)
	}()
	return v, nil
}

// inUse is the digests of the images running microVMs use.
func (l *fcLauncher) inUse() map[string]bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make(map[string]bool, len(l.digests))
	for d := range l.digests {
		out[d] = true
	}
	return out
}

// fcVM is a runner's microVM.
type fcVM struct {
	m         *firecracker.Machine
	listening chan struct{}
	done      chan struct{}

	mu      sync.Mutex
	stopped bool
}

func (v *fcVM) Listening() <-chan struct{} { return v.listening }
func (v *fcVM) Done() <-chan struct{}      { return v.done }
func (v *fcVM) ConsoleTail() string        { return v.m.ConsoleTail() }

// ClearMetadata replaces the metadata with {}, as the runner contract says.
func (v *fcVM) ClearMetadata(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return v.m.SetMetadata(ctx, struct{}{})
}

func (v *fcVM) Stop(ctx context.Context) error {
	v.mu.Lock()
	v.stopped = true
	v.mu.Unlock()
	v.m.Stop(ctx, stopGrace)
	return nil
}

func (v *fcVM) Exit() string {
	v.mu.Lock()
	defer v.mu.Unlock()
	switch {
	case v.stopped:
		return agentapi.ExitStopped
	case v.m.ExitErr() == nil:
		// reboot=k: the guest rebooted, which is how a runner ends.
		return agentapi.ExitGuestReboot
	default:
		return agentapi.ExitCrashed
	}
}

// lineScanner closes found when a console line ends with line, as the smoke
// test's lines are read, so a prefix such as a timestamp is allowed. It keeps
// only the current line, cut at 4 KiB, and never blocks or fails, as the
// console's writers must not.
type lineScanner struct {
	line  []byte
	found chan struct{}
	buf   []byte
	seen  bool
}

func (s *lineScanner) Write(p []byte) (int, error) {
	if s.seen {
		return len(p), nil
	}
	for _, b := range p {
		if b == '\n' {
			if bytes.HasSuffix(bytes.TrimSpace(s.buf), s.line) {
				s.seen = true
				close(s.found)
				return len(p), nil
			}
			s.buf = s.buf[:0]
			continue
		}
		if len(s.buf) < 4<<10 {
			s.buf = append(s.buf, b)
		}
	}
	return len(p), nil
}

// dnsAddrs is network.dns, parsed.
func (c *Config) dnsAddrs() []netip.Addr {
	addrs, _ := c.DNS()
	return addrs
}
