// Package agent is the agent that runs on every server: it joins the
// controller, keeps a run, and makes the server's microVMs match what the
// controller assigns it. See docs/design/03-agent.md.
package agent

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/pipelineorbit/fc-scaleset/internal/agentapi"
	"github.com/pipelineorbit/fc-scaleset/internal/network"
)

// DefaultConfigFile is where the agent reads its configuration.
const DefaultConfigFile = "/etc/fc-scaleset/agent.yaml"

// maxConfigBytes bounds the config file, which is small.
const maxConfigBytes = 1 << 20

// maxJailUID is the highest jail UID: systemd's dynamic users start at
// 61184, so staying below 60000 can't collide with them.
const maxJailUID = 60000

// Config is /etc/fc-scaleset/agent.yaml: only what's specific to the server.
type Config struct {
	Controller string `yaml:"controller"`
	// CAFile is PEM certificates to trust for the controller instead of the
	// system's roots, when it serves a certificate from a private CA. A CA
	// from the join token takes precedence.
	CAFile        string `yaml:"caFile"`
	JoinTokenFile string `yaml:"joinTokenFile"`
	// Name defaults to the host name, in lowercase.
	Name                string            `yaml:"name"`
	StateDir            string            `yaml:"stateDir"`
	Network             NetworkConfig     `yaml:"network"`
	JailUIDBase         int               `yaml:"jailUIDBase"`
	Reserved            Reserved          `yaml:"reserved"`
	CPUOvercommit       float64           `yaml:"cpuOvercommit"`
	DiskOvercommit      float64           `yaml:"diskOvercommit"`
	MaxMicroVMs         int               `yaml:"maxMicroVMs"`
	MaxParallelLaunches int               `yaml:"maxParallelLaunches"`
	Firecracker         FirecrackerConfig `yaml:"firecracker"`
}

type NetworkConfig struct {
	// Uplink defaults to the interface with the default route.
	Uplink    string   `yaml:"uplink"`
	Subnet    string   `yaml:"subnet"`
	TapPrefix string   `yaml:"tapPrefix"`
	DNS       []string `yaml:"dns"`
	// Allow is private addresses or prefixes guests may reach, each with an
	// optional port: 10.20.0.15:443.
	Allow           []string `yaml:"allow"`
	BlockController bool     `yaml:"blockController"`
	// ControllerHosts is the controller's other names or addresses, which
	// guests can't reach either: the public name other servers dial, when
	// this agent dials the controller on loopback.
	ControllerHosts []string `yaml:"controllerHosts"`
}

type Reserved struct {
	MemoryMiB int `yaml:"memoryMiB"`
	VCPUs     int `yaml:"vcpus"`
}

// FirecrackerConfig names binaries installed by other means, instead of the
// release the controller pins.
type FirecrackerConfig struct {
	FirecrackerBin string `yaml:"firecrackerBin"`
	JailerBin      string `yaml:"jailerBin"`
}

// AllowEntry is one parsed network.allow entry. Port 0 is every port but 25.
type AllowEntry struct {
	Prefix netip.Prefix
	Port   uint16
}

func (e AllowEntry) String() string {
	s := e.Prefix.String()
	if e.Prefix.IsSingleIP() {
		s = e.Prefix.Addr().String()
	}
	if e.Port != 0 {
		s += ":" + strconv.Itoa(int(e.Port))
	}
	return s
}

// DefaultConfig is the configuration before the file is read.
func DefaultConfig() Config {
	return Config{
		JoinTokenFile: "/etc/fc-scaleset/join-token",
		StateDir:      "/var/lib/fc-scaleset",
		Network: NetworkConfig{
			Subnet:          "172.16.0.0/16",
			TapPrefix:       "fcs",
			DNS:             []string{"1.1.1.1", "8.8.8.8"},
			BlockController: true,
		},
		JailUIDBase:         10000,
		Reserved:            Reserved{MemoryMiB: 4096},
		CPUOvercommit:       1,
		DiskOvercommit:      1,
		MaxParallelLaunches: 4,
	}
}

// LoadConfig reads and checks the agent's configuration.
func LoadConfig(path string) (*Config, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("failed to read the agent's configuration: %w", err)
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxConfigBytes+1))
	if err != nil {
		return nil, fmt.Errorf("failed to read %s: %w", path, err)
	}
	if len(raw) > maxConfigBytes {
		return nil, fmt.Errorf("%s is larger than %d bytes", path, maxConfigBytes)
	}
	return ParseConfig(raw)
}

