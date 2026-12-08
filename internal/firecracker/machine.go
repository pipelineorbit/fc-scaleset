package firecracker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/pipelineorbit/fc-scaleset/internal/network"
)

// File names inside each microVM's jail. Paths sent to the API are relative
// to the jail's root, because jailer chroots Firecracker there.
const (
	apiSocketName = "api.sock"
	kernelName    = "vmlinux"
	rootfsName    = "rootfs.ext4"
)

// BaseBootArgs are the kernel arguments every guest boots with. reboot=k makes
// a guest reboot end the microVM, which is how a finished runner stops it.
const BaseBootArgs = "console=ttyS0 reboot=k panic=1 pci=off"

// DefaultLogLimit caps each microVM's console log. A guest can write to its
// console as fast as it likes, so the host must not keep all of it.
const DefaultLogLimit = 32 << 20

var validID = regexp.MustCompile(`^[A-Za-z0-9-]{1,64}$`)

// ConsoleTailBytes is how much of each microVM's console is kept in memory,
// so its end is known even after the log file stopped at its limit.
const ConsoleTailBytes = 16 << 10

// Config holds the settings shared by every microVM a Launcher starts. A
// Spec can override the size, boot arguments and binaries.
type Config struct {
	FirecrackerBin string
	JailerBin      string
	// ChrootBase is jailer's --chroot-base-dir. Each microVM's jail is
	// <ChrootBase>/<firecracker binary name>/<id>/root.
	ChrootBase string
	// LogDir receives one console log per microVM, <id>.log.
	LogDir string
	// LogLimit caps each console log, in bytes; later output is dropped.
	// Zero means DefaultLogLimit.
	LogLimit int64
	// UIDBase plus the slot index is the user and group each Firecracker
	// process runs as, so microVMs don't share a UID.
	UIDBase   int
	VCPUs     int
	MemoryMiB int
	DNS       []netip.Addr
	// ExtraBootArgs are appended to the kernel command line.
	ExtraBootArgs string
	// SocketTimeout bounds the wait for Firecracker's API socket.
	SocketTimeout time.Duration
	Run           network.Runner
	Logger        *slog.Logger
}

// Spec describes one microVM.
type Spec struct {
	// ID names the jail and is the guest's hostname.
	ID string
	// Kernel and Rootfs are host paths. The kernel is linked into the jail and
	// the root file system is copied, so the original is never modified.
	Kernel string
	Rootfs string
	Slot   network.Slot
	// Metadata is the initial MMDS content, read by the guest at boot.
	Metadata any
	// Console, if set, also receives the serial console and Firecracker's
	// own output. It must not block: Firecracker waits while it writes. Its
	// errors are ignored, so it can't stop the console either.
	Console io.Writer
	// VCPUs, MemoryMiB, ExtraBootArgs, FirecrackerBin and JailerBin
	// override the Config's when set, so one launcher can boot several
	// sizes, and two Firecracker releases during an upgrade. Releases must
	// keep the binaries' names, which jails and cleanup go by.
	VCPUs          int
	MemoryMiB      int
	ExtraBootArgs  string
	FirecrackerBin string
	JailerBin      string
}

// withDefaults fills what spec leaves out from the Config.
func (l *Launcher) withDefaults(spec Spec) Spec {
	if spec.VCPUs == 0 {
		spec.VCPUs = l.cfg.VCPUs
	}
	if spec.MemoryMiB == 0 {
		spec.MemoryMiB = l.cfg.MemoryMiB
	}
	if spec.ExtraBootArgs == "" {
		spec.ExtraBootArgs = l.cfg.ExtraBootArgs
	}
	if spec.FirecrackerBin == "" {
		spec.FirecrackerBin = l.cfg.FirecrackerBin
	}
	if spec.JailerBin == "" {
		spec.JailerBin = l.cfg.JailerBin
	}
	return spec
}

// Launcher starts microVMs.
type Launcher struct {
	cfg  Config
	taps network.Taps
}

