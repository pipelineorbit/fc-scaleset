// Package controller is the controller: it runs every scale set, places
// runners on servers, and answers their agents. See
// docs/design/02-controller.md.
package controller

import (
	"bytes"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/pipelineorbit/fc-scaleset/internal/agentapi"
)

// DefaultConfigFile is where the controller reads its configuration.
const DefaultConfigFile = "/etc/fc-scaleset/controller.yaml"

const (
	maxConfigBytes = 1 << 20
	// maxCABytes bounds a github entry's caFile, which goes in each guest's
	// metadata next to the JIT config.
	maxCABytes = 16 << 10
	maxRunners = 10000
)

// Duration is a time.Duration that also accepts days: "30d".
type Duration time.Duration

// MarshalJSON writes a duration as Go writes it, "10m0s", for the
// database and the UI.
func (d Duration) MarshalJSON() ([]byte, error) {
	return json.Marshal(time.Duration(d).String())
}

func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return err
	}
	v, err := ParseDuration(s)
	if err != nil {
		return err
	}
	*d = Duration(v)
	return nil
}

func (d *Duration) UnmarshalYAML(n *yaml.Node) error {
	var s string
	if err := n.Decode(&s); err != nil {
		return err
	}
	v, err := ParseDuration(s)
	if err != nil {
		return fmt.Errorf("line %d: %w", n.Line, err)
	}
	*d = Duration(v)
	return nil
}

// errInvalidDuration doesn't quote the value: config errors never quote one
// that could be a misplaced secret.
var errInvalidDuration = errors.New(`invalid duration: a number and a unit, like "90s", "30m", "6h" or "7d"`)

