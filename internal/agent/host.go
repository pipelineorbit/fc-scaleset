package agent

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	goruntime "runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/pipelineorbit/fc-scaleset/internal/agentapi"
	"github.com/pipelineorbit/fc-scaleset/internal/network"
)

// ImageUser prepares root file systems, so e2fsprogs never parses an
// image's file system as root. host/install.sh creates it.
const ImageUser = "fcs-image"

// hostInterval is how often the host loop runs.
const hostInterval = 30 * time.Second

// hostView is the agent's HostView: what the host loop measures, and the
// images the images loop has ready.
type hostView struct {
	cfg *Config

	mu          sync.Mutex
	checks      []agentapi.Check
	host        agentapi.Host
	alloc       Resources
	images      map[imageKey]*imageState
	firecracker FirecrackerBins
	// firecrackerErr is why the pinned release couldn't be installed.
	firecrackerErr string
	cpu            cpuSample
}

type imageKey struct {
	digest  string
	diskGiB int
}

type imageState struct {
	status agentapi.ImageStatus
	// kernel and rootfs, once it's ready: the prepared root file system at
	// this disk size.
	kernel, rootfs string
	// failures in a row, and when to try again after the last.
	failures int
	retryAt  time.Time
	// draining: no longer listed, so no new runner may take it, though the
	// runners that already have it still boot from it.
	draining bool
}

func newHostView(cfg *Config) *hostView {
	return &hostView{cfg: cfg, images: map[imageKey]*imageState{}}
}

func (h *hostView) NotReady() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.checks == nil {
		return "its checks haven't run yet"
	}
	for _, c := range h.checks {
		if !c.OK {
			return c.Name + ": " + c.Message
		}
	}
	if h.firecrackerErr != "" {
		return "firecracker: " + h.firecrackerErr
	}
	if h.firecracker.Version == "" {
		return "Firecracker isn't installed yet"
	}
	return ""
}

func (h *hostView) Allocatable() Resources {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.alloc
}

func (h *hostView) ImageReady(reference string, diskGiB int) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.images[imageKey{digestOf(reference), diskGiB}]
	return s != nil && s.status.State == agentapi.ImageReady && !s.draining
}

// prepared is the kernel and root file system for an image at a disk size,
// if they're ready.
func (h *hostView) prepared(reference string, diskGiB int) (kernel, rootfs string, ok bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.images[imageKey{digestOf(reference), diskGiB}]
	if s == nil || s.status.State != agentapi.ImageReady {
		return "", "", false
	}
	return s.kernel, s.rootfs, true
}

func (h *hostView) firecrackerBins() FirecrackerBins {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.firecracker
}

func (h *hostView) Host() agentapi.Host {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := h.host
	out.Checks = slices.Clone(h.checks)
	// Firecracker is a check too, so a report says why the server isn't
	// ready when the pinned release can't be installed.
	fc := agentapi.Check{Name: "firecracker", OK: h.firecracker.Version != "" && h.firecrackerErr == ""}
	switch {
	case h.firecrackerErr != "":
		fc.Message = h.firecrackerErr
	case !fc.OK:
		fc.Message = "not installed yet"
	default:
		fc.Message = h.firecracker.Version
	}
	out.Checks = append(out.Checks, fc)
	out.Allocatable = agentapi.Allocatable{
		VCPUs: h.alloc.VCPUs, MemoryMiB: h.alloc.MemoryMiB, DiskGiB: h.alloc.DiskGiB,
		MicroVMs: h.alloc.MicroVMs, ParallelLaunches: h.cfg.MaxParallelLaunches,
	}
	out.Firecracker = agentapi.FirecrackerStatus{Version: h.firecracker.Version}
	return out
}

func (h *hostView) Images() []agentapi.ImageStatus {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]agentapi.ImageStatus, 0, len(h.images))
	for _, s := range h.images {
		out = append(out, s.status)
	}
	slices.SortFunc(out, func(a, b agentapi.ImageStatus) int {
		return strings.Compare(fmt.Sprint(a.Digest, a.DiskGiB), fmt.Sprint(b.Digest, b.DiskGiB))
	})
	return out
}

// digestOf is the digest in a reference such as repo@sha256:..., or the
// reference itself.
func digestOf(reference string) string {
	if _, digest, ok := strings.Cut(reference, "@"); ok {
		return digest
	}
	return reference
}

