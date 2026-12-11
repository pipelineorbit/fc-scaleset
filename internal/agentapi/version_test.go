package agentapi

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestSupportedAgent(t *testing.T) {
	for _, tc := range []struct {
		controller, agent string
		want              string
	}{
		{"v0.3.1", "v0.3.0", ""},
		{"v0.3.1", "v0.3.4", ""},
		{"v0.3.0", "v0.2.9", ""},
		{"v0.3.0-rc.1", "v0.2.0", ""},
		{"v0.3.0", "v0.1.5", "supports agents v0.2 and v0.3, not v0.1.5: upgrade this agent"},
		{"v0.3.0", "v0.4.0", "upgrade the controller first"},
		{"v1.0.0", "v0.9.0", "supports agents v1.0, not v0.9.0"},
		{"v1.2.0", "v2.2.0", "upgrade the controller first"},
		{"dev", "v0.1.0", ""},
		{"v0.3.0", "dev", ""},
		{"v0.3.0", "4f6f91a2c1d0", ""},
		{"v0.3.0", "v0.03.0", ""},
		{"v0.3.0", "", ""},
	} {
		err := SupportedAgent(tc.controller, tc.agent)
		if tc.want == "" {
			assert.NoError(t, err, "%s with %s", tc.controller, tc.agent)
		} else {
			assert.ErrorContains(t, err, tc.want, "%s with %s", tc.controller, tc.agent)
		}
	}
}