// ParseDuration is time.ParseDuration with a "d" for days.
func ParseDuration(s string) (time.Duration, error) {
	if days, ok := strings.CutSuffix(s, "d"); ok {
		n, err := strconv.ParseInt(days, 10, 64)
		if err != nil || n < 0 || n > int64(math.MaxInt64/(24*time.Hour)) {
			return 0, errInvalidDuration
		}
		return time.Duration(n) * 24 * time.Hour, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil || d < 0 {
		return 0, errInvalidDuration
	}
	return d, nil
}

// Config is /etc/fc-scaleset/controller.yaml. It holds paths to secrets,
// never secrets.
type Config struct {
	Agents          AgentsConfig      `yaml:"agents"`
	Web             *WebConfig        `yaml:"web"`
	StateDir        string            `yaml:"stateDir"`
	Firecracker     FirecrackerConfig `yaml:"firecracker"`
	Scheduling      SchedulingConfig  `yaml:"scheduling"`
	ServerLostAfter Duration          `yaml:"serverLostAfter"`
	Retention       RetentionConfig   `yaml:"retention"`
	GitHub          []GitHubConfig    `yaml:"github"`
	Defaults        RunnerShape       `yaml:"defaults"`
	ScaleSets       []ScaleSetConfig  `yaml:"scaleSets"`
}

type AgentsConfig struct {
	Listen string `yaml:"listen"`
	// URL is what agents dial, written into join tokens.
	URL string `yaml:"url"`
	// CertFile and KeyFile, if set, are served instead of a certificate
	// from the controller's own CA.
	CertFile string `yaml:"certFile"`
	KeyFile  string `yaml:"keyFile"`
}

type WebConfig struct {
	Listen           string   `yaml:"listen"`
	PasswordFile     string   `yaml:"passwordFile"`
	MetricsTokenFile string   `yaml:"metricsTokenFile"`
	TrustedProxies   []string `yaml:"trustedProxies"`
	CertFile         string   `yaml:"certFile"`
	KeyFile          string   `yaml:"keyFile"`
}

type FirecrackerConfig struct {
	Version string `yaml:"version"`
}

type SchedulingConfig struct {
	// Strategy is spread (most free memory first) or pack.
	Strategy string `yaml:"strategy"`
}

type RetentionConfig struct {
	Runners      Duration `yaml:"runners"`
	ConsoleTails Duration `yaml:"consoleTails"`
	Jobs         Duration `yaml:"jobs"`
	Events       Duration `yaml:"events"`
	Samples      Duration `yaml:"samples"`
}

// GitHubConfig is one GitHub's credentials: a GitHub App's, or a token's.
type GitHubConfig struct {
	Name      string     `yaml:"name"`
	App       *AppConfig `yaml:"app"`
	TokenFile string     `yaml:"tokenFile"`
	// CAFile is PEM certificates to trust for this GitHub, when it's a
	// GitHub Enterprise Server with a certificate from a private CA.
	CAFile string `yaml:"caFile"`
}

type AppConfig struct {
	ClientID       string `yaml:"clientID"`
	InstallationID int64  `yaml:"installationID"`
	PrivateKeyFile string `yaml:"privateKeyFile"`
}

// RunnerShape is what each runner of a scale set gets, and how long it
// may live. Zero fields come from the defaults.
type RunnerShape struct {
	Image             string    `yaml:"image" json:"image,omitempty"`
	VCPUs             int       `yaml:"vcpus" json:"vcpus,omitempty"`
	MemoryMiB         int       `yaml:"memoryMiB" json:"memoryMiB,omitempty"`
	DiskGiB           int       `yaml:"diskGiB" json:"diskGiB,omitempty"`
	BootArgs          string    `yaml:"bootArgs" json:"bootArgs,omitempty"`
	IdleTimeout       *Duration `yaml:"idleTimeout" json:"idleTimeout,omitempty"`
	MaxRunnerLifetime *Duration `yaml:"maxRunnerLifetime" json:"maxRunnerLifetime,omitempty"`
}

type ScaleSetConfig struct {
	// Name is unique in this file, and the name on GitHub unless
	// ScaleSetName says otherwise.
	Name         string `yaml:"name" json:"name,omitempty"`
	ScaleSetName string `yaml:"scaleSetName" json:"scaleSetName,omitempty"`
	URL          string `yaml:"url" json:"url,omitempty"`
	GitHub       string `yaml:"github" json:"github,omitempty"`
	RunnerGroup  string `yaml:"runnerGroup" json:"runnerGroup,omitempty"`
	// Labels default to the name on GitHub.
	Labels       []string          `yaml:"labels" json:"labels,omitempty"`
	MinRunners   int               `yaml:"minRunners" json:"minRunners,omitempty"`
	MaxRunners   int               `yaml:"maxRunners" json:"maxRunners,omitempty"`
	ServerLabels map[string]string `yaml:"serverLabels" json:"serverLabels,omitempty"`
	RunnerShape  `yaml:",inline"`  // flattened in JSON too
}

// GitHubName is the scale set's name on GitHub.
func (s *ScaleSetConfig) GitHubName() string {
	if s.ScaleSetName != "" {
		return s.ScaleSetName
	}
	return s.Name
}

// DefaultConfig is the configuration before the file is read.
func DefaultConfig() Config {
	day := 24 * time.Hour
	idle, lifetime := Duration(10*time.Minute), Duration(6*time.Hour)
	return Config{
		Agents:          AgentsConfig{Listen: ":8443"},
		StateDir:        "/var/lib/fc-scaleset-controller",
		Scheduling:      SchedulingConfig{Strategy: "spread"},
		ServerLostAfter: Duration(5 * time.Minute),
		Retention: RetentionConfig{
			Runners: Duration(30 * day), ConsoleTails: Duration(7 * day), Jobs: Duration(30 * day),
			Events: Duration(14 * day), Samples: Duration(14 * day),
		},
		Defaults: RunnerShape{
			Image: "ghcr.io/pipelineorbit/fc-runner-images/ubuntu-24.04:latest",
			VCPUs: 2, MemoryMiB: 8192, DiskGiB: 40,
			IdleTimeout: &idle, MaxRunnerLifetime: &lifetime,
		},
	}
}

// LoadConfig reads and checks the controller's configuration.
func LoadConfig(path string, knownFirecracker map[string]string) (*Config, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("failed to read the controller's configuration: %w", err)
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxConfigBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxConfigBytes {
		return nil, fmt.Errorf("%s is larger than %d bytes", path, maxConfigBytes)
	}
	return ParseConfig(raw, knownFirecracker)
}

// CheckFiles makes the checks of the files a configuration names that the
// controller makes on its start and that need neither the database nor
// GitHub: the web UI's password hash, metrics token and certificate, the
// agent API's own certificate and key, and each scale set's GitHub
// credentials and CA, by making its client. LoadConfig checks only that they
// can be read.
func CheckFiles(cfg *Config) error {
	if _, err := prepareWeb(cfg.Web); err != nil {
		return err
	}
	if cfg.Agents.CertFile != "" {
		if _, err := (&certFiles{cert: cfg.Agents.CertFile, key: cfg.Agents.KeyFile}).get(); err != nil {
			return err
		}
	}
	githubs := map[string]GitHubConfig{}
	for _, g := range cfg.GitHub {
		githubs[g.Name] = g
	}
	for _, ss := range cfg.ScaleSets {
		// Making a client reads and parses the files but calls nothing.
		if _, _, err := newGitHubClient(githubs[ss.GitHub], ss.URL, "check", slog.New(slog.DiscardHandler)); err != nil {
			return fmt.Errorf("scale set %s: %w", ss.Name, err)
		}
	}
	return nil
}

// defaultWebListen keeps the UI on loopback unless asked otherwise.
const defaultWebListen = "127.0.0.1:8080"

// yamlValue is how yaml quotes a value in its errors.
var yamlValue = regexp.MustCompile("`[^`]*`")

// ParseConfig parses and checks a configuration. Unknown keys are errors,
// and every problem is listed at once. knownFirecracker is the releases
// agents of this build can install.
func ParseConfig(raw []byte, knownFirecracker map[string]string) (*Config, error) {
	c := DefaultConfig()
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(&c); err != nil && !errors.Is(err, io.EOF) {
		// yaml quotes the values it can't decode, which may be a secret
		// pasted into the wrong place.
		return nil, fmt.Errorf("failed to parse the controller's configuration: %s", yamlValue.ReplaceAllString(err.Error(), "a value"))
	}
	var more any
	if err := dec.Decode(&more); !errors.Is(err, io.EOF) {
		return nil, errors.New("the controller's configuration must be a single YAML document")
	}
	c.applyDefaults()
	if err := c.Validate(knownFirecracker); err != nil {
		return nil, err
	}
	return &c, nil
}

func (c *Config) applyDefaults() {
	if c.Web != nil && c.Web.Listen == "" {
		c.Web.Listen = defaultWebListen
	}
	for i := range c.ScaleSets {
		s := &c.ScaleSets[i]
		d := c.Defaults
		if s.Image == "" {
			s.Image = d.Image
		}
		if s.VCPUs == 0 {
			s.VCPUs = d.VCPUs
		}
		if s.MemoryMiB == 0 {
			s.MemoryMiB = d.MemoryMiB
		}
		if s.DiskGiB == 0 {
			s.DiskGiB = d.DiskGiB
		}
		if s.BootArgs == "" {
			s.BootArgs = d.BootArgs
		}
		if s.IdleTimeout == nil {
			s.IdleTimeout = d.IdleTimeout
		}
		if s.MaxRunnerLifetime == nil {
			s.MaxRunnerLifetime = d.MaxRunnerLifetime
		}
		if s.RunnerGroup == "" {
			s.RunnerGroup = "default"
		}
		if len(s.Labels) == 0 {
			s.Labels = []string{s.GitHubName()}
		}
	}
}

var (
	validName  = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	validLabel = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)
)