// measure runs the host's checks and takes its facts and usage. imagesGiB
// is the disk the images take, which runners can't have.
func (h *hostView) measure(networkErr error, imagesGiB, runnersGiB int) {
	var checks []agentapi.Check
	check := func(name string, err error) {
		c := agentapi.Check{Name: name, OK: err == nil}
		if err != nil {
			c.Message = err.Error()
		}
		checks = append(checks, c)
	}
	check("root", func() error {
		if os.Geteuid() != 0 {
			return fmt.Errorf("the agent runs as UID %d, not root", os.Geteuid())
		}
		return nil
	}())
	check("x86_64", func() error {
		if goruntime.GOARCH != "amd64" {
			return fmt.Errorf("the agent is built for %s", goruntime.GOARCH)
		}
		return nil
	}())
	check("kvm", func() error {
		f, err := os.OpenFile("/dev/kvm", os.O_RDWR, 0)
		if err != nil {
			return fmt.Errorf("can't open /dev/kvm: %w", err)
		}
		return f.Close()
	}())
	check("cgroup2", func() error {
		if _, err := os.Stat("/sys/fs/cgroup/cgroup.controllers"); err != nil {
			return fmt.Errorf("cgroup v2 isn't mounted at /sys/fs/cgroup")
		}
		return nil
	}())
	check("tools", func() error {
		var missing []string
		for _, tool := range []string{"ip", "nft", "cp", "truncate", "e2fsck", "resize2fs"} {
			if _, err := exec.LookPath(tool); err != nil {
				missing = append(missing, tool)
			}
		}
		if len(missing) > 0 {
			return fmt.Errorf("missing %s", strings.Join(missing, ", "))
		}
		return nil
	}())
	check("image-user", func() error {
		_, err := imageUser()
		return err
	}())
	subnet, _ := h.cfg.Subnet()
	slots := network.Capacity(subnet)
	check("jail-uids", jailUIDsFree(h.cfg.JailUIDBase, slots, "/etc/passwd", "/etc/group"))
	check("network", networkErr)

	host := agentapi.Host{CPUs: goruntime.NumCPU(), OS: osName(), Kernel: readTrimmed("/proc/sys/kernel/osrelease")}
	host.Network = agentapi.HostNetwork{DNS: h.cfg.Network.DNS, Allow: h.cfg.Network.Allow}
	mem := meminfo("/proc/meminfo")
	host.MemoryMiB = int(mem["MemTotal"] >> 20)
	host.Usage.MemoryUsedMiB = int((mem["MemTotal"] - mem["MemAvailable"]) >> 20)
	host.Usage.Load1 = load1()
	totalGiB, freeGiB, err := diskGiB(h.cfg.StateDir)
	check("disk", err)
	host.Usage.DiskFreeGiB = freeGiB
	if err == nil {
		checks[len(checks)-1].Message = fmt.Sprintf("%d GiB free", freeGiB)
	}

	// What else on the file system takes: the host's own files, Docker's.
	// Runners' copies aren't in it, since admission counts their disk sizes.
	otherGiB := max(totalGiB-freeGiB-imagesGiB-runnersGiB, 0)
	alloc := allocatable(h.cfg, host.CPUs, host.MemoryMiB, totalGiB, imagesGiB+otherGiB, slots)

	h.mu.Lock()
	defer h.mu.Unlock()
	host.Usage.CPUPercent = h.cpu.percent()
	h.checks, h.host, h.alloc = checks, host, alloc
}

// allocatable is what runners may have of a server, after what's reserved
// for the host and what else takes disk (images, the host's own files),
// with the configured overcommit.
func allocatable(cfg *Config, cpus, memoryMiB, totalGiB, takenGiB, slots int) Resources {
	headroom := headroomGiB(totalGiB)
	alloc := Resources{
		VCPUs:     int(float64(cpus)*cfg.CPUOvercommit) - cfg.Reserved.VCPUs,
		MemoryMiB: memoryMiB - cfg.Reserved.MemoryMiB,
		DiskGiB:   int(float64(totalGiB-headroom-takenGiB) * cfg.DiskOvercommit),
		MicroVMs:  slots,
	}
	if cfg.MaxMicroVMs > 0 {
		alloc.MicroVMs = min(alloc.MicroVMs, cfg.MaxMicroVMs)
	}
	alloc.VCPUs, alloc.MemoryMiB, alloc.DiskGiB = max(alloc.VCPUs, 0), max(alloc.MemoryMiB, 0), max(alloc.DiskGiB, 0)
	return alloc
}

// headroomGiB is what the host keeps of a file system for itself: logs,
// packages, the agent. 10 GiB or 5%, whichever is more.
func headroomGiB(totalGiB int) int {
	return max(10, totalGiB/20)
}