func NewLauncher(cfg Config) *Launcher {
	if cfg.Run == nil {
		cfg.Run = network.ExecRunner
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	if cfg.SocketTimeout == 0 {
		cfg.SocketTimeout = 10 * time.Second
	}
	if cfg.LogLimit == 0 {
		cfg.LogLimit = DefaultLogLimit
	}
	return &Launcher{cfg: cfg, taps: network.Taps{Run: cfg.Run}}
}

// execName is the Firecracker binary's name, which jailer names the jails'
// directory after and cleanup finds processes by: the Config's, or
// "firecracker" when only Specs name the binaries.
func (l *Launcher) execName() string {
	if l.cfg.FirecrackerBin == "" {
		return "firecracker"
	}
	return filepath.Base(l.cfg.FirecrackerBin)
}

// jailsDir is where jailer creates the jails: <ChrootBase>/<exec file name>.
func (l *Launcher) jailsDir() string {
	return filepath.Join(l.cfg.ChrootBase, l.execName())
}

// BootArgs returns the kernel command line for a microVM.
func (l *Launcher) BootArgs(spec Spec) string {
	spec = l.withDefaults(spec)
	args := BaseBootArgs + " " + spec.Slot.KernelIPArg(spec.ID, l.cfg.DNS)
	if extra := strings.TrimSpace(spec.ExtraBootArgs); extra != "" {
		args += " " + extra
	}
	return args
}

// Start prepares the jail, starts Firecracker through jailer and boots the
// guest. The returned Machine cleans up its jail and tap device when
// Firecracker exits, before Done is closed.
func (l *Launcher) Start(ctx context.Context, spec Spec) (*Machine, error) {
	if !validID.MatchString(spec.ID) {
		return nil, fmt.Errorf("invalid microVM ID %q", spec.ID)
	}
	spec = l.withDefaults(spec)
	if filepath.Base(spec.FirecrackerBin) != l.execName() {
		return nil, fmt.Errorf("firecracker binary %s must be named %s, which jails and cleanup go by", spec.FirecrackerBin, l.execName())
	}
	uid := l.cfg.UIDBase + spec.Slot.Index
	jailDir := filepath.Join(l.jailsDir(), spec.ID)
	root := filepath.Join(jailDir, "root")
	cleanup := func() {
		cctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := l.taps.Delete(cctx, spec.Slot.Tap); err != nil {
			l.cfg.Logger.Error("Failed to delete tap device", slog.String("tap", spec.Slot.Tap), slog.String("error", err.Error()))
		}
		if err := os.RemoveAll(jailDir); err != nil {
			l.cfg.Logger.Error("Failed to remove jail", slog.String("path", jailDir), slog.String("error", err.Error()))
		}
	}

	m, err := l.start(ctx, spec, uid, root, cleanup)
	if err != nil {
		if m == nil {
			cleanup()
		} else {
			// The process started: its wait goroutine cleans up once it's gone.
			m.Kill()
			<-m.Done()
			return nil, &StartError{Err: err, tail: m.ConsoleTail()}
		}
		return nil, err
	}
	return m, nil
}

func (l *Launcher) start(ctx context.Context, spec Spec, uid int, root string, cleanup func()) (*Machine, error) {
	if err := os.MkdirAll(root, 0o755); err != nil {
		return nil, err
	}
	if err := linkOrCopy(spec.Kernel, filepath.Join(root, kernelName)); err != nil {
		return nil, fmt.Errorf("failed to put the kernel in the jail: %w", err)
	}
	rootfs := filepath.Join(root, rootfsName)
	// Instant on file systems with reflinks (XFS, btrfs); otherwise a sparse copy.
	if _, err := l.cfg.Run(ctx, "cp", "--reflink=auto", "--sparse=always", spec.Rootfs, rootfs); err != nil {
		return nil, fmt.Errorf("failed to copy the root file system: %w", err)
	}
	if err := os.Chown(rootfs, uid, uid); err != nil {
		return nil, err
	}
	if err := os.Chmod(rootfs, 0o600); err != nil {
		return nil, err
	}
	if err := l.taps.Create(ctx, spec.Slot, uid, uid); err != nil {
		return nil, fmt.Errorf("failed to create tap device: %w", err)
	}

	if err := os.MkdirAll(l.cfg.LogDir, 0o750); err != nil {
		return nil, err
	}
	logPath := filepath.Join(l.cfg.LogDir, spec.ID+".log")
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o640)
	if err != nil {
		return nil, err
	}
	tail := &tailBuffer{max: ConsoleTailBytes}
	outputs := []io.Writer{&cappedWriter{w: logFile, remaining: l.cfg.LogLimit}, tail}
	if spec.Console != nil {
		outputs = append(outputs, ignoreErrors{spec.Console})
	}
	output := io.MultiWriter(outputs...)

	cmd := l.jailerCommand(spec, uid)
	cmd.Stdout = output
	cmd.Stderr = output
	// Its own process group, so Ctrl-C in a terminal reaches only this
	// service, which then stops the microVMs in order.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		logFile.Close()
		return nil, fmt.Errorf("failed to start jailer: %w", err)
	}

	m := &Machine{
		ID:        spec.ID,
		Slot:      spec.Slot,
		logPath:   logPath,
		tail:      tail,
		StartedAt: time.Now(),
		cmd:       cmd,
		client:    NewClient(filepath.Join(root, apiSocketName)),
		done:      make(chan struct{}),
	}
	go func() {
		m.exitErr = cmd.Wait()
		logFile.Close()
		cleanup()
		close(m.done)
	}()

	if err := waitForSocket(ctx, filepath.Join(root, apiSocketName), m.done, l.cfg.SocketTimeout); err != nil {
		return m, err
	}
	if err := l.configure(ctx, m.client, spec); err != nil {
		return m, err
	}
	return m, nil
}