// Validate checks everything that can be checked before anything starts.
func (c *Config) Validate(knownFirecracker map[string]string) error {
	var problems []string
	add := func(format string, args ...any) {
		problems = append(problems, fmt.Sprintf(format, args...))
	}
	addErr := func(err error) {
		if err != nil {
			problems = append(problems, err.Error())
		}
	}

	if _, _, err := net.SplitHostPort(c.Agents.Listen); err != nil {
		add("agents.listen %q isn't host:port", c.Agents.Listen)
	}
	if _, err := agentapi.ParseControllerURL(c.Agents.URL); err != nil {
		add("agents.url: %v", err)
	}
	addErr(bothOrNeither("agents", c.Agents.CertFile, c.Agents.KeyFile))
	if c.Web != nil {
		host, _, err := net.SplitHostPort(c.Web.Listen)
		if err != nil {
			add("web.listen %q isn't host:port", c.Web.Listen)
		}
		addErr(bothOrNeither("web", c.Web.CertFile, c.Web.KeyFile))
		if ip := net.ParseIP(host); err == nil && c.Web.CertFile == "" && (ip == nil || !ip.IsLoopback()) && host != "localhost" {
			add("web.certFile and web.keyFile are required unless web.listen is a loopback address: the UI has a password")
		}
		if c.Web.PasswordFile == "" {
			add("web.passwordFile is required: the UI has a password")
		} else {
			addErr(secretFile("web.passwordFile", c.Web.PasswordFile))
		}
		if c.Web.MetricsTokenFile != "" {
			addErr(secretFile("web.metricsTokenFile", c.Web.MetricsTokenFile))
		}
		for _, p := range c.Web.TrustedProxies {
			if _, err := parsePrefixOrAddr(p); err != nil {
				add("web.trustedProxies %q isn't an address or prefix", p)
			}
		}
	}
	if !filepath.IsAbs(c.StateDir) {
		add("stateDir %q must be an absolute path", c.StateDir)
	}
	if c.Firecracker.Version == "" {
		add("firecracker.version is required: the release agents install")
	} else if _, ok := knownFirecracker[c.Firecracker.Version]; !ok {
		add("firecracker.version %s isn't a release this build knows the SHA-256 of", c.Firecracker.Version)
	}
	if s := c.Scheduling.Strategy; s != "spread" && s != "pack" {
		add("scheduling.strategy must be spread or pack, not %q", s)
	}
	if c.ServerLostAfter < Duration(time.Minute) {
		add("serverLostAfter must be at least 1m")
	}

	githubs := map[string]*GitHubConfig{}
	for i := range c.GitHub {
		g := &c.GitHub[i]
		if !validName.MatchString(g.Name) {
			add("github[%d]: name %q must be lowercase letters, digits and hyphens", i, g.Name)
		} else if githubs[g.Name] != nil {
			add("github[%d]: name %q is used twice", i, g.Name)
		}
		githubs[g.Name] = g
		switch {
		case (g.App == nil) == (g.TokenFile == ""):
			add("github %s: give app or tokenFile, one of them", g.Name)
		case g.App != nil:
			if g.App.ClientID == "" || g.App.InstallationID <= 0 {
				add("github %s: app needs clientID and installationID", g.Name)
			}
			addErr(secretFile("github "+g.Name+" app.privateKeyFile", g.App.PrivateKeyFile))
		default:
			addErr(secretFile("github "+g.Name+" tokenFile", g.TokenFile))
		}
		if g.CAFile != "" {
			addErr(checkCAFile("github "+g.Name+" caFile", g.CAFile))
		}
	}

	names := map[string]bool{}
	onGitHub := map[string]string{}
	hosts := map[string]string{}
	for i := range c.ScaleSets {
		s := &c.ScaleSets[i]
		where := "scale set " + s.Name
		if !validName.MatchString(s.Name) {
			add("scaleSets[%d]: name %q must be lowercase letters, digits and hyphens, at most 63", i, s.Name)
			where = fmt.Sprintf("scaleSets[%d]", i)
		} else if names[s.Name] {
			add("%s: the name is used twice", where)
		}
		names[s.Name] = true
		u, err := normalizeGitHubURL(s.URL)
		if err != nil {
			add("%s: url %v", where, err)
		} else {
			s.URL = u.String()
			key := strings.ToLower(u.Host + u.Path + "|" + s.RunnerGroup + "|" + s.GitHubName())
			if other, ok := onGitHub[key]; ok {
				add("%s: the same scale set on GitHub as %s", where, other)
			}
			onGitHub[key] = s.Name
			if other, ok := hosts[s.GitHub]; ok && other != u.Host {
				add("%s: github %s serves %s already, and credentials only work on the GitHub that issued them", where, s.GitHub, other)
			}
			hosts[s.GitHub] = u.Host
		}
		if githubs[s.GitHub] == nil {
			add("%s: github %q isn't a github entry", where, s.GitHub)
		}
		if s.MinRunners < 0 || s.MaxRunners < 1 || s.MaxRunners > maxRunners || s.MinRunners > s.MaxRunners {
			add("%s: needs 0 <= minRunners <= maxRunners, and 1 <= maxRunners <= %d", where, maxRunners)
		}
		if s.VCPUs < 1 || s.VCPUs > 32 || (s.VCPUs > 1 && s.VCPUs%2 != 0) {
			add("%s: vcpus must be 1 or an even number up to 32, not %d", where, s.VCPUs)
		}
		if s.MemoryMiB < 512 {
			add("%s: memoryMiB must be at least 512", where)
		}
		if s.DiskGiB < 4 || s.DiskGiB > 16384 {
			add("%s: diskGiB must be between 4 and 16384", where)
		}
		if s.Image == "" {
			add("%s: image is required", where)
		}
		for _, l := range s.Labels {
			if !validLabel.MatchString(l) {
				add("%s: label %q must be 1 to 64 letters, digits, dots, underscores and hyphens", where, l)
			}
		}
		for k, v := range s.ServerLabels {
			if !validLabel.MatchString(k) || !validLabel.MatchString(v) {
				add("%s: serverLabels %s=%s must be letters, digits, dots, underscores and hyphens", where, k, v)
			}
		}
	}
	if len(problems) > 0 {
		return errors.New("invalid controller configuration:\n  " + strings.Join(problems, "\n  "))
	}
	return nil
}

