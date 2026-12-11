package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const minimal = "controller: https://ctl.example.com:8443\nname: fsn1-04\n"

func TestConfigDefaults(t *testing.T) {
	c, err := ParseConfig([]byte(minimal))
	require.NoError(t, err)
	want := DefaultConfig()
	want.Controller = "https://ctl.example.com:8443"
	want.Name = "fsn1-04"
	assert.Equal(t, &want, c)
	assert.True(t, c.Network.BlockController)
	allow, err := c.Allow()
	require.NoError(t, err)
	assert.Empty(t, allow)
}

func TestConfigNameDefaultsToTheHostName(t *testing.T) {
	host, err := os.Hostname()
	require.NoError(t, err)
	c, err := ParseConfig([]byte("controller: https://ctl:8443\n"))
	if agentapiNameOK(strings.ToLower(host)) {
		require.NoError(t, err)
		assert.Equal(t, strings.ToLower(host), c.Name)
	} else {
		assert.ErrorContains(t, err, "server name")
	}
}

func agentapiNameOK(name string) bool {
	c := DefaultConfig()
	c.Controller, c.Name = "https://ctl:8443", name
	return c.Validate() == nil
}

func TestConfigFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agent.yaml")
	require.NoError(t, os.WriteFile(path, []byte(minimal+`
network:
  dns: [10.0.0.2]
  allow: [10.20.0.15:443, 10.30.0.0/24, 192.168.1.0/24:8443]
  blockController: false
firecracker:
  firecrackerBin: /opt/fc/firecracker
  jailerBin: /opt/fc/jailer
`), 0o600))
	c, err := LoadConfig(path)
	require.NoError(t, err)
	assert.False(t, c.Network.BlockController)
	allow, err := c.Allow()
	require.NoError(t, err)
	var got []string
	for _, e := range allow {
		got = append(got, e.String())
	}
	assert.Equal(t, []string{"10.20.0.15:443", "10.30.0.0/24", "192.168.1.0/24:8443"}, got)
	dns, err := c.DNS()
	require.NoError(t, err)
	assert.Equal(t, "10.0.0.2", dns[0].String(), "a private resolver is allowed; the rules open it on port 53 only")

	require.NoError(t, os.WriteFile(path, []byte(strings.Repeat("#", maxConfigBytes+1)), 0o600))
	_, err = LoadConfig(path)
	assert.ErrorContains(t, err, "larger than")
}

func TestConfigErrors(t *testing.T) {
	cases := map[string]string{
		"labels: {pool: a}":                      "field labels not found",
		"stateDir: var/lib":                      "stateDir",
		"caFile: ca.pem":                         "caFile",
		"firecracker: {firecrackerBin: /bin/fc}": "or neither",
		"firecracker: {firecrackerBin: /opt/firecracker-v1.18.0, jailerBin: /opt/jailer}": "must be named firecracker",
		"network: {subnet: 8.8.0.0/16}":                           "inside a private range",
		"network: {subnet: 172.16.0.0/31}":                        "/30 or larger",
		"network: {subnet: 10.0.0.0/8}":                           "jailUIDBase",
		"network: {tapPrefix: 'a b'}":                             "tap",
		"network: {uplink: 'eth0/x'}":                             "interface name",
		"network: {dns: []}":                                      "one or two",
		"network: {dns: [127.0.0.53]}":                            "127.0.0.0/8",
		"network: {dns: ['::1']}":                                 "IPv4",
		"network: {allow: [169.254.169.254]}":                     "169.254.0.0/16",
		"network: {allow: [172.16.5.0/24]}":                       "172.16.0.0/16",
		"network: {allow: [10.0.0.0/0]}":                          "overlaps",
		"network: {allow: ['10.0.0.1:25']}":                       "port 25",
		"network: {allow: ['10.0.0.1:0']}":                        "optional port",
		"network: {allow: ['10.0.0.1:x']}":                        "optional port",
		"network: {allow: [example.com]}":                         "optional port",
		"network: {controllerHosts: ['ctl.example.com:8443']}":    "without a scheme or port",
		"network: {controllerHosts: ['https://ctl.example.com']}": "without a scheme or port",
		"network: {controllerHosts: ['']}":                        "without a scheme or port",
		"jailUIDBase: 50000":                                      "jailUIDBase",
		"jailUIDBase: 9223372036854775807":                        "jailUIDBase",
		"reserved: {memoryMiB: -1}":                               "negative",
		"cpuOvercommit: 0":                                        "cpuOvercommit",
		"diskOvercommit: .nan":                                    "diskOvercommit",
		"maxMicroVMs: -1":                                         "maxMicroVMs",
		"maxParallelLaunches: 0":                                  "maxParallelLaunches",
	}
	for extra, want := range cases {
		_, err := ParseConfig([]byte(minimal + extra + "\n"))
		assert.ErrorContains(t, err, want, extra)
	}

	_, err := ParseConfig([]byte(minimal + "---\nnetwork: {allow: [10.0.0.1]}\n"))
	assert.ErrorContains(t, err, "single YAML document")

	_, err = ParseConfig([]byte(minimal + "name: other\n"))
	assert.ErrorContains(t, err, `"name" already defined`)

	_, err = ParseConfig([]byte("name: Bad Name\ncontroller: http://x\n"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "server name")
	assert.Contains(t, err.Error(), "https://", "every problem is listed at once")
}