// imageUser is the user that prepares root file systems.
func imageUser() (*syscall.Credential, error) {
	u, err := user.Lookup(ImageUser)
	if err != nil {
		return nil, fmt.Errorf("the %s user is missing (host/install.sh creates it)", ImageUser)
	}
	uid, err1 := strconv.ParseUint(u.Uid, 10, 32)
	gid, err2 := strconv.ParseUint(u.Gid, 10, 32)
	if err1 != nil || err2 != nil || uid == 0 {
		return nil, fmt.Errorf("the %s user must be an unprivileged user", ImageUser)
	}
	return &syscall.Credential{Uid: uint32(uid), Gid: uint32(gid)}, nil
}

// jailUIDsFree checks that no user or group has an ID the jails use.
func jailUIDsFree(base, n int, files ...string) error {
	for _, file := range files {
		f, err := os.Open(file)
		if err != nil {
			return err
		}
		s := bufio.NewScanner(f)
		for s.Scan() {
			fields := strings.Split(s.Text(), ":")
			if len(fields) < 3 {
				continue
			}
			if id, err := strconv.Atoi(fields[2]); err == nil && id >= base && id < base+n {
				f.Close()
				return fmt.Errorf("%s has %s with ID %d, in the jails' range %d to %d: set jailUIDBase", file, fields[0], id, base, base+n-1)
			}
		}
		f.Close()
	}
	return nil
}

func readTrimmed(path string) string {
	b, _ := os.ReadFile(path)
	return strings.TrimSpace(string(b))
}

func osName() string {
	f, err := os.Open("/etc/os-release")
	if err != nil {
		return goruntime.GOOS
	}
	defer f.Close()
	s := bufio.NewScanner(f)
	for s.Scan() {
		if v, ok := strings.CutPrefix(s.Text(), "PRETTY_NAME="); ok {
			return strings.Trim(v, `"`)
		}
	}
	return goruntime.GOOS
}

// meminfo reads /proc/meminfo, in bytes.
func meminfo(path string) map[string]int64 {
	out := map[string]int64{}
	f, err := os.Open(path)
	if err != nil {
		return out
	}
	defer f.Close()
	s := bufio.NewScanner(f)
	for s.Scan() {
		fields := strings.Fields(s.Text())
		if len(fields) >= 2 {
			if kib, err := strconv.ParseInt(fields[1], 10, 64); err == nil {
				out[strings.TrimSuffix(fields[0], ":")] = kib << 10
			}
		}
	}
	return out
}

func load1() float64 {
	fields := strings.Fields(readTrimmed("/proc/loadavg"))
	if len(fields) == 0 {
		return 0
	}
	v, _ := strconv.ParseFloat(fields[0], 64)
	return v
}

func diskGiB(path string) (total, free int, err error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, 0, fmt.Errorf("can't measure the disk of %s: %w", path, err)
	}
	bsize := uint64(st.Bsize)
	return int(st.Blocks * bsize >> 30), int(st.Bavail * bsize >> 30), nil
}

// cpuSample turns /proc/stat's counters into a percentage since the last
// sample.
type cpuSample struct {
	busy, total uint64
}

func (c *cpuSample) percent() float64 {
	fields := strings.Fields(strings.SplitN(readTrimmed("/proc/stat"), "\n", 2)[0])
	if len(fields) < 5 || fields[0] != "cpu" {
		return 0
	}
	var busy, total uint64
	// user nice system idle iowait irq softirq steal: guest and guest_nice
	// after them are already counted in user and nice.
	for i, f := range fields[1:min(len(fields), 9)] {
		v, _ := strconv.ParseUint(f, 10, 64)
		total += v
		// idle and iowait
		if i != 3 && i != 4 {
			busy += v
		}
	}
	defer func() { c.busy, c.total = busy, total }()
	if c.total == 0 || total <= c.total {
		return 0
	}
	return float64(busy-c.busy) / float64(total-c.total) * 100
}

// hostLoop measures the host and puts the network rules back every
// hostInterval, until ctx ends.
func (a *Agent) hostLoop(ctx context.Context, h *hostView, applyRules func(context.Context) error, imagesGiB, runnersGiB func() int) {
	t := time.NewTicker(hostInterval)
	defer t.Stop()
	for {
		h.measure(applyRules(ctx), imagesGiB(), runnersGiB())
		if reason := h.NotReady(); reason != "" {
			a.logger.Warn("the server isn't ready", "reason", reason)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