func bothOrNeither(what, cert, key string) error {
	if (cert == "") != (key == "") {
		return fmt.Errorf("%s.certFile and %s.keyFile: set both, or neither", what, what)
	}
	if cert == "" {
		return nil
	}
	if err := readable(what+".certFile", cert); err != nil {
		return err
	}
	return secretFile(what+".keyFile", key)
}

func readable(what, path string) error {
	if !filepath.IsAbs(path) {
		return fmt.Errorf("%s must be an absolute path to a file", what)
	}
	// A regular file only: opening a FIFO would block, and a device could
	// be read forever.
	info, err := os.Stat(path)
	if err != nil {
		return fileError(what, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s isn't a regular file", what)
	}
	f, err := os.Open(path)
	if err != nil {
		return fileError(what, err)
	}
	return f.Close()
}

// fileError describes a failure to use a file named in the configuration
// without its path: a secret pasted where the path belongs, even one that
// starts with a slash, never reaches the logs. The field names the file.
func fileError(what string, err error) error {
	var pe *os.PathError
	if errors.As(err, &pe) {
		return fmt.Errorf("%s: failed to %s it: %w", what, pe.Op, pe.Err)
	}
	return fmt.Errorf("%s: %w", what, err)
}

// normalizeGitHubURL checks a scale set's URL the way actions/scaleset
// parses it (config.go in v0.5.0): an organization, a repository or
// enterprises/<name>. It returns it with the host lowercased, the default
// port dropped, www.github.com as github.com and no trailing slash, so the
// same GitHub is always written the same way; actions/scaleset's check for
// GHE.com hosts is case-sensitive. Errors quote it only without its user
// and query, and not at all when it doesn't parse: either may hold a token.
func normalizeGitHubURL(raw string) (*url.URL, error) {
	const want = "must be https://<github>/<organization>, /<organization>/<repository> or /enterprises/<enterprise>, without a user, query or fragment"
	u, err := url.Parse(raw)
	if err != nil {
		return nil, errors.New(want)
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	ok := u.Scheme == "https" && u.Hostname() != "" && u.User == nil && u.RawQuery == "" && u.Fragment == "" && !u.ForceQuery &&
		(len(parts) == 1 || len(parts) == 2) && !slices.Contains(parts, "")
	if !ok {
		return nil, fmt.Errorf("%q %s", agentapi.SafeURL(u), want)
	}
	host := strings.ToLower(u.Hostname())
	if host == "www.github.com" {
		host = "github.com"
	}
	if port := u.Port(); port != "" && port != "443" {
		host = net.JoinHostPort(host, port)
	} else if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	return &url.URL{Scheme: "https", Host: host, Path: "/" + strings.Join(parts, "/")}, nil
}

// secretFile checks a file that holds a secret: readable by the
// controller, and by nobody but its owner (docs/design/08-security.md).
func secretFile(what, path string) error {
	if err := readable(what, path); err != nil {
		return err
	}
	info, err := os.Stat(path)
	if err != nil {
		return fileError(what, err)
	}
	if perm := info.Mode().Perm(); perm&0o077 != 0 {
		return fmt.Errorf("%s is mode %#o: a secret must be readable only by the controller's user (chmod 600)", what, perm)
	}
	return nil
}

// checkCAFile checks a caFile: PEM certificates and nothing else, small
// enough for a guest's metadata.
func checkCAFile(what, path string) error {
	if err := readable(what, path); err != nil {
		return err
	}
	f, err := os.Open(path)
	if err != nil {
		return fileError(what, err)
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxCABytes+1))
	if err != nil {
		return fileError(what, err)
	}
	if len(raw) > maxCABytes {
		return fmt.Errorf("%s is larger than %d bytes, too big for a guest's metadata", what, maxCABytes)
	}
	// pem.Decode skips text before a block, and a malformed block, so each
	// decode is given exactly one block and nothing else.
	rest := raw
	n := 0
	for {
		rest = bytes.TrimLeft(rest, " \t\r\n")
		if len(rest) == 0 {
			break
		}
		end := bytes.Index(rest, []byte("\n-----END "))
		if !bytes.HasPrefix(rest, []byte("-----BEGIN ")) || end < 0 {
			return fmt.Errorf("%s must hold PEM certificates and nothing else", what)
		}
		blockEnd := len(rest)
		if i := bytes.IndexByte(rest[end+1:], '\n'); i >= 0 {
			blockEnd = end + 1 + i + 1
		}
		// One BEGIN, at the start: otherwise Decode could skip an
		// unfinished outer block and return one nested in it.
		one := rest[:blockEnd]
		if bytes.Count(one, []byte("-----BEGIN ")) != 1 {
			return fmt.Errorf("%s has a malformed PEM block", what)
		}
		block, tail := pem.Decode(one)
		if block == nil || len(bytes.TrimSpace(tail)) > 0 {
			return fmt.Errorf("%s has a malformed PEM block", what)
		}
		rest = rest[blockEnd:]
		if block.Type != "CERTIFICATE" {
			return fmt.Errorf("%s holds a %s, not only certificates", what, block.Type)
		}
		// Headers can carry any text, and x509.CertPool skips a certificate
		// that has them.
		if len(block.Headers) != 0 {
			return fmt.Errorf("%s has a certificate with PEM headers", what)
		}
		if _, err := x509.ParseCertificate(block.Bytes); err != nil {
			return fmt.Errorf("%s: %w", what, err)
		}
		n++
	}
	if n == 0 {
		return fmt.Errorf("%s must hold PEM certificates and nothing else", what)
	}
	return nil
}

func parsePrefixOrAddr(s string) (*net.IPNet, error) {
	if !strings.Contains(s, "/") {
		ip := net.ParseIP(s)
		if ip == nil {
			return nil, fmt.Errorf("invalid address %q", s)
		}
		bits := 32
		if ip.To4() == nil {
			bits = 128
		}
		return &net.IPNet{IP: ip, Mask: net.CIDRMask(bits, bits)}, nil
	}
	_, n, err := net.ParseCIDR(s)
	return n, err
}
