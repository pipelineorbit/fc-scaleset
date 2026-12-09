// Package agentapi is the protocol between the controller and its agents:
// the request and response types of the four endpoints, join tokens, the run
// header and error codes, and the agent's client. See
// docs/design/04-agent-protocol.md.
package agentapi

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Paths of the endpoints.
const (
	PathJoin        = "/agent/v1/join"
	PathConnect     = "/agent/v1/connect"
	PathAssignments = "/agent/v1/assignments"
	PathStatus      = "/agent/v1/status"
)

// Headers.
const (
	// HeaderRun carries the agent's run: "<number>.<id>".
	HeaderRun = "FCS-Run"
	// HeaderController carries the controller's instance ID, which changes
	// every time it starts.
	HeaderController = "FCS-Controller"
)

// Limits on what each side reads.
const (
	MaxJoinBytes   = 16 << 10
	MaxStatusBytes = 4 << 20
	MaxHostBytes   = 64 << 10
	MaxImagesBytes = 256 << 10
	// MaxErrorBytes and MaxConsoleTailBytes are per microVM; the agent cuts
	// anything longer.
	MaxErrorBytes       = 1 << 10
	MaxConsoleTailBytes = 16 << 10
	// MaxDiagnosticsBytes is the room for errors and console tails in one
	// report; the rest wait for later reports.
	MaxDiagnosticsBytes = 256 << 10
	// MaxWait is the longest a watch waits for a change.
	MaxWait = 55 * time.Second
)

// Duration is a time.Duration that's a string such as "10s" in JSON.
type Duration time.Duration

func (d Duration) MarshalJSON() ([]byte, error) {
	return json.Marshal(time.Duration(d).String())
}

func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return err
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return err
	}
	*d = Duration(v)
	return nil
}

// JoinRequest trades a join token for a server's identity. The agent makes
// its own server token and sends only its SHA-256, so a lost answer can be
// retried and the controller never holds a secret it could leak.
type JoinRequest struct {
	Token     string `json:"token"`
	Name      string `json:"name"`
	TokenHash string `json:"tokenHash"`
}

type JoinResponse struct {
	ServerID string            `json:"serverID"`
	Labels   map[string]string `json:"labels"`
}

type ConnectRequest struct {
	AgentVersion string `json:"agentVersion"`
}

type ConnectResponse struct {
	Server         string   `json:"server"`
	ReportInterval Duration `json:"reportInterval"`
	LeaseDuration  Duration `json:"leaseDuration"`
}

// Assignments is the answer to a watch: what changed for the server since the
// agent's revision, or everything when Full is set.
type Assignments struct {
	Revision    int64           `json:"revision"`
	Full        bool            `json:"full"`
	Firecracker FirecrackerSpec `json:"firecracker"`
	Images      []ImageSpec     `json:"images"`
	Runners     []Assignment    `json:"runners"`
}

type FirecrackerSpec struct {
	Version string `json:"version"`
}

// ImageSpec is an image the server should have ready, at these disk sizes.
type ImageSpec struct {
	Reference string `json:"reference"`
	DiskGiB   []int  `json:"diskGiB"`
}

// Assignment is a runner as its server's agent sees it.
type Assignment struct {
	Name      string `json:"name"`
	Revision  int64  `json:"revision"`
	ScaleSet  string `json:"scaleSet"`
	Phase     string `json:"phase"`
	Desired   string `json:"desired"`
	Image     string `json:"image"`
	VCPUs     int    `json:"vcpus"`
	MemoryMiB int    `json:"memoryMiB"`
	DiskGiB   int    `json:"diskGiB"`
	BootArgs  string `json:"bootArgs,omitempty"`
	// StopIn is the seconds left until the stop time when the controller
	// wrote the answer: 0 once it has passed, nil when there's none.
	StopIn *int64 `json:"stopIn,omitempty"`
	// JITConfig is only there while the runner is starting and the
	// controller still has it. It's a secret.
	JITConfig string `json:"jitConfig,omitempty"`
	// CACerts is the PEM certificates the guest should trust for its GitHub,
	// when the scale set's github entry has a caFile.
	CACerts string `json:"caCerts,omitempty"`
}

// Desired states.
const (
	DesiredRunning = "running"
	DesiredStopped = "stopped"
)

// Runner phases an agent sees. Runners before starting aren't assigned.
const (
	PhaseStarting   = "starting"
	PhaseIdle       = "idle"
	PhaseBusy       = "busy"
	PhaseStopping   = "stopping"
	PhaseTerminated = "terminated"
)

// Status is the server's full state, every time.
type Status struct {
	Seq                int64     `json:"seq"`
	ObservedController string    `json:"observedController"`
	ObservedRevision   int64     `json:"observedRevision"`
	AgentTime          time.Time `json:"agentTime"`
	AgentVersion       string    `json:"agentVersion,omitempty"`
	// Host and Images are kept raw so the controller can check their sizes
	// before it parses them.
	Host     json.RawMessage `json:"host"`
	Images   json.RawMessage `json:"images"`
	MicroVMs []MicroVM       `json:"microVMs"`
}

