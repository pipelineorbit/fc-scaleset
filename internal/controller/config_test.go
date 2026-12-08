package controller

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/pipelineorbit/fc-scaleset/internal/pki"
)

var known = map[string]string{"1.18.0": strings.Repeat("a", 64)}

// files writes the secret files a configuration names, and returns their
// directory.
func files(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, name := range []string{"acme.pem", "ghes.token"} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte("fake"), 0o600))
	}
	ca, err := pki.NewCA("ghes test CA", time.Now(), time.Hour)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "ghes-ca.pem"), ca.CertPEM(), 0o644))
	return dir
}

func config(dir string) string {
	return strings.ReplaceAll(`
agents:
  url: https://ctl.example.com:8443
firecracker:
  version: 1.18.0
github:
  - name: acme
    app: {clientID: Iv23fake, installationID: 42, privateKeyFile: DIR/acme.pem}
  - name: ghes
    tokenFile: DIR/ghes.token
    caFile: DIR/ghes-ca.pem
defaults:
  diskGiB: 30
scaleSets:
  - name: firecracker
    url: https://github.com/acme
    github: acme
    maxRunners: 20
    vcpus: 4
    memoryMiB: 16384
  - name: fc-ubuntu-26-04
    url: https://github.com/acme/app
    github: acme
    labels: [fc-ubuntu-26-04, firecracker]
    minRunners: 1
    maxRunners: 4
    idleTimeout: 30m
    serverLabels: {pool: large}
  - name: ghes-runners
    url: https://ghes.example.com/acme
    github: ghes
    maxRunners: 2
`, "DIR", dir)
}

func TestControllerConfig(t *testing.T) {
	c, err := ParseConfig([]byte(config(files(t))), known)
	require.NoError(t, err)
	assert.Equal(t, ":8443", c.Agents.Listen)
	assert.Equal(t, Duration(30*24*time.Hour), c.Retention.Runners)
	first, second := c.ScaleSets[0], c.ScaleSets[1]
	assert.Equal(t, []string{"firecracker"}, first.Labels, "the name on GitHub by default")
	assert.Equal(t, "default", first.RunnerGroup)
	assert.Equal(t, 30, first.DiskGiB, "from the defaults")
	assert.Equal(t, 4, first.VCPUs)
	assert.Equal(t, "ghcr.io/pipelineorbit/fc-runner-images/ubuntu-24.04:latest", first.Image)
	assert.Equal(t, Duration(10*time.Minute), *first.IdleTimeout)
	assert.Equal(t, Duration(30*time.Minute), *second.IdleTimeout)
	assert.Equal(t, Duration(6*time.Hour), *second.MaxRunnerLifetime)
	assert.Equal(t, map[string]string{"pool": "large"}, second.ServerLabels)
}

func TestControllerConfigErrors(t *testing.T) {
	dir := files(t)
	base := config(dir)
	for name, tc := range map[string]struct{ change, want string }{
		"an unknown key":             {"extra: 1\n", "field extra not found"},
		"a second document":          {"---\nstateDir: /x\n", "single YAML document"},
		"an unknown Firecracker":     {strings.Replace(base, "1.18.0", "1.99.0", 1), "isn't a release this build knows"},
		"a web UI on all interfaces": {base + "web: {listen: ':8080', passwordFile: " + dir + "/acme.pem}\n", "required unless web.listen is a loopback"},
		"a web UI without password":  {base + "web: {listen: '127.0.0.1:8080'}\n", "web.passwordFile is required"},
		"a missing key file":         {strings.Replace(base, dir+"/acme.pem", dir+"/missing.pem", 1), "no such file"},
		"a caFile with a key":        {"", "not only certificates"},
		"an unknown github":          {strings.Replace(base, "github: ghes\n    maxRunners", "github: nope\n    maxRunners", 1), `github "nope" isn't a github entry`},
		"min over max":               {strings.Replace(base, "minRunners: 1", "minRunners: 9", 1), "minRunners <= maxRunners"},
		"odd vCPUs":                  {strings.Replace(base, "vcpus: 4", "vcpus: 3", 1), "vcpus must be 1 or an even number"},
		"a name used twice":          {strings.Replace(base, "fc-ubuntu-26-04\n    url", "firecracker\n    url", 1), "the name is used twice"},
		"one github on two hosts":    {strings.Replace(base, "https://github.com/acme/app", "https://acme.ghe.com/acme", 1), "credentials only work on the GitHub that issued them"},
		"the same scale set twice":   {strings.Replace(base, "name: fc-ubuntu-26-04\n    url: https://github.com/acme/app", "name: dup\n    scaleSetName: firecracker\n    url: https://github.com/acme", 1), "the same scale set on GitHub as firecracker"},
		"a bad duration":             {strings.Replace(base, "idleTimeout: 30m", "idleTimeout: soon", 1), "line 27: invalid duration"},
	} {
		t.Run(name, func(t *testing.T) {
			raw := tc.change
			if name == "a caFile with a key" {
				require.NoError(t, os.WriteFile(filepath.Join(dir, "bad-ca.pem"), []byte("-----BEGIN PRIVATE KEY-----\nAAAA\n-----END PRIVATE KEY-----\n"), 0o644))
				raw = strings.Replace(base, dir+"/ghes-ca.pem", dir+"/bad-ca.pem", 1)
			} else if !strings.Contains(raw, "agents:") {
				raw = base + raw
			}
			_, err := ParseConfig([]byte(raw), known)
			assert.ErrorContains(t, err, tc.want)
		})
	}
}

