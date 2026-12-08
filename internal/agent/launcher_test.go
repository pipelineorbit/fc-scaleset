package agent

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestLineScanner(t *testing.T) {
	found := func(console ...string) bool {
		s := &lineScanner{line: []byte(ListeningLine), found: make(chan struct{})}
		for _, c := range console {
			n, err := s.Write([]byte(c))
			assert.NoError(t, err)
			assert.Equal(t, len(c), n)
		}
		select {
		case <-s.found:
			return true
		default:
			return false
		}
	}
	assert.True(t, found("[  3.1] systemd[1]: Started fc-runner.service\r\nfc-runner: liste", "ning\r\nmore\r\n"))
	assert.True(t, found("[ 12.3] fc-runner: listening\r\n"), "after a prefix")
	assert.False(t, found("fc-runner: listening"), "the line isn't complete yet")
	assert.False(t, found("fc-runner: listening for jobs soon\r\n"))
	assert.False(t, found(strings.Repeat("x", 8<<10)+"fc-runner: listening\r\n"), "an endless line is cut, not kept")
	assert.True(t, found("fc-runner: listening\r\nfc-runner: listening\r\n"), "seen once")
}