// jailerCommand runs jailer for spec, which starts Firecracker in the jail
// as uid.
func (l *Launcher) jailerCommand(spec Spec, uid int) *exec.Cmd {
	spec = l.withDefaults(spec)
	return exec.Command(spec.JailerBin,
		"--id", spec.ID,
		"--exec-file", spec.FirecrackerBin,
		"--uid", strconv.Itoa(uid),
		"--gid", strconv.Itoa(uid),
		"--chroot-base-dir", l.cfg.ChrootBase,
		// No --cgroup settings: with version 2, jailer then leaves cgroups alone.
		"--cgroup-version", "2",
		"--",
		"--api-sock", "/"+apiSocketName,
	)
}

func (l *Launcher) configure(ctx context.Context, c *Client, spec Spec) error {
	spec = l.withDefaults(spec)
	metadata := spec.Metadata
	if metadata == nil {
		metadata = struct{}{}
	}
	steps := []func() error{
		func() error {
			return c.PutMachineConfig(ctx, MachineConfig{VCPUCount: spec.VCPUs, MemSizeMiB: spec.MemoryMiB})
		},
		func() error {
			return c.PutBootSource(ctx, BootSource{KernelImagePath: kernelName, BootArgs: l.BootArgs(spec)})
		},
		func() error {
			return c.PutDrive(ctx, Drive{DriveID: "rootfs", PathOnHost: rootfsName, IsRootDevice: true})
		},
		func() error {
			return c.PutNetworkInterface(ctx, NetworkInterface{IfaceID: "eth0", HostDevName: spec.Slot.Tap, GuestMAC: spec.Slot.GuestMAC})
		},
		func() error { return c.PutEntropy(ctx) },
		func() error {
			return c.PutMMDSConfig(ctx, MMDSConfig{Version: "V2", NetworkInterfaces: []string{"eth0"}})
		},
		func() error { return c.PutMMDS(ctx, metadata) },
		func() error { return c.InstanceStart(ctx) },
	}
	for _, step := range steps {
		if err := step(); err != nil {
			return err
		}
	}
	return nil
}

