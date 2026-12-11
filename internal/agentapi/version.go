package agentapi

import (
	"fmt"
	"regexp"
	"strconv"
)

// release matches a release tag such as v0.2.1 or v0.3.0-rc.1, the version a
// release build reports.
var release = regexp.MustCompile(`^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-[0-9A-Za-z.-]+)?$`)

func majorMinor(v string) (major, minor int, ok bool) {
	m := release.FindStringSubmatch(v)
	if m == nil {
		return 0, 0, false
	}
	// The pattern bounds them to digits; only overflow can fail.
	major, err1 := strconv.Atoi(m[1])
	minor, err2 := strconv.Atoi(m[2])
	return major, minor, err1 == nil && err2 == nil
}

// SupportedAgent reports whether a controller of version controller supports
// an agent of version agent: its own minor version or the one before, in the
// same major version. Builds that aren't releases, such as dev or a commit,
// are supported either way. When it isn't, the error says what is.
func SupportedAgent(controller, agent string) error {
	cMajor, cMinor, ok := majorMinor(controller)
	if !ok {
		return nil
	}
	aMajor, aMinor, ok := majorMinor(agent)
	if !ok {
		return nil
	}
	if aMajor == cMajor && (aMinor == cMinor || aMinor == cMinor-1) {
		return nil
	}
	supported := fmt.Sprintf("v%d.%d", cMajor, cMinor)
	if cMinor > 0 {
		supported = fmt.Sprintf("v%d.%d and v%d.%d", cMajor, cMinor-1, cMajor, cMinor)
	}
	upgrade := "upgrade this agent"
	if aMajor > cMajor || (aMajor == cMajor && aMinor > cMinor) {
		upgrade = "upgrade the controller first"
	}
	return fmt.Errorf("controller %s supports agents %s, not %s: %s", controller, supported, agent, upgrade)
}
