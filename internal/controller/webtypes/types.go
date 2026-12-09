package webtypes

//go:generate go run github.com/gzuidhof/tygo@v0.2.21 generate --config ../../../tygo.yaml

type WebPage[T any] struct {
	Items  []T    `json:"items"`
	Before string `json:"before,omitempty"`
}

type WebCapacity struct {
	VCPUs            int `json:"vcpus"`
	MemoryMiB        int `json:"memoryMiB"`
	DiskGiB          int `json:"diskGiB"`
	MicroVMs         int `json:"microVMs"`
	ParallelLaunches int `json:"parallelLaunches"`
}

type WebServerSample struct {
	At            int64   `json:"at"`
	CPUPercent    float64 `json:"cpuPercent"`
	MemoryUsedMiB int64   `json:"memoryUsedMiB"`
	DiskFreeGiB   int64   `json:"diskFreeGiB"`
	Load1         float64 `json:"load1"`
	MicroVMs      int64   `json:"microVMs"`
}

type WebScaleSetSample struct {
	At           int64 `json:"at"`
	Desired      int64 `json:"desired"`
	Pending      int64 `json:"pending"`
	Starting     int64 `json:"starting"`
	Idle         int64 `json:"idle"`
	Busy         int64 `json:"busy"`
	AssignedJobs int64 `json:"assignedJobs"`
}

type WebBreaker struct {
	Server      string `json:"server"`
	ScaleSet    string `json:"scaleSet"`
	Since       int64  `json:"since"`
	WaitSeconds int64  `json:"waitSeconds"`
	LastFailure string `json:"lastFailure"`
	Trial       string `json:"trial"`
}

type WebCheck struct {
	Name    string `json:"name"`
	OK      bool   `json:"ok"`
	Message string `json:"message"`
}

type WebImage struct {
	Digest  string `json:"digest"`
	DiskGiB int    `json:"diskGiB"`
	State   string `json:"state"`
	Error   string `json:"error"`
}

type WebServer struct {
	Name          string            `json:"name"`
	Status        string            `json:"status"`
	Ready         bool              `json:"ready"`
	Labels        map[string]string `json:"labels"`
	Dedicated     []string          `json:"dedicated"`
	Capacity      WebCapacity       `json:"capacity"`
	Allocated     WebCapacity       `json:"allocated"`
	Usage         WebServerSample   `json:"usage"`
	AgentVersion  string            `json:"agentVersion"`
	Firecracker   string            `json:"firecracker"`
	LastReport    int64             `json:"lastReport"`
	ClockSkew     *float64          `json:"clockSkew" tstype:"number | null,required"`
	IdentityClash bool              `json:"identityClash"`
	Breakers      []WebBreaker      `json:"breakers"`
}

type WebServerDetail struct {
	WebServer `tstype:",extends"`
	OS        string             `json:"os"`
	Kernel    string             `json:"kernel"`
	CPUs      int                `json:"cpus"`
	MemoryMiB int                `json:"memoryMiB"`
	DNS       []string           `json:"dns"`
	Allow     []string           `json:"allow"`
	Checks    []WebCheck         `json:"checks"`
	Images    []WebImage         `json:"images"`
	Runners   WebPage[WebRunner] `json:"runners"`
}

type WebScaleSetConfig struct {
	GitHub       string            `json:"github"`
	ScaleSetName string            `json:"scaleSetName"`
	URL          string            `json:"url"`
	RunnerGroup  string            `json:"runnerGroup"`
	Labels       []string          `json:"labels"`
	MinRunners   int               `json:"minRunners"`
	MaxRunners   int               `json:"maxRunners"`
	ServerLabels map[string]string `json:"serverLabels"`
	Image        string            `json:"image"`
	VCPUs        int               `json:"vcpus"`
	MemoryMiB    int               `json:"memoryMiB"`
	DiskGiB      int               `json:"diskGiB"`
	IdleTimeout  string            `json:"idleTimeout"`
	Lifetime     string            `json:"maxRunnerLifetime"`
}

type WebScaleSet struct {
	Name             string               `json:"name"`
	Config           WebScaleSetConfig    `json:"config"`
	State            string               `json:"state"`
	Listening        bool                 `json:"listening"`
	ListenerError    string               `json:"listenerError"`
	LastError        string               `json:"lastError"`
	GitHubID         int64                `json:"githubID"`
	LabelsOnGitHub   []string             `json:"labelsOnGitHub"`
	GitHubStatistics *WebGitHubStatistics `json:"githubStatistics,omitempty"`
	Desired          int                  `json:"desired"`
	AssignedJobs     int                  `json:"assignedJobs"`
	Phases           map[string]int64     `json:"phases"`
	ImageDigest      string               `json:"imageDigest"`
	ImageSource      string               `json:"imageSource"`
	ImageVersion     string               `json:"imageVersion"`
	ImageReference   string               `json:"imageReference"`
	RejectedDigest   string               `json:"rejectedDigest"`
	RejectedReason   string               `json:"rejectedReason"`
	RolloutReady     int                  `json:"rolloutReady"`
	RolloutTotal     int                  `json:"rolloutTotal"`
	Breakers         []WebBreaker         `json:"breakers"`
	Held             bool                 `json:"held"`
}