// cappedWriter writes up to remaining bytes to w and drops the rest. It never
// fails, so a full log can't block or kill Firecracker.
type cappedWriter struct {
	w         io.Writer
	remaining int64
	truncated bool
}

func (c *cappedWriter) Write(p []byte) (int, error) {
	if c.remaining > 0 {
		chunk := p[:min(int64(len(p)), c.remaining)]
		n, _ := c.w.Write(chunk)
		c.remaining -= int64(n)
		if n < len(chunk) {
			c.remaining = 0
		}
	}
	if c.remaining <= 0 && !c.truncated {
		c.truncated = true
		_, _ = io.WriteString(c.w, "\n[fc-scaleset: console log limit reached; further output dropped]\n")
	}
	return len(p), nil
}

func waitForSocket(ctx context.Context, path string, exited <-chan struct{}, timeout time.Duration) error {
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for {
		if _, err := os.Stat(path); err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-exited:
			return errors.New("firecracker exited before its API socket appeared; see the console log")
		case <-deadline.C:
			return fmt.Errorf("firecracker's API socket did not appear within %s", timeout)
		case <-tick.C:
		}
	}
}

func linkOrCopy(src, dst string) error {
	if err := os.Link(src, dst); err == nil {
		return nil
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// Machine is a running microVM.
type Machine struct {
	ID        string
	Slot      network.Slot
	StartedAt time.Time

	logPath string
	tail    *tailBuffer

	cmd     *exec.Cmd
	client  *Client
	done    chan struct{}
	exitErr error
}

// Done is closed once Firecracker has exited and the jail and tap device are
// gone.
func (m *Machine) Done() <-chan struct{} { return m.done }

// LogPath is the microVM's console log: the guest's serial console and
// Firecracker's own messages.
func (m *Machine) LogPath() string { return m.logPath }

// ConsoleTail is the last ConsoleTailBytes of the console and Firecracker's
// messages, whatever the log file kept.
func (m *Machine) ConsoleTail() string { return m.tail.String() }

// ExitErr is Firecracker's exit error. Only valid after Done is closed.
func (m *Machine) ExitErr() error { return m.exitErr }

// SetMetadata replaces the microVM's MMDS content.
func (m *Machine) SetMetadata(ctx context.Context, contents any) error {
	return m.client.PutMMDS(ctx, contents)
}

// Kill ends the microVM at once.
func (m *Machine) Kill() {
	select {
	case <-m.done:
	default:
		_ = m.cmd.Process.Kill()
	}
}

// Stop asks the guest to reboot, which ends the microVM, and kills it if it's
// still running after grace. It returns once the microVM is gone.
func (m *Machine) Stop(ctx context.Context, grace time.Duration) {
	select {
	case <-m.done:
		return
	default:
	}
	if grace > 0 {
		sctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		err := m.client.SendCtrlAltDel(sctx)
		cancel()
		if err == nil {
			timer := time.NewTimer(grace)
			defer timer.Stop()
			select {
			case <-m.done:
				return
			case <-timer.C:
			case <-ctx.Done():
			}
		}
	}
	m.Kill()
	<-m.done
}

// CleanupStale removes what an earlier run left behind: Firecracker
// processes in its jails, the jails, and tap devices named tapPrefix<n>.
// Call it before starting any microVM.
func (l *Launcher) CleanupStale(ctx context.Context, tapPrefix string) error {
	var errs []error
	entries, err := os.ReadDir(l.jailsDir())
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		errs = append(errs, err)
	}
	var killed []int
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		for _, pid := range findJailedProcesses("/proc", l.execName(), entry.Name()) {
			l.cfg.Logger.Info("Killing a leftover Firecracker process", slog.Int("pid", pid), slog.String("id", entry.Name()))
			if err := syscall.Kill(pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
				errs = append(errs, fmt.Errorf("failed to kill process %d: %w", pid, err))
			}
			killed = append(killed, pid)
		}
	}
	// A process stuck in the kernel can outlive SIGKILL, and may still be
	// running a job: its jail stays, and the caller tries again later.
	if alive := waitGone(ctx, "/proc", killed, 5*time.Second); len(alive) > 0 {
		return errors.Join(append(errs, fmt.Errorf("leftover Firecracker processes %v haven't exited yet", alive))...)
	}
	for _, entry := range entries {
		path := filepath.Join(l.jailsDir(), entry.Name())
		l.cfg.Logger.Info("Removing a leftover jail", slog.String("path", path))
		if err := os.RemoveAll(path); err != nil {
			errs = append(errs, err)
		}
	}
	taps, err := l.taps.List(ctx, tapPrefix)
	if err != nil {
		errs = append(errs, err)
	}
	for _, tap := range taps {
		l.cfg.Logger.Info("Removing a leftover tap device", slog.String("tap", tap))
		if err := l.taps.Delete(ctx, tap); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// waitGone waits up to timeout for the processes to be gone from procDir,
// and returns those that aren't.
func waitGone(ctx context.Context, procDir string, pids []int, timeout time.Duration) []int {
	deadline := time.Now().Add(timeout)
	for {
		var alive []int
		for _, pid := range pids {
			if _, err := os.Stat(filepath.Join(procDir, strconv.Itoa(pid))); err == nil {
				alive = append(alive, pid)
			}
		}
		if len(alive) == 0 || time.Now().After(deadline) || ctx.Err() != nil {
			return alive
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// findJailedProcesses returns the PIDs of processes that jailer started for
// the given ID. Jailer execs "/<exec name> --id <id> ...", and its chroot
// hides the real path, so the command line is what identifies them.
func findJailedProcesses(procDir, execName, id string) []int {
	entries, err := os.ReadDir(procDir)
	if err != nil {
		return nil
	}
	var pids []int
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		cmdline, err := os.ReadFile(filepath.Join(procDir, entry.Name(), "cmdline"))
		if err != nil {
			continue
		}
		args := strings.Split(strings.TrimRight(string(cmdline), "\x00"), "\x00")
		if len(args) < 2 || filepath.Base(args[0]) != execName {
			continue
		}
		for i, arg := range args[1:] {
			if arg == "--id="+id || (arg == "--id" && i+2 < len(args) && args[i+2] == id) {
				pids = append(pids, pid)
				break
			}
		}
	}
	return pids
}

// PruneLogs deletes console logs older than maxAge.
func PruneLogs(dir string, maxAge time.Duration) error {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	cutoff := time.Now().Add(-maxAge)
	var errs []error
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".log") {
			continue
		}
		info, err := entry.Info()
		if err != nil || !info.ModTime().Before(cutoff) {
			continue
		}
		if err := os.Remove(filepath.Join(dir, entry.Name())); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// StartError is a microVM that started but failed to boot. Its console tail
// says why, and isn't in the message, so it doesn't end up in logs by
// accident.
type StartError struct {
	Err  error
	tail string
}

func (e *StartError) Error() string { return e.Err.Error() }
func (e *StartError) Unwrap() error { return e.Err }

// ConsoleTail is the end of the console when the boot failed.
func (e *StartError) ConsoleTail() string { return e.tail }

// tailBuffer keeps the last max bytes written to it. It never fails.
type tailBuffer struct {
	mu  sync.Mutex
	buf []byte
	max int
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(p) >= t.max {
		t.buf = append(t.buf[:0], p[len(p)-t.max:]...)
		return len(p), nil
	}
	if over := len(t.buf) + len(p) - t.max; over > 0 {
		t.buf = append(t.buf[:0], t.buf[over:]...)
	}
	t.buf = append(t.buf, p...)
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.buf)
}

// ignoreErrors keeps a writer's errors from stopping the others in an
// io.MultiWriter, which would stall Firecracker's output.
type ignoreErrors struct{ w io.Writer }

func (i ignoreErrors) Write(p []byte) (int, error) {
	_, _ = i.w.Write(p)
	return len(p), nil
}
