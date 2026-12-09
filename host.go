package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/google/uuid"

	"github.com/pipelineorbit/fc-scaleset/internal/firecracker"
	"github.com/pipelineorbit/fc-scaleset/internal/image"
	"github.com/pipelineorbit/fc-scaleset/internal/network"
)

// consoleLogRetention is how long microVM console logs are kept.
const consoleLogRetention = 7 * 24 * time.Hour

// Guest result lines printed by fc-runner in the guest image; part of the
// boot contract in pipelineorbit/fc-runner-images.
const (
	smokePassLine = "fc-runner: smoke test PASS"
	smokeFailLine = "fc-runner: smoke test FAIL"
)

// hostEnv is a host ready to start microVMs.
type hostEnv struct {
	launcher *fcLauncher
	logDir   string
	locks    []*os.File
}

func (h *hostEnv) pruneLogs(logger *slog.Logger) {
	if err := firecracker.PruneLogs(h.logDir, consoleLogRetention); err != nil {
		logger.Warn("Failed to remove old console logs", slog.String("error", err.Error()))
	}
}

func (h *hostEnv) close() {
	for _, f := range h.locks {
		f.Close()
	}
}

// prepareHost checks the host, takes this instance's locks, sets up slots for
// maxVMs microVMs and, when boot is set, removes what an earlier run left
// behind. Then it fetches and prepares the image.
func prepareHost(ctx context.Context, logger *slog.Logger, c VMConfig, maxVMs int, boot bool) (*hostEnv, error) {
	if err := checkHost(c, boot); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(c.StateDir, 0o755); err != nil {
		return nil, err
	}
	host := &hostEnv{}
	ok := false
	defer func() {
		if !ok {
			host.close()
		}
	}()

	lock, err := lockFile(filepath.Join(c.StateDir, "lock"))
	if err != nil {
		return nil, fmt.Errorf("another %s is using %s: %w", applicationName, c.StateDir, err)
	}
	host.locks = append(host.locks, lock)
	if boot {
		// Tap devices are global, so instances must not share a prefix either.
		if err := os.MkdirAll("/run/"+applicationName, 0o755); err != nil {
			return nil, err
		}
		lock, err := lockFile(filepath.Join("/run", applicationName, "tap-"+c.TapPrefix+".lock"))
		if err != nil {
			return nil, fmt.Errorf("another %s uses tap prefix %q: %w", applicationName, c.TapPrefix, err)
		}
		host.locks = append(host.locks, lock)
	}

	prefix, err := c.SubnetPrefix()
	if err != nil {
		return nil, err
	}
	dns, err := c.DNSAddrs()
	if err != nil {
		return nil, err
	}
	host.logDir = filepath.Join(c.StateDir, "logs")
	launcher := firecracker.NewLauncher(firecracker.Config{
		FirecrackerBin: c.FirecrackerBin,
		JailerBin:      c.JailerBin,
		ChrootBase:     filepath.Join(c.StateDir, "jail"),
		LogDir:         host.logDir,
		UIDBase:        c.UIDBase,
		VCPUs:          c.VCPUs,
		MemoryMiB:      c.MemoryMiB,
		DNS:            dns,
		ExtraBootArgs:  c.BootArgs,
		Logger:         logger.WithGroup("firecracker"),
	})
	slots, err := network.NewAllocator(prefix, c.TapPrefix, maxVMs)
	if err != nil {
		return nil, err
	}
	if boot {
		// Before fetching the image, so microVMs left by a crash are stopped
		// even when the registry is down or the disk is full.
		if err := launcher.CleanupStale(ctx, c.TapPrefix); err != nil {
			return nil, fmt.Errorf("failed to clean up after an earlier run: %w", err)
		}
		host.pruneLogs(logger)
	}

	store := &image.Store{Dir: filepath.Join(c.StateDir, "images"), Run: network.ExecRunner, Logger: logger.WithGroup("image")}
	img, err := store.Get(ctx, c.Image)
	if err != nil {
		return nil, fmt.Errorf("failed to get image: %w", err)
	}
	logger.Info("Using image",
		slog.String("image", img.Source),
		slog.String("version", img.Info.Version),
		slog.String("ubuntu", img.Info.UbuntuVersion),
		slog.String("kernel", img.Info.KernelVersion),
		slog.String("runner", img.Info.Tools["actions-runner"]),
	)
	rootfs, err := store.Prepare(ctx, img, c.DiskBytes())
	if err != nil {
		return nil, fmt.Errorf("failed to prepare the root file system: %w", err)
	}
	if err := store.Prune(img); err != nil {
		logger.Warn("Failed to remove unused images", slog.String("error", err.Error()))
	}
	host.launcher = &fcLauncher{launcher: launcher, slots: slots, kernel: img.Kernel, rootfs: rootfs}
	ok = true
	return host, nil
}

