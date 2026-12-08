package agent

import (
	"context"

	"github.com/pipelineorbit/fc-scaleset/internal/agentapi"
)

// VMSpec is what a microVM is booted from.
type VMSpec struct {
	Name      string
	Image     string
	VCPUs     int
	MemoryMiB int
	DiskGiB   int
	BootArgs  string
	// JITConfig and CACerts go in the guest's metadata. JITConfig is a
	// secret: the agent drops it once the microVM has it.
	JITConfig string
	CACerts   string
}

// Launcher boots microVMs. The agent's is Firecracker's; tests use a fake.
type Launcher interface {
	// Launch boots a microVM and returns once it's starting. It's called
	// once per runner and run, at most maxParallelLaunches at a time.
	Launch(ctx context.Context, spec VMSpec) (VM, error)
}

// VM is one booted microVM.
type VM interface {
	// Listening is closed when the guest prints "fc-runner: listening".
	Listening() <-chan struct{}
	// ClearMetadata removes the JIT config from the guest's metadata.
	ClearMetadata(ctx context.Context) error
	// Stop asks the guest to shut down, kills it after a grace period, and
	// returns once it's gone.
	Stop(ctx context.Context) error
	// Done is closed when the microVM has exited and been cleaned up.
	Done() <-chan struct{}
	// Exit says how it ended, once Done is closed: agentapi.ExitGuestReboot,
	// ExitStopped or ExitCrashed.
	Exit() string
	// ConsoleTail is the end of its console output.
	ConsoleTail() string
}

// Resources are what runners take from a server.
type Resources struct {
	VCPUs     int
	MemoryMiB int
	DiskGiB   int
	MicroVMs  int
}

// HostView is what the agent knows about its server: room for runners, the
// images it has ready, and the facts and checks it reports. The agent's is
// the host loop's and the images loop's; tests use a fake.
type HostView interface {
	// NotReady says why the server can't boot microVMs yet, or "" if it can.
	NotReady() string
	// Allocatable is what runners may take in all, before any are placed.
	Allocatable() Resources
	// ImageReady reports whether an image is ready at a disk size.
	ImageReady(reference string, diskGiB int) bool
	// Host is the host's facts and checks, for reports.
	Host() agentapi.Host
	// Images is every image's state, for reports.
	Images() []agentapi.ImageStatus
}