// ParseConfig parses and checks a configuration file's contents. Unknown
// keys are errors, so a misspelled one isn't silently ignored.
func ParseConfig(raw []byte) (*Config, error) {
	c := DefaultConfig()
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(&c); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("failed to parse the agent's configuration: %w", err)
	}
	// Settings in a second document would look applied but be ignored.
	var more any
	if err := dec.Decode(&more); !errors.Is(err, io.EOF) {
		return nil, errors.New("the agent's configuration must be a single YAML document")
	}
	if c.Name == "" {
		host, err := os.Hostname()
		if err != nil {
			return nil, fmt.Errorf("name isn't set and the host name is unknown: %w", err)
		}
		c.Name = strings.ToLower(host)
	}
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

// Validate checks everything that can be checked without the host, and
// lists every problem at once.
func (c *Config) Validate() error {
	var problems []string
	add := func(err error) {
		if err != nil {
			problems = append(problems, err.Error())
		}
	}
	_, err := agentapi.ParseControllerURL(c.Controller)
	add(err)
	add(agentapi.ValidateServerName(c.Name))
	add(absolute("stateDir", c.StateDir))
	add(absolute("joinTokenFile", c.JoinTokenFile))
	if c.CAFile != "" {
		add(absolute("caFile", c.CAFile))
	}
	fc := c.Firecracker
	if (fc.FirecrackerBin == "") != (fc.JailerBin == "") {
		add(errors.New("set both firecracker.firecrackerBin and firecracker.jailerBin, or neither"))
	} else if fc.FirecrackerBin != "" {
		add(absolute("firecracker.firecrackerBin", fc.FirecrackerBin))
		add(absolute("firecracker.jailerBin", fc.JailerBin))
		// Jails and the cleanup of leftovers go by this name.
		if filepath.Base(fc.FirecrackerBin) != "firecracker" {
			add(fmt.Errorf("firecracker.firecrackerBin %q must be named firecracker, which jails and cleanup go by", fc.FirecrackerBin))
		}
	}
	add(network.ValidateTapPrefix(c.Network.TapPrefix))
	if c.Network.Uplink != "" {
		add(validInterfaceName(c.Network.Uplink))
	}
	subnet, err := c.Subnet()
	add(err)
	if err == nil {
		_, err = c.DNS()
		add(err)
		_, err = c.Allow()
		add(err)
		for _, h := range c.Network.ControllerHosts {
			add(validControllerHost(h))
		}
		// Compared with what's left of the range, so a huge base can't
		// overflow the sum.
		if c.JailUIDBase < 1000 || c.JailUIDBase > maxJailUID-network.Capacity(subnet) {
			add(fmt.Errorf("jailUIDBase %d, plus one UID for each of the subnet's %d microVMs, must stay between 1000 and %d", c.JailUIDBase, network.Capacity(subnet), maxJailUID))
		}
	}
	if c.Reserved.MemoryMiB < 0 || c.Reserved.VCPUs < 0 {
		add(errors.New("reserved.memoryMiB and reserved.vcpus can't be negative"))
	}
	add(overcommit("cpuOvercommit", c.CPUOvercommit))
	add(overcommit("diskOvercommit", c.DiskOvercommit))
	if c.MaxMicroVMs < 0 {
		add(fmt.Errorf("maxMicroVMs can't be negative, not %d", c.MaxMicroVMs))
	}
	if c.MaxParallelLaunches < 1 || c.MaxParallelLaunches > 64 {
		add(fmt.Errorf("maxParallelLaunches must be between 1 and 64, not %d", c.MaxParallelLaunches))
	}
	if len(problems) > 0 {
		return errors.New("invalid agent configuration:\n  " + strings.Join(problems, "\n  "))
	}
	return nil
}

func absolute(key, path string) error {
	if !filepath.IsAbs(path) {
		return fmt.Errorf("%s %q must be an absolute path", key, path)
	}
	return nil
}

func overcommit(key string, v float64) error {
	if math.IsNaN(v) || v <= 0 || v > 100 {
		return fmt.Errorf("%s must be above 0 and at most 100, not %v", key, v)
	}
	return nil
}

// privateRanges are the ranges a guest subnet may be in. Guests can't reach
// any of them unless network.allow says so.
var privateRanges = []netip.Prefix{
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.168.0.0/16"),
}