type WebGitHubStatistics struct {
	TotalAvailableJobs     int `json:"totalAvailableJobs"`
	TotalAcquiredJobs      int `json:"totalAcquiredJobs"`
	TotalAssignedJobs      int `json:"totalAssignedJobs"`
	TotalRunningJobs       int `json:"totalRunningJobs"`
	TotalRegisteredRunners int `json:"totalRegisteredRunners"`
	TotalBusyRunners       int `json:"totalBusyRunners"`
	TotalIdleRunners       int `json:"totalIdleRunners"`
}

type WebRunner struct {
	Name      string `json:"name"`
	ScaleSet  string `json:"scaleSet"`
	Server    string `json:"server"`
	Phase     string `json:"phase"`
	Image     string `json:"image"`
	CreatedAt int64  `json:"createdAt"`
	EndReason string `json:"endReason"`
}

type WebPhase struct {
	Phase string `json:"phase"`
	At    int64  `json:"at"`
}

type WebRunnerDetail struct {
	WebRunner     `tstype:",extends"`
	Timeline      []WebPhase `json:"timeline"`
	Job           *WebJob    `json:"job,omitempty"`
	Error         string     `json:"error"`
	ConsoleTail   string     `json:"consoleTail"`
	PendingReason string     `json:"pendingReason"`
}

type WebJob struct {
	ScaleSet         string   `json:"scaleSet"`
	JobID            string   `json:"jobID"`
	Repository       string   `json:"repository"`
	WorkflowRef      string   `json:"workflowRef"`
	JobDisplayName   string   `json:"jobDisplayName"`
	EventName        string   `json:"eventName"`
	RunURL           string   `json:"runURL"`
	Runner           string   `json:"runner"`
	Server           string   `json:"server"`
	Result           string   `json:"result"`
	QueuedAt         *int64   `json:"queuedAt" tstype:"number | null,required"`
	RunnerAssignedAt *int64   `json:"runnerAssignedAt" tstype:"number | null,required"`
	FinishedAt       *int64   `json:"finishedAt" tstype:"number | null,required"`
	WaitSeconds      *float64 `json:"waitSeconds" tstype:"number | null,required"`
	RunSeconds       *float64 `json:"runSeconds" tstype:"number | null,required"`
}

type WebEvent struct {
	ID       string `json:"id"`
	At       int64  `json:"at"`
	Severity string `json:"severity"`
	Kind     string `json:"kind"`
	Object   string `json:"object"`
	Reason   string `json:"reason"`
	Message  string `json:"message"`
}

type WebProblem struct {
	Kind    string `json:"kind"`
	Object  string `json:"object"`
	Message string `json:"message"`
	Link    string `json:"link"`
}

type WebOverview struct {
	Healthy            bool                `json:"healthy"`
	Problems           []WebProblem        `json:"problems"`
	ServersReady       int                 `json:"serversReady"`
	ServersTotal       int                 `json:"serversTotal"`
	ScaleSetsListening int                 `json:"scaleSetsListening"`
	ScaleSetsTotal     int                 `json:"scaleSetsTotal"`
	Runners            map[string]int64    `json:"runners"`
	JobsRunning        int64               `json:"jobsRunning"`
	JobsWaiting        int64               `json:"jobsWaiting"`
	Capacity           WebCapacity         `json:"capacity"`
	Allocated          WebCapacity         `json:"allocated"`
	Samples            []WebScaleSetSample `json:"samples"`
	Events             []WebEvent          `json:"events"`
}

type WebPercentiles struct {
	P50 *float64 `json:"p50" tstype:"number | null,required"`
	P95 *float64 `json:"p95" tstype:"number | null,required"`
}

type WebStats struct {
	Waiting   WebPercentiles   `json:"waiting"`
	Run       WebPercentiles   `json:"run"`
	Boot      WebPercentiles   `json:"boot"`
	Results   map[string]int64 `json:"results"`
	Ends      map[string]int64 `json:"ends"`
	BusyShare *float64         `json:"busyShare" tstype:"number | null,required"`
	VCPUUse   *float64         `json:"vcpuUse" tstype:"number | null,required"`
	MemoryUse *float64         `json:"memoryUse" tstype:"number | null,required"`
	From      int64            `json:"from"`
	To        int64            `json:"to"`
}
