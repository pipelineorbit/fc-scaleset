package main

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/pipelineorbit/fc-scaleset/internal/agent"
	"github.com/pipelineorbit/fc-scaleset/internal/controller"
)

func validVMConfig() VMConfig {
	return VMConfig{
		Image:          defaultImage,
		StateDir:       defaultStateDir,
		FirecrackerBin: defaultFirecrackerBin,
		JailerBin:      defaultJailerBin,
		VCPUs:          2,
		MemoryMiB:      8192,
		DiskGiB:        40,
		Subnet:         defaultSubnet,
		TapPrefix:      defaultTapPrefix,
		UIDBase:        defaultUIDBase,
		DNS:            defaultDNS,
	}
}

func TestConfigValidate(t *testing.T) {
	tests := []struct {
		name   string
		modify func(*VMConfig)
		err    string
	}{
		{name: "valid", modify: func(*VMConfig) {}},
		{name: "odd vCPUs", modify: func(c *VMConfig) { c.VCPUs = 3 }, err: "vcpus"},
		{name: "one vCPU", modify: func(c *VMConfig) { c.VCPUs = 1 }},
		{name: "little memory", modify: func(c *VMConfig) { c.MemoryMiB = 256 }, err: "memory-mib"},
		{name: "small disk", modify: func(c *VMConfig) { c.DiskGiB = 2 }, err: "disk-gib"},
		{name: "relative state dir", modify: func(c *VMConfig) { c.StateDir = "state" }, err: "absolute"},
		{name: "relative jailer", modify: func(c *VMConfig) { c.JailerBin = "jailer" }, err: "jailer binary"},
		{name: "IPv6 subnet", modify: func(c *VMConfig) { c.Subnet = "fd00::/64" }, err: "IPv4 prefix"},
		{name: "bad tap prefix", modify: func(c *VMConfig) { c.TapPrefix = "Tap_" }, err: "tap prefix"},
		{name: "three DNS servers", modify: func(c *VMConfig) { c.DNS = []string{"1.1.1.1", "8.8.8.8", "9.9.9.9"} }, err: "DNS"},
		{name: "bad DNS server", modify: func(c *VMConfig) { c.DNS = []string{"dns.example"} }, err: "not an IPv4 address"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := validVMConfig()
			tt.modify(&c)
			err := c.Validate()
			if tt.err == "" {
				assert.NoError(t, err)
			} else {
				assert.ErrorContains(t, err, tt.err)
			}
		})
	}
}

func TestSingleServiceCommandsAreRemoved(t *testing.T) {
	for _, args := range [][]string{{"--url", "https://github.com/acme"}, {"run"}, {"delete"}} {
		cmd := newCommand(defaultActions())
		cmd.SetArgs(args)
		require.Error(t, cmd.Execute())
	}
	cmd := newCommand(defaultActions())
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{})
	require.NoError(t, cmd.Execute())
	assert.Contains(t, out.String(), "controller")
	assert.NotContains(t, out.String(), "--token")
}

func TestInstallerConfigurationExamples(t *testing.T) {
	raw, err := os.ReadFile("host/controller.yaml.example")
	require.NoError(t, err)
	cfg, err := controller.ParseConfig(raw, firecrackerReleases())
	require.NoError(t, err)
	assert.Empty(t, cfg.ScaleSets, "installing must not register an example scale set")
	raw, err = os.ReadFile("host/agent.yaml.example")
	require.NoError(t, err)
	_, err = agent.ParseConfig(raw)
	require.NoError(t, err)
}

func TestAgentPathsForInstaller(t *testing.T) {
	dir := t.TempDir()
	run := func(yaml string) (string, error) {
		path := filepath.Join(dir, "agent.yaml")
		require.NoError(t, os.WriteFile(path, []byte(yaml), 0o600))
		cmd := newCommand(defaultActions())
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetArgs([]string{"agent", "paths", "--config", path})
		err := cmd.Execute()
		return out.String(), err
	}
	example, err := os.ReadFile("host/agent.yaml.example")
	require.NoError(t, err)
	out, err := run(string(example))
	require.NoError(t, err)
	assert.Equal(t, "/var/lib/fc-scaleset\n/etc/fc-scaleset/join-token\n", out)
	out, err = run("controller: https://ctl.example:8443\nstateDir: /srv/fcs\njoinTokenFile: /root/token\n")
	require.NoError(t, err)
	assert.Equal(t, "/srv/fcs\n/root/token\n", out)
	_, err = run("controller: https://ctl.example:8443\nstateDir: relative\n")
	require.Error(t, err)
}

func TestSmokeAndImagePullCommands(t *testing.T) {
	var smokeCfg SmokeConfig
	var pullCfg PullConfig
	a := defaultActions()
	a.smoke = func(_ context.Context, c SmokeConfig) error { smokeCfg = c; return nil }
	a.pull = func(_ context.Context, c PullConfig) error { pullCfg = c; return nil }

	cmd := newCommand(a)
	cmd.SetArgs([]string{"smoke", "--image", "output/ubuntu-24.04", "--state-dir", "/mnt/fcs", "--timeout", "5m"})
	require.NoError(t, cmd.Execute())
	assert.Equal(t, "output/ubuntu-24.04", smokeCfg.Image)
	assert.Equal(t, "/mnt/fcs", smokeCfg.StateDir)
	assert.Equal(t, 5*time.Minute, smokeCfg.Timeout)

	cmd = newCommand(a)
	cmd.SetArgs([]string{"image", "pull", "--disk-gib", "20"})
	require.NoError(t, cmd.Execute())
	assert.Equal(t, defaultImage, pullCfg.Image)
	assert.Equal(t, 20, pullCfg.DiskGiB)
	assert.Empty(t, pullCfg.Dir)

	cmd = newCommand(a)
	cmd.SetArgs([]string{"image", "pull", "--image", "registry.example/runners/ubuntu:dev", "--dir", "out/ubuntu"})
	require.NoError(t, cmd.Execute())
	assert.Equal(t, "out/ubuntu", pullCfg.Dir)
}

