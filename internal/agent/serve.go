package agent

import (
	"context"
	"fmt"
	"net"
	"path/filepath"
	"sync"
	"time"

	"github.com/pipelineorbit/fc-scaleset/internal/agentapi"
	"github.com/pipelineorbit/fc-scaleset/internal/firecracker"
	"github.com/pipelineorbit/fc-scaleset/internal/image"
	"github.com/pipelineorbit/fc-scaleset/internal/network"
)

// Exit statuses for errors that need a person rather than a restart. The
// systemd unit lists them in RestartPreventExitStatus.
const (
	ExitIdentityRevoked = 3
	ExitRunSuperseded   = 4
)

// ExitStatus is the process's exit status for the error Serve returned.
func ExitStatus(err error) int {
	switch {
	case err == nil:
		return 0
	case agentapi.HasCode(err, agentapi.CodeIdentityRevoked):
		return ExitIdentityRevoked
	case agentapi.HasCode(err, agentapi.CodeRunSuperseded):
		return ExitRunSuperseded
	default:
		return 1
	}
}

const (
	logRetention = 7 * 24 * time.Hour
	logInterval  = time.Hour
)

// Serve runs the agent until ctx ends or the controller says it must stop:
// it locks the state directory, cleans up after an earlier run, applies the
// network rules, joins if it hasn't, connects as a new run, and runs its
// loops. See docs/design/03-agent.md#starting-up.
func (a *Agent) Serve(ctx context.Context) error {
	lock, err := a.Lock()
	if err != nil {
		return err
	}
	defer lock.Close()

	cfg := a.cfg
	// Tap devices are global: the same lock as the single service's, so
	// neither cleans up the other's.
	hostLock, err := lockHost(cfg.Network.TapPrefix)
	if err != nil {
		return err
	}
	defer hostLock.Close()
	subnet, err := cfg.Subnet()
	if err != nil {
		return err
	}
	slotCount := network.Capacity(subnet)
	if cfg.MaxMicroVMs > 0 {
		slotCount = min(slotCount, cfg.MaxMicroVMs)
	}
	slots, err := network.NewAllocator(subnet, cfg.Network.TapPrefix, slotCount)
	if err != nil {
		return err
	}
	fc := firecracker.NewLauncher(firecracker.Config{
		ChrootBase: filepath.Join(cfg.StateDir, "jail"),
		LogDir:     filepath.Join(cfg.StateDir, "logs"),
		UIDBase:    cfg.JailUIDBase,
		DNS:        cfg.dnsAddrs(),
		Logger:     a.logger.With("component", "firecracker"),
	})

	// Leftover microVMs may still be running jobs: the run can't connect,
	// which tells the controller they're gone, until they are.
	for attempt := 0; ; attempt++ {
		err := fc.CleanupStale(ctx, cfg.Network.TapPrefix)
		if err == nil {
			break
		}
		a.logger.Error("failed to clean up after the last run; retrying", "error", err)
		if err := a.sleep(ctx, agentapi.Backoff(attempt, a.jitter())); err != nil {
			return err
		}
	}

	applyRules := func(ctx context.Context) error {
		// A single service started since would rewrite the table too.
		if err := otherTapUsers(cfg.Network.TapPrefix); err != nil {
			return err
		}
		rules, err := cfg.NetworkRules(ctx, net.DefaultResolver)
		if err != nil {
			return err
		}
		return ApplyNetworkRules(ctx, rules)
	}
	host := newHostView(cfg)
	store := &image.Store{Dir: filepath.Join(cfg.StateDir, "images"), Run: network.ExecRunner, Logger: a.logger.With("component", "images")}
	if user, err := imageUser(); err == nil {
		store.User = user
	}
	launcher := &fcLauncher{fc: fc, slots: slots, host: host, logger: a.logger, ensureRules: applyRules}
	imagesGiB := func() int { return usedGiB(store.Dir) }
	runnersGiB := func() int { return usedGiB(filepath.Join(cfg.StateDir, "jail")) }
	// The first measurement applies the rules, before anything that needs
	// the network.
	host.measure(applyRules(ctx), imagesGiB(), runnersGiB())

	id, err := a.Join(ctx)
	if err != nil {
		return err
	}
	session, err := a.Connect(ctx, id)
	if err != nil {
		return err
	}

	r := a.newRuntime(session, launcher, host)
	images := newImageSync(a, host, store, r.imagesInUse)
	images.freeGiB = func() int {
		total, free, err := diskGiB(cfg.StateDir)
		if err != nil {
			return 0
		}
		return free - headroomGiB(total) - r.pendingDiskGiB()
	}
	r.onSpecs = images.want

	// The loops end, and are waited for, before the lock is released, so
	// the next agent never shares the images or jails with them.
	loops, stop := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer wg.Wait()
	defer stop()
	wg.Go(func() { a.hostLoop(loops, host, applyRules, imagesGiB, runnersGiB) })
	wg.Go(func() { images.loop(loops) })
	wg.Go(func() {
		t := time.NewTicker(logInterval)
		defer t.Stop()
		for {
			if err := firecracker.PruneLogs(filepath.Join(cfg.StateDir, "logs"), logRetention); err != nil {
				a.logger.Warn("failed to delete old console logs", "error", err)
			}
			select {
			case <-loops.Done():
				return
			case <-t.C:
			}
		}
	})
	err = r.run(ctx)
	if err != nil {
		return fmt.Errorf("the agent stopped: %w", err)
	}
	return nil
}
