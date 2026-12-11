package main

import (
	"os"
	"regexp"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/pipelineorbit/fc-scaleset/internal/agent"
)

func TestVersionsEnvPinsFirecracker(t *testing.T) {
	version := regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)
	sha256 := regexp.MustCompile(`^[0-9a-f]{64}$`)
	vars := versions()
	assert.Regexp(t, version, vars["FIRECRACKER_VERSION"])
	assert.Regexp(t, sha256, vars["FIRECRACKER_SHA256"])
	if prev := vars["FIRECRACKER_PREVIOUS_VERSION"]; prev != "" {
		assert.Regexp(t, version, prev)
		assert.Regexp(t, sha256, vars["FIRECRACKER_PREVIOUS_SHA256"])
		assert.NotEqual(t, vars["FIRECRACKER_VERSION"], prev)
	} else {
		assert.Empty(t, vars["FIRECRACKER_PREVIOUS_SHA256"], "a hash without its version")
	}
	assert.Len(t, firecrackerReleases(), map[bool]int{true: 2, false: 1}[vars["FIRECRACKER_PREVIOUS_VERSION"] != ""])
}

func TestFirecrackerReleasesIncludeThePreviousOne(t *testing.T) {
	saved := versionsEnv
	t.Cleanup(func() { versionsEnv = saved })
	versionsEnv = "FIRECRACKER_VERSION=1.19.0\nFIRECRACKER_SHA256=bbbb\n" +
		"# a comment\nFIRECRACKER_PREVIOUS_VERSION=1.18.0\nFIRECRACKER_PREVIOUS_SHA256=aaaa\n"
	assert.Equal(t, agent.Releases{"1.19.0": "bbbb", "1.18.0": "aaaa"}, firecrackerReleases())

	versionsEnv = "FIRECRACKER_VERSION=1.19.0\nFIRECRACKER_SHA256=bbbb\nFIRECRACKER_PREVIOUS_VERSION=\nFIRECRACKER_PREVIOUS_SHA256=\n"
	assert.Equal(t, agent.Releases{"1.19.0": "bbbb"}, firecrackerReleases())
}

// TestCosignIsPinnedEverywhere keeps the cosign release that checks
// releases the same in versions.env, get.sh and the docs that show it.
func TestCosignIsPinnedEverywhere(t *testing.T) {
	vars := versions()
	version, sum := vars["COSIGN_VERSION"], vars["COSIGN_SHA256"]
	assert.Regexp(t, `^[0-9]+\.[0-9]+\.[0-9]+$`, version)
	assert.Regexp(t, `^[0-9a-f]{64}$`, sum)
	for file, want := range map[string][]string{
		"host/get.sh":           {"\ncosign_version=" + version + "\n", "\ncosign_sha256=" + sum + "\n"},
		"docs/guide/install.md": {"\nCOSIGN_VERSION=" + version + "\n", "\nCOSIGN_SHA256=" + sum + "\n"},
	} {
		raw, err := os.ReadFile(file)
		require.NoError(t, err)
		for _, w := range want {
			assert.Contains(t, string(raw), w, "%s must pin the cosign that versions.env pins", file)
		}
	}
}
