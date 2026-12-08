package agentapi

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// Sanitize makes console output and errors safe to show: valid UTF-8, no
// terminal escape sequences, and no control characters but newlines and
// tabs. It keeps the last max bytes, the end being what explains a failure.
func Sanitize(s string, max int) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == 0x1b:
			i += escapeLength(s[i:])
			continue
		case r == utf8.RuneError && size == 1:
			b.WriteRune(utf8.RuneError)
		case r == '\n' || r == '\t':
			b.WriteRune(r)
		case r == '\r':
			// Console lines end in \r\n.
		case unicode.IsControl(r) || r == 0x9b:
			// 0x9b is the one-character form of ESC [.
		default:
			b.WriteRune(r)
		}
		i += size
	}
	out := b.String()
	if len(out) > max {
		out = out[len(out)-max:]
		// Don't start in the middle of a character.
		for len(out) > 0 && !utf8.RuneStart(out[0]) {
			out = out[1:]
		}
	}
	return out
}

// escapeLength is how many bytes the escape sequence at the start of s
// takes: CSI (ESC [ ... final byte), OSC (ESC ] ... BEL or ESC \), or ESC
// and one more character.
func escapeLength(s string) int {
	if len(s) < 2 {
		return len(s)
	}
	switch s[1] {
	case '[':
		for i := 2; i < len(s); i++ {
			if s[i] >= 0x40 && s[i] <= 0x7e {
				return i + 1
			}
		}
		return len(s)
	case ']', 'P', '_', '^':
		for i := 2; i < len(s); i++ {
			if s[i] == 0x07 {
				return i + 1
			}
			if s[i] == 0x1b && i+1 < len(s) && s[i+1] == '\\' {
				return i + 2
			}
		}
		return len(s)
	default:
		_, size := utf8.DecodeRuneInString(s[1:])
		return 1 + size
	}
}