var hostName = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9.-]{0,251}[a-zA-Z0-9])?$`)

// validControllerHost checks a network.controllerHosts entry: a host name or
// an IP address, without a scheme or port.
func validControllerHost(h string) error {
	if _, err := netip.ParseAddr(h); err == nil || hostName.MatchString(h) {
		return nil
	}
	return fmt.Errorf("network.controllerHosts %q must be a host name or IP address, without a scheme or port", h)
}

// neverAllowed is what no exception may open, whatever the configuration:
// step 2 of the network rules, without the guests' subnet and the
// controller's addresses, which depend on the configuration.
var neverAllowed = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("127.0.0.0/8"),
	netip.MustParsePrefix("169.254.0.0/16"),
	netip.MustParsePrefix("224.0.0.0/4"),
	netip.MustParsePrefix("240.0.0.0/4"),
}

// Subnet is network.subnet: the guests' addresses, one /30 per microVM.
func (c *Config) Subnet() (netip.Prefix, error) {
	p, err := netip.ParsePrefix(c.Network.Subnet)
	if err != nil || network.Capacity(p) == 0 {
		return netip.Prefix{}, fmt.Errorf("network.subnet %q must be an IPv4 prefix of /30 or larger", c.Network.Subnet)
	}
	p = p.Masked()
	for _, r := range privateRanges {
		if r.Contains(p.Addr()) && p.Bits() >= r.Bits() {
			return p, nil
		}
	}
	return netip.Prefix{}, fmt.Errorf("network.subnet %s must be inside a private range: 10.0.0.0/8, 100.64.0.0/10, 172.16.0.0/12 or 192.168.0.0/16", p)
}

func forbidden(p, subnet netip.Prefix) (netip.Prefix, bool) {
	for _, n := range append([]netip.Prefix{subnet}, neverAllowed...) {
		if p.Overlaps(n) {
			return n, true
		}
	}
	return netip.Prefix{}, false
}

// DNS is network.dns: one or two IPv4 servers that guests use.
func (c *Config) DNS() ([]netip.Addr, error) {
	subnet, err := c.Subnet()
	if err != nil {
		return nil, err
	}
	if len(c.Network.DNS) == 0 || len(c.Network.DNS) > 2 {
		return nil, errors.New("network.dns must list one or two servers")
	}
	addrs := make([]netip.Addr, 0, len(c.Network.DNS))
	for _, s := range c.Network.DNS {
		a, err := netip.ParseAddr(s)
		if err != nil || !a.Is4() {
			return nil, fmt.Errorf("network.dns %q isn't an IPv4 address", s)
		}
		if n, bad := forbidden(netip.PrefixFrom(a, 32), subnet); bad {
			return nil, fmt.Errorf("network.dns %s is in %s, which guests can never reach", a, n)
		}
		addrs = append(addrs, a)
	}
	return addrs, nil
}

// Allow parses network.allow. An entry that overlaps what guests can never
// reach, or that opens port 25, is refused rather than ignored, so the
// mistake shows at once.
func (c *Config) Allow() ([]AllowEntry, error) {
	subnet, err := c.Subnet()
	if err != nil {
		return nil, err
	}
	entries := make([]AllowEntry, 0, len(c.Network.Allow))
	for _, s := range c.Network.Allow {
		e, err := parseAllow(s)
		if err != nil {
			return nil, err
		}
		if n, bad := forbidden(e.Prefix, subnet); bad {
			return nil, fmt.Errorf("network.allow %q overlaps %s, which guests can never reach", s, n)
		}
		entries = append(entries, e)
	}
	return entries, nil
}

func parseAllow(s string) (AllowEntry, error) {
	invalid := fmt.Errorf("network.allow %q must be an IPv4 address or prefix with an optional port, such as 10.20.0.15:443", s)
	addr, port, hasPort := strings.Cut(s, ":")
	var e AllowEntry
	if hasPort {
		p, err := strconv.ParseUint(port, 10, 16)
		if err != nil || p == 0 {
			return AllowEntry{}, invalid
		}
		if p == 25 {
			return AllowEntry{}, fmt.Errorf("network.allow %q opens port 25, which guests can never reach", s)
		}
		e.Port = uint16(p)
	}
	if strings.Contains(addr, "/") {
		p, err := netip.ParsePrefix(addr)
		if err != nil || !p.Addr().Is4() {
			return AllowEntry{}, invalid
		}
		e.Prefix = p.Masked()
	} else {
		a, err := netip.ParseAddr(addr)
		if err != nil || !a.Is4() {
			return AllowEntry{}, invalid
		}
		e.Prefix = netip.PrefixFrom(a, 32)
	}
	return e, nil
}