// checkHost fails early, with a clear message, on hosts that can't run
// microVMs. Without boot, only what preparing an image needs is checked.
func checkHost(c VMConfig, boot bool) error {
	var problems []string
	if os.Geteuid() != 0 {
		problems = append(problems, "run as root: jailer, tap devices and image preparation need it")
	}
	tools := []string{"cp", "truncate", "e2fsck", "resize2fs"}
	if boot {
		tools = append(tools, "ip")
		if _, err := os.Stat("/dev/kvm"); err != nil {
			problems = append(problems, "/dev/kvm is missing: enable virtualization (VT-x or AMD-V) or use a server with KVM")
		}
		for _, bin := range []string{c.FirecrackerBin, c.JailerBin} {
			if info, err := os.Stat(bin); err != nil || info.Mode()&0o111 == 0 {
				problems = append(problems, bin+" is missing or not executable: pass --firecracker and --jailer with the agent-installed binary paths")
			}
		}
	}
	for _, tool := range tools {
		if _, err := exec.LookPath(tool); err != nil {
			problems = append(problems, tool+" is not installed")
		}
	}
	if len(problems) > 0 {
		return errors.New("host check failed:\n  " + strings.Join(problems, "\n  "))
	}
	return nil
}

// lockFile takes an exclusive lock on path, held until the file is closed.
func lockFile(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// fcLauncher starts runner microVMs, each in its own network slot.
type fcLauncher struct {
	launcher *firecracker.Launcher
	slots    *network.Allocator
	kernel   string
	rootfs   string
}

func (l *fcLauncher) start(ctx context.Context, name string, metadata any, console io.Writer) (*slotVM, error) {
	slot, err := l.slots.Acquire()
	if err != nil {
		return nil, err
	}
	m, err := l.launcher.Start(ctx, firecracker.Spec{
		ID:       name,
		Kernel:   l.kernel,
		Rootfs:   l.rootfs,
		Slot:     slot,
		Metadata: metadata,
		Console:  console,
	})
	if err != nil {
		l.slots.Release(slot)
		return nil, err
	}
	vm := &slotVM{Machine: m, done: make(chan struct{})}
	go func() {
		<-m.Done()
		// Released before Done closes, so whoever waits on Done can reuse it.
		l.slots.Release(slot)
		close(vm.done)
	}()
	return vm, nil
}

// slotVM is a Machine whose Done also means its slot is free again.
type slotVM struct {
	*firecracker.Machine
	done chan struct{}
}

func (v *slotVM) Done() <-chan struct{} { return v.done }

// smoke boots one microVM that runs the image's smoke test instead of a
// runner, and reports the result the guest prints on its console.
func smoke(ctx context.Context, c SmokeConfig) error {
	logger := c.Logger()
	host, err := prepareHost(ctx, logger, c.VMConfig, 1, true)
	if err != nil {
		return err
	}
	defer host.close()

	result := &resultScanner{w: os.Stdout}
	name := "fc-smoke-" + uuid.NewString()[:8]
	vm, err := host.launcher.start(ctx, name, map[string]any{"smoke": true}, result)
	if err != nil {
		return fmt.Errorf("failed to boot the smoke test microVM: %w", err)
	}
	logger.Info("Booted the smoke test microVM", slog.String("name", name), slog.String("consoleLog", vm.LogPath()))

	timer := time.NewTimer(c.Timeout)
	defer timer.Stop()
	select {
	case <-vm.Done():
	case <-timer.C:
		vm.Kill()
		<-vm.Done()
		return fmt.Errorf("the smoke test didn't finish within %s", c.Timeout)
	case <-ctx.Done():
		vm.Kill()
		<-vm.Done()
		return ctx.Err()
	}

	switch result.get() {
	case smokePassLine:
		logger.Info("Smoke test passed")
		return nil
	case smokeFailLine:
		return errors.New("the smoke test failed; see the output above")
	default:
		return fmt.Errorf("the microVM exited without a smoke test result (%v); see the output above", vm.ExitErr())
	}
}

// resultScanner copies console output to w and remembers the smoke test
// result line.
type resultScanner struct {
	w      io.Writer
	mu     sync.Mutex
	line   []byte
	result string
}

func (r *resultScanner) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, b := range p {
		if b != '\n' {
			r.line = append(r.line, b)
			continue
		}
		r.check()
		r.line = r.line[:0]
	}
	if len(r.line) > 4096 {
		r.check()
		r.line = r.line[:0]
	}
	if _, err := r.w.Write(p); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (r *resultScanner) check() {
	// The serial console ends lines with \r\n.
	line := strings.TrimSpace(string(r.line))
	for _, want := range []string{smokePassLine, smokeFailLine} {
		if strings.HasSuffix(line, want) {
			r.result = want
		}
	}
}

func (r *resultScanner) get() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.result
}
