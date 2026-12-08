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

	"github.com/actions/scaleset"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func validConfig() Config {
	return Config{
		ScaleSetConfig: ScaleSetConfig{
			RegistrationURL: "https://github.com/acme",
			ScaleSetName:    "firecracker",
			Token:           "token",
		},
		VMConfig: VMConfig{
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
		},
		MaxRunners: 2,
	}
}

func TestConfigValidate(t *testing.T) {
	tests := []struct {
		name   string
		modify func(*Config)
		err    string
	}{
		{name: "valid", modify: func(*Config) {}},
		{name: "relative URL", modify: func(c *Config) { c.RegistrationURL = "github.com/acme" }, err: "registration URL"},
		{name: "no credentials", modify: func(c *Config) { c.Token = "" }, err: "GitHub App credentials"},
		{name: "odd vCPUs", modify: func(c *Config) { c.VCPUs = 3 }, err: "vcpus"},
		{name: "one vCPU", modify: func(c *Config) { c.VCPUs = 1 }},
		{name: "little memory", modify: func(c *Config) { c.MemoryMiB = 256 }, err: "memory-mib"},
		{name: "small disk", modify: func(c *Config) { c.DiskGiB = 2 }, err: "disk-gib"},
		{name: "relative state dir", modify: func(c *Config) { c.StateDir = "state" }, err: "absolute"},
		{name: "relative jailer", modify: func(c *Config) { c.JailerBin = "jailer" }, err: "jailer binary"},
		{name: "IPv6 subnet", modify: func(c *Config) { c.Subnet = "fd00::/64" }, err: "IPv4 prefix"},
		{name: "subnet too small", modify: func(c *Config) { c.Subnet = "172.16.0.0/29"; c.MaxRunners = 3 }, err: "room for 2"},
		{name: "bad tap prefix", modify: func(c *Config) { c.TapPrefix = "Tap_" }, err: "tap prefix"},
		{name: "three DNS servers", modify: func(c *Config) { c.DNS = []string{"1.1.1.1", "8.8.8.8", "9.9.9.9"} }, err: "DNS"},
		{name: "bad DNS server", modify: func(c *Config) { c.DNS = []string{"dns.example"} }, err: "not an IPv4 address"},
		{name: "min above max", modify: func(c *Config) { c.MinRunners = 3 }, err: "less than min-runners"},
		{name: "empty label", modify: func(c *Config) { c.Labels = []string{"a", " "} }, err: "label at index 1"},
		{name: "negative lifetime", modify: func(c *Config) { c.MaxRunnerLifetime = -time.Second }, err: "max-runner-lifetime"},
		{name: "bad log format", modify: func(c *Config) { c.LogFormat = "yaml" }, err: "log format"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := validConfig()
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

func TestPrivateKeyFile(t *testing.T) {
	path := t.TempDir() + "/app.pem"
	require.NoError(t, os.WriteFile(path, []byte("-----BEGIN RSA PRIVATE KEY-----\n"), 0o600))
	c := validConfig()
	c.Token = ""
	c.GitHubApp.ClientID = "Iv23abc"
	c.GitHubApp.InstallationID = 42
	c.PrivateKeyFile = path
	require.NoError(t, c.Validate())
	assert.Equal(t, "-----BEGIN RSA PRIVATE KEY-----\n", c.GitHubApp.PrivateKey)

	c = validConfig()
	c.GitHubApp.PrivateKey = "inline"
	c.PrivateKeyFile = path
	assert.ErrorContains(t, c.Validate(), "not both")

	c = validConfig()
	c.PrivateKeyFile = path + ".missing"
	assert.ErrorContains(t, c.Validate(), "private key")
}

func TestBuildLabels(t *testing.T) {
	c := validConfig()
	assert.Equal(t, "firecracker", c.BuildLabels()[0].Name)
	c.Labels = []string{" linux ", "fc"}
	labels := c.BuildLabels()
	assert.Equal(t, []string{"linux", "fc"}, []string{labels[0].Name, labels[1].Name})
}

func TestLabelsDiffer(t *testing.T) {
	labels := func(names ...string) []scaleset.Label {
		out := make([]scaleset.Label, len(names))
		for i, n := range names {
			out[i] = scaleset.Label{Name: n, Type: "system"}
		}
		return out
	}
	assert.False(t, labelsDiffer(labels("linux", "fc"), []scaleset.Label{{Name: "fc"}, {Name: "linux"}}), "same labels in another order")
	assert.True(t, labelsDiffer(labels("linux", "fc"), []scaleset.Label{{Name: "fc"}}))
	assert.True(t, labelsDiffer(labels("fc"), []scaleset.Label{{Name: "fc"}, {Name: "x64"}}))
}

func TestRootCommandFlags(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "from-env")
	var got Config
	a := defaultActions()
	a.run = func(_ context.Context, c Config) error {
		got = c
		return nil
	}
	cmd := newCommand(a)
	cmd.SetArgs([]string{
		"--url", "https://github.com/acme", "--name", "fc",
		"--max-runners", "4", "--min-runners", "1",
		"--image", "/srv/images/ubuntu-26.04",
		"--vcpus", "4", "--memory-mib", "16384", "--disk-gib", "80",
		"--dns", "185.12.64.1,185.12.64.2",
		"--idle-timeout", "0",
	})
	require.NoError(t, cmd.Execute())

	assert.Equal(t, "from-env", got.Token)
	assert.Equal(t, 4, got.MaxRunners)
	assert.Equal(t, 1, got.MinRunners)
	assert.Equal(t, "/srv/images/ubuntu-26.04", got.Image)
	assert.Equal(t, 4, got.VCPUs)
	assert.Equal(t, 16384, got.MemoryMiB)
	assert.Equal(t, int64(80)<<30, got.DiskBytes())
	assert.Equal(t, []string{"185.12.64.1", "185.12.64.2"}, got.DNS)
	assert.Equal(t, time.Duration(0), got.IdleTimeout)
	assert.Equal(t, 6*time.Hour, got.MaxRunnerLifetime)
	assert.Equal(t, defaultStateDir, got.StateDir)
}

func TestTokenFlagWinsOverEnvironment(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "from-env")
	var got DeleteConfig
	a := defaultActions()
	a.delete = func(_ context.Context, c DeleteConfig) error {
		got = c
		return nil
	}
	cmd := newCommand(a)
	cmd.SetArgs([]string{"delete", "--url", "https://github.com/acme", "--name", "fc", "--token", "from-flag"})
	require.NoError(t, cmd.Execute())
	assert.Equal(t, "from-flag", got.Token)
}

func TestInvalidConfigurationFailsBeforeRunning(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "x")
	a := defaultActions()
	a.run = func(context.Context, Config) error {
		t.Fatal("run must not be called")
		return nil
	}
	cmd := newCommand(a)
	cmd.SetArgs([]string{"--url", "https://github.com/acme", "--name", "fc", "--vcpus", "3"})
	assert.ErrorContains(t, cmd.Execute(), "invalid configuration: vcpus")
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