func TestParseDuration(t *testing.T) {
	for in, want := range map[string]time.Duration{"30d": 30 * 24 * time.Hour, "90m": 90 * time.Minute, "0s": 0} {
		got, err := ParseDuration(in)
		require.NoError(t, err)
		assert.Equal(t, want, got, in)
	}
	for _, bad := range []string{"", "-1d", "xd", "-5m"} {
		_, err := ParseDuration(bad)
		assert.Error(t, err, bad)
	}
}

func TestParseDurationRefusesOverflow(t *testing.T) {
	if _, err := ParseDuration("106752d"); err == nil {
		t.Error("106752d overflows time.Duration but was accepted")
	}
	if d, err := ParseDuration("106751d"); err != nil || d <= 0 {
		t.Errorf("106751d: %v, %v", d, err)
	}
}

func TestCAFileHoldsOnlyCertificates(t *testing.T) {
	ca, err := pki.NewCA("test CA", time.Now(), time.Hour)
	require.NoError(t, err)
	cert := string(ca.CertPEM())
	dir := t.TempDir()
	for name, tc := range map[string]struct {
		content string
		ok      bool
	}{
		"one certificate":                          {cert, true},
		"two, with blank lines":                    {"\n" + cert + "\n\n" + cert + "\n", true},
		"text before a certificate":                {"secret=hunter2\n" + cert, false},
		"a malformed block first":                  {"-----BEGIN CERTIFICATE-----\n!!!\n-----END CERTIFICATE-----\n" + cert, false},
		"text after the certificate":               {cert + "secret=hunter2\n", false},
		"a certificate inside an unfinished block": {"-----BEGIN PRIVATE KEY-----\nsecret\n" + cert, false},
		"a certificate with headers":               {strings.Replace(cert, "-----\n", "-----\nNote: secret=hunter2\n\n", 1), false},
		"nothing":                                  {"\n", false},
	} {
		path := filepath.Join(dir, strings.ReplaceAll(name, " ", "-"))
		require.NoError(t, os.WriteFile(path, []byte(tc.content), 0o644))
		err := checkCAFile("caFile", path)
		if tc.ok {
			assert.NoError(t, err, name)
		} else {
			assert.Error(t, err, name)
		}
	}
}

func TestCAFileMustBeARegularFile(t *testing.T) {
	fifo := filepath.Join(t.TempDir(), "ca.pem")
	require.NoError(t, syscall.Mkfifo(fifo, 0o600))
	done := make(chan error, 1)
	go func() { done <- checkCAFile("caFile", fifo) }()
	select {
	case err := <-done:
		assert.ErrorContains(t, err, "isn't a regular file")
	case <-time.After(5 * time.Second):
		t.Fatal("checking a FIFO blocked")
	}
}

func TestSecretFilesMustBePrivate(t *testing.T) {
	dir := files(t)
	base := config(dir)
	shared := filepath.Join(dir, "shared")
	require.NoError(t, os.WriteFile(shared, []byte("fake"), 0o600))
	require.NoError(t, os.Chmod(shared, 0o640))
	for name, raw := range map[string]string{
		"an App key":       strings.Replace(base, dir+"/acme.pem", shared, 1),
		"a token file":     strings.Replace(base, dir+"/ghes.token", shared, 1),
		"a UI password":    base + "web: {listen: '127.0.0.1:8080', passwordFile: " + shared + "}\n",
		"a metrics token":  base + "web: {listen: '127.0.0.1:8080', passwordFile: " + dir + "/acme.pem, metricsTokenFile: " + shared + "}\n",
		"an agent TLS key": strings.Replace(base, "url: https://ctl.example.com:8443", "url: https://ctl.example.com:8443\n  certFile: "+dir+"/ghes-ca.pem\n  keyFile: "+shared, 1),
	} {
		_, err := ParseConfig([]byte(raw), known)
		assert.ErrorContains(t, err, "readable only by the controller's user", name)
	}
}