func TestImagePushCommand(t *testing.T) {
	var got PushConfig
	a := defaultActions()
	a.push = func(_ context.Context, c PushConfig) error { got = c; return nil }
	dir := t.TempDir()

	cmd := newCommand(a)
	cmd.SetArgs([]string{"image", "push", "--image", "registry.example/runners/ubuntu:dev", "--dir", dir,
		"--annotation", "org.opencontainers.image.source=https://github.com/acme/images", "--annotation", "note=a=b"})
	require.NoError(t, cmd.Execute())
	assert.Equal(t, "registry.example/runners/ubuntu:dev", got.Image)
	annotations, err := got.annotations()
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"org.opencontainers.image.source": "https://github.com/acme/images", "note": "a=b"}, annotations)

	for args, want := range map[string]string{
		"--image registry.example/runners/ubuntu --dir " + dir:                                         "needs a tag",
		"--image registry.example/runners/ubuntu@sha256:" + strings.Repeat("a", 64) + " --dir " + dir:  "needs a tag",
		"--image registry.example/runners/ubuntu@sha512:" + strings.Repeat("a", 128) + " --dir " + dir: "needs a tag",
		"--image registry.example/runners/ubuntu:dev --dir " + dir + "/missing":                        "isn't a directory",
		"--image registry.example/runners/ubuntu:dev --dir " + dir + " --annotation novalue":           "isn't key=value",
		"--dir " + dir: `required flag(s) "image" not set`,
	} {
		a.push = func(context.Context, PushConfig) error {
			t.Fatal("push must not run with an invalid configuration")
			return nil
		}
		cmd := newCommand(a)
		cmd.SetArgs(append([]string{"image", "push"}, strings.Fields(args)...))
		assert.ErrorContains(t, cmd.Execute(), want, args)
	}
}

func TestImagePullDirExportsALocalImage(t *testing.T) {
	src := t.TempDir()
	for name, data := range map[string]string{"vmlinux": "kernel", "rootfs.ext4": "rootfs"} {
		require.NoError(t, os.WriteFile(filepath.Join(src, name), []byte(data), 0o644))
	}
	out := filepath.Join(t.TempDir(), "exported")
	logger := slog.New(slog.DiscardHandler)
	require.NoError(t, exportImage(context.Background(), logger, PullConfig{VMConfig: VMConfig{Image: src}, Dir: out}))
	got, err := os.ReadFile(filepath.Join(out, "rootfs.ext4"))
	require.NoError(t, err)
	assert.Equal(t, "rootfs", string(got))
}

func TestResultScanner(t *testing.T) {
	var out bytes.Buffer
	r := &resultScanner{w: &out}
	console := "[  3.1] systemd[1]: Started fc-runner.service\r\nok    docker run\r\nfc-runner: smoke test PA"
	_, err := r.Write([]byte(console))
	require.NoError(t, err)
	assert.Empty(t, r.get(), "the line isn't complete yet")
	_, err = r.Write([]byte("SS\r\n[  9.0] reboot: Restarting system\r\n"))
	require.NoError(t, err)
	assert.Equal(t, smokePassLine, r.get())
	assert.Contains(t, out.String(), "Restarting system")
}

func TestAgentNetworkCommands(t *testing.T) {
	var got []AgentNetworkConfig
	a := defaultActions()
	a.agentNetwork = func(_ context.Context, c AgentNetworkConfig) error { got = append(got, c); return nil }

	for _, args := range [][]string{
		{"agent", "network", "print"},
		{"agent", "network", "apply", "--config", "/tmp/agent.yaml"},
	} {
		cmd := newCommand(a)
		cmd.SetArgs(args)
		require.NoError(t, cmd.Execute())
	}
	require.Len(t, got, 2)
	assert.Equal(t, "/etc/fc-scaleset/agent.yaml", got[0].ConfigFile)
	assert.False(t, got[0].Apply)
	assert.Equal(t, "/tmp/agent.yaml", got[1].ConfigFile)
	assert.True(t, got[1].Apply)
}

func TestAgentCommand(t *testing.T) {
	var got AgentConfig
	a := defaultActions()
	a.agent = func(_ context.Context, c AgentConfig) error { got = c; return nil }
	cmd := newCommand(a)
	cmd.SetArgs([]string{"agent", "--config", "/tmp/agent.yaml", "--log-format", "json"})
	require.NoError(t, cmd.Execute())
	assert.Equal(t, "/tmp/agent.yaml", got.ConfigFile)
	assert.Equal(t, "json", got.LogFormat)
}

func TestFirecrackerReleasesComeFromVersionsEnv(t *testing.T) {
	releases := firecrackerReleases()
	require.Len(t, releases, 1)
	for version, sum := range releases {
		assert.Regexp(t, `^[0-9]+\.[0-9]+\.[0-9]+$`, version)
		assert.Regexp(t, `^[0-9a-f]{64}$`, sum)
	}
}