type Host struct {
	OS          string            `json:"os"`
	Kernel      string            `json:"kernel"`
	CPUs        int               `json:"cpus"`
	MemoryMiB   int               `json:"memoryMiB"`
	Network     HostNetwork       `json:"network"`
	Allocatable Allocatable       `json:"allocatable"`
	Usage       Usage             `json:"usage"`
	Firecracker FirecrackerStatus `json:"firecracker"`
	Checks      []Check           `json:"checks"`
}

type HostNetwork struct {
	DNS   []string `json:"dns"`
	Allow []string `json:"allow"`
}

// Allocatable is what the server can give runners, after what's reserved
// for the host and what images and pulls in progress take.
type Allocatable struct {
	VCPUs            int `json:"vcpus"`
	MemoryMiB        int `json:"memoryMiB"`
	DiskGiB          int `json:"diskGiB"`
	MicroVMs         int `json:"microVMs"`
	ParallelLaunches int `json:"parallelLaunches"`
}

type Usage struct {
	CPUPercent    float64 `json:"cpuPercent"`
	MemoryUsedMiB int     `json:"memoryUsedMiB"`
	DiskFreeGiB   int     `json:"diskFreeGiB"`
	Load1         float64 `json:"load1"`
}

type FirecrackerStatus struct {
	Version   string   `json:"version"`
	Installed []string `json:"installed"`
}

type Check struct {
	Name    string `json:"name"`
	OK      bool   `json:"ok"`
	Message string `json:"message,omitempty"`
}

// ImageStatus is one image at one disk size on the server.
type ImageStatus struct {
	Digest  string `json:"digest"`
	DiskGiB int    `json:"diskGiB"`
	State   string `json:"state"`
	Error   string `json:"error,omitempty"`
}

// Image states.
const (
	ImagePulling = "pulling"
	ImageReady   = "ready"
	ImageFailed  = "failed"
)

// MicroVM is one runner the agent has, from the moment it takes it.
type MicroVM struct {
	Name        string    `json:"name"`
	State       string    `json:"state"`
	Listening   bool      `json:"listening,omitempty"`
	Exit        string    `json:"exit,omitempty"`
	Since       time.Time `json:"since"`
	Error       string    `json:"error,omitempty"`
	ConsoleTail string    `json:"consoleTail,omitempty"`
}

// MicroVM states.
const (
	VMPreparing = "preparing"
	VMBooting   = "booting"
	VMRunning   = "running"
	VMStopping  = "stopping"
	VMExited    = "exited"
	VMFailed    = "failed"
	VMRefused   = "refused"
)

// Exit reasons.
const (
	ExitGuestReboot = "guest-reboot"
	ExitStopped     = "stopped"
	ExitCrashed     = "crashed"
)

// Over reports whether a microVM in this state has ended.
func Over(state string) bool {
	return state == VMExited || state == VMFailed || state == VMRefused
}

// StatusResponse lists the ended microVMs the controller is done with, and
// asks for a full list when the report had one it doesn't expect.
type StatusResponse struct {
	Done   []string `json:"done"`
	Resync bool     `json:"resync"`
}

// MaxServerNameLength is the longest server name: a DNS label's length.
const MaxServerNameLength = 63

// ValidateServerName checks a server's name: lowercase letters, digits, dots
// and hyphens, starting and ending with a letter or digit, so it reads the
// same in logs, labels and URLs.
func ValidateServerName(name string) error {
	ok := len(name) > 0 && len(name) <= MaxServerNameLength
	for i := 0; ok && i < len(name); i++ {
		c := name[i]
		alnum := c >= 'a' && c <= 'z' || c >= '0' && c <= '9'
		ok = alnum || (c == '-' || c == '.') && i > 0 && i < len(name)-1
	}
	if !ok {
		return fmt.Errorf("server name %q must be 1 to %d lowercase letters, digits, dots and hyphens, starting and ending with a letter or digit", name, MaxServerNameLength)
	}
	return nil
}

// Run is one start of an agent: a number that goes up with every start, and
// a random ID.
type Run struct {
	Number int64
	ID     string
}

func (r Run) String() string { return strconv.FormatInt(r.Number, 10) + "." + r.ID }

// ParseRun parses the FCS-Run header.
func ParseRun(s string) (Run, error) {
	number, id, ok := strings.Cut(s, ".")
	n, err := strconv.ParseInt(number, 10, 64)
	if !ok || err != nil || n < 1 || id == "" || len(id) > 64 || strings.ContainsAny(id, " \t\r\n") {
		return Run{}, fmt.Errorf("invalid %s header %q", HeaderRun, s)
	}
	return Run{Number: n, ID: id}, nil
}

// Compare is -1, 0 or 1 as r is older than, the same as, or newer than o.
// The same number with another ID counts as older: another process claims
// the same run, and neither may supersede the other.
func (r Run) Compare(o Run) int {
	switch {
	case r.Number > o.Number:
		return 1
	case r.Number == o.Number && r.ID == o.ID:
		return 0
	default:
		return -1
	}
}