func TestConfigErrorsDontQuoteSecrets(t *testing.T) {
	const secret = "ghp_notarealtoken0123456789"
	// base64 can start with a slash, and then looks like an absolute path.
	const slashed = "/u9Zx+notarealtoken0123456789=="
	base := config(files(t))
	for name, raw := range map[string]string{
		"a token in place of its file":  strings.Replace(base, "tokenFile: ", "tokenFile: "+secret+" #", 1),
		"a token where a number goes":   strings.Replace(base, "installationID: 42", "installationID: "+secret, 1),
		"a token where a duration goes": strings.Replace(base, "idleTimeout: 30m", "idleTimeout: "+secret, 1),
		"a slashed token as a file":     strings.Replace(base, "tokenFile: ", "tokenFile: "+slashed+" #", 1),
		"a token in a URL":              strings.Replace(base, "url: https://github.com/acme\n", "url: https://x:"+secret+"@github.com\n", 1),
		"a token in a URL with a path":  strings.Replace(base, "url: https://github.com/acme\n", "url: https://x:"+secret+"@github.com/acme\n", 1),
		"a token in a URL's query":      strings.Replace(base, "url: https://github.com/acme\n", "url: https://github.com/acme?token="+secret+"\n", 1),
		"a URL that doesn't parse":      strings.Replace(base, "url: https://github.com/acme\n", "url: \"https://x:"+secret+"@github.com/%zz\"\n", 1),
		"a slashed metrics token":       base + "web: {listen: '127.0.0.1:8080', passwordFile: " + slashed + ", metricsTokenFile: " + slashed + "}\n",
	} {
		_, err := ParseConfig([]byte(raw), known)
		require.Error(t, err, name)
		// yaml quotes the first 7 characters of a long value.
		assert.NotContains(t, err.Error(), secret[:7], name)
		assert.NotContains(t, err.Error(), "notarealtoken", name)
	}
}

func TestScaleSetURLs(t *testing.T) {
	for in, want := range map[string]string{
		"https://github.com/acme":                "https://github.com/acme",
		"https://github.com/acme/app/":           "https://github.com/acme/app",
		"https://github.com/enterprises/acme":    "https://github.com/enterprises/acme",
		"https://WWW.GitHub.com:443/acme":        "https://github.com/acme",
		"https://ACME.GHE.COM/org":               "https://acme.ghe.com/org",
		"https://ghes.example.com:8443/org/repo": "https://ghes.example.com:8443/org/repo",
	} {
		u, err := normalizeGitHubURL(in)
		if assert.NoError(t, err, in) {
			assert.Equal(t, want, u.String(), in)
		}
	}
	for _, bad := range []string{
		"https://github.com",
		"https://github.com/a/b/c",
		"https://github.com/acme//app",
		"http://github.com/acme",
		"https:///acme",
		"https://github.com/acme?",
	} {
		_, err := normalizeGitHubURL(bad)
		assert.Error(t, err, bad)
	}
}

func TestEquivalentURLsAreTheSameGitHub(t *testing.T) {
	dir := files(t)
	base := config(dir)
	// The same organization written two ways is the same scale set on
	// GitHub...
	raw := strings.Replace(base, "url: https://github.com/acme/app", "url: https://WWW.GitHub.com:443/acme/", 1)
	raw = strings.Replace(raw, "name: fc-ubuntu-26-04\n", "name: fc-ubuntu-26-04\n    scaleSetName: firecracker\n", 1)
	_, err := ParseConfig([]byte(raw), known)
	assert.ErrorContains(t, err, "the same scale set on GitHub as firecracker")

	// ...and the same GitHub for one github entry's credentials.
	raw = strings.Replace(base, "url: https://github.com/acme/app", "url: https://www.github.com/acme/app", 1)
	c, err := ParseConfig([]byte(raw), known)
	require.NoError(t, err)
	assert.Equal(t, "https://github.com/acme/app", c.ScaleSets[1].URL, "stored normalized")
}

func TestWebListensOnLoopbackByDefault(t *testing.T) {
	dir := files(t)
	c, err := ParseConfig([]byte(config(dir)+"web: {passwordFile: "+dir+"/acme.pem}\n"), known)
	require.NoError(t, err)
	assert.Equal(t, "127.0.0.1:8080", c.Web.Listen)
}

func TestScaleSetConfigRoundTripsThroughJSON(t *testing.T) {
	c, err := ParseConfig([]byte(config(files(t))), known)
	require.NoError(t, err)
	raw, err := json.Marshal(c.ScaleSets[1])
	require.NoError(t, err)
	assert.Contains(t, string(raw), `"idleTimeout":"30m0s"`)
	assert.Contains(t, string(raw), `"serverLabels":{"pool":"large"}`)
	var back ScaleSetConfig
	require.NoError(t, json.Unmarshal(raw, &back))
	assert.Equal(t, c.ScaleSets[1], back)
}
