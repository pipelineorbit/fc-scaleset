package agentapi

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
)

func TestSanitize(t *testing.T) {
	for in, want := range map[string]string{
		"plain\ttext\r\nnext line\n":               "plain\ttext\nnext line\n",
		"\x1b[1;31mred\x1b[0m":                     "red",
		"\x1b]0;title\x07after":                    "after",
		"\x1b]8;;http://x\x1b\\link\x1b]8;;\x1b\\": "link",
		"nul\x00bell\x07back\x08":                  "nulbellback",
		"bad \xff utf8":                            "bad \uFFFD utf8",
		"c1 \u009b31m csi":                         "c1 31m csi",
		"runner: ✓ listening":                      "runner: ✓ listening",
		"cut \x1b[":                                "cut ",
	} {
		assert.Equal(t, want, Sanitize(in, 1<<10), "%q", in)
	}
}

func TestSanitizeKeepsTheEnd(t *testing.T) {
	out := Sanitize(strings.Repeat("a", 100)+"the end", 10)
	assert.Equal(t, "aaathe end", out)

	out = Sanitize("ééééé", 5)
	assert.True(t, utf8.ValidString(out))
	assert.LessOrEqual(t, len(out), 5)
	assert.Equal(t, "éé", out)
}
