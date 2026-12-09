package main

import (
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"os"
	"strings"

	"github.com/pipelineorbit/fc-scaleset/internal/network"
)

const (
	defaultImage          = "ghcr.io/pipelineorbit/fc-runner-images/ubuntu-24.04:latest"
	defaultStateDir       = "/var/lib/fc-scaleset"
	defaultFirecrackerBin = "/usr/local/bin/firecracker"
	defaultJailerBin      = "/usr/local/bin/jailer"
	defaultSubnet         = "172.16.0.0/16"
	defaultTapPrefix      = "fcs"
	defaultUIDBase        = 10000
)

var defaultDNS = []string{"1.1.1.1", "8.8.8.8"}

// LogConfig is shared by every command.
type LogConfig struct {
	LogLevel  string
	LogFormat string
}

// VMConfig describes the microVMs and where their files live on the host.
type VMConfig struct {
	Image          string
	StateDir       string
	FirecrackerBin string
	JailerBin      string
	VCPUs          int
	MemoryMiB      int
	DiskGiB        int
	Subnet         string
	TapPrefix      string
	UIDBase        int
	DNS            []string
	BootArgs       string
}

func (c *LogConfig) Validate() error {
	if c.LogLevel == "" {
		c.LogLevel = "info"
	}
	if c.LogFormat == "" {
		c.LogFormat = "text"
	}
	switch strings.ToLower(c.LogLevel) {
	case "debug", "info", "warn", "error":
	default:
		return fmt.Errorf("invalid log level %q: use debug, info, warn, or error", c.LogLevel)
	}
	switch c.LogFormat {
	case "text", "json", "none":
	default:
		return fmt.Errorf("invalid log format %q: use text, json, or none", c.LogFormat)
	}
	return nil
}

func (c *VMConfig) Validate() error {
	if strings.TrimSpace(c.Image) == "" {
		return errors.New("image is required")
	}
	if !strings.HasPrefix(c.StateDir, "/") {
		return fmt.Errorf("state directory %q must be an absolute path", c.StateDir)
	}
	for name, path := range map[string]string{"firecracker": c.FirecrackerBin, "jailer": c.JailerBin} {
		if !strings.HasPrefix(path, "/") {
			return fmt.Errorf("%s binary %q must be an absolute path", name, path)
		}
	}
	// Firecracker accepts 1 or an even number of vCPUs, up to 32.
	if c.VCPUs < 1 || c.VCPUs > 32 || (c.VCPUs > 1 && c.VCPUs%2 != 0) {
		return fmt.Errorf("vcpus must be 1 or an even number up to 32, not %d", c.VCPUs)
	}
	if c.MemoryMiB < 512 {
		return fmt.Errorf("memory-mib must be at least 512, not %d", c.MemoryMiB)
	}
	if c.DiskGiB < 4 || c.DiskGiB > 16384 {
		return fmt.Errorf("disk-gib must be between 4 and 16384, not %d", c.DiskGiB)
	}
	if _, err := c.SubnetPrefix(); err != nil {
		return err
	}
	if err := network.ValidateTapPrefix(c.TapPrefix); err != nil {
		return err
	}
	if c.UIDBase < 1 {
		return fmt.Errorf("jail-uid-base must be positive, not %d", c.UIDBase)
	}
	if _, err := c.DNSAddrs(); err != nil {
		return err
	}
	return nil
}

// SubnetPrefix parses --subnet.
func (c *VMConfig) SubnetPrefix() (netip.Prefix, error) {
	prefix, err := netip.ParsePrefix(c.Subnet)
	if err != nil || network.Capacity(prefix) == 0 {
		return netip.Prefix{}, fmt.Errorf("subnet %q must be an IPv4 prefix of /30 or larger, e.g. %s", c.Subnet, defaultSubnet)
	}
	return prefix.Masked(), nil
}

// DNSAddrs parses --dns.
func (c *VMConfig) DNSAddrs() ([]netip.Addr, error) {
	if len(c.DNS) == 0 || len(c.DNS) > 2 {
		return nil, errors.New("give one or two DNS servers")
	}
	addrs := make([]netip.Addr, 0, len(c.DNS))
	for _, s := range c.DNS {
		addr, err := netip.ParseAddr(strings.TrimSpace(s))
		if err != nil || !addr.Is4() {
			return nil, fmt.Errorf("DNS server %q is not an IPv4 address", s)
		}
		addrs = append(addrs, addr)
	}
	return addrs, nil
}

// DiskBytes is the size of each microVM's root disk.
func (c *VMConfig) DiskBytes() int64 {
	return int64(c.DiskGiB) << 30
}

func (c *LogConfig) Logger() *slog.Logger {
	var lvl slog.Level
	switch strings.ToLower(c.LogLevel) {
	case "debug":
		lvl = slog.LevelDebug
	case "warn":
		lvl = slog.LevelWarn
	case "error":
		lvl = slog.LevelError
	default:
		lvl = slog.LevelInfo
	}
	opts := &slog.HandlerOptions{AddSource: true, Level: lvl}
	switch c.LogFormat {
	case "json":
		return slog.New(slog.NewJSONHandler(os.Stdout, opts))
	case "text":
		return slog.New(slog.NewTextHandler(os.Stdout, opts))
	default:
		return slog.New(slog.DiscardHandler)
	}
}
