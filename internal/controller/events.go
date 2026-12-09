package controller

import (
	"context"
	"crypto/rand"
	"time"

	"github.com/pipelineorbit/fc-scaleset/internal/agentapi"
	"github.com/pipelineorbit/fc-scaleset/internal/store/db"
)

// crockford is the ULID alphabet: Crockford's base32, which sorts as its
// values do.
const crockford = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

// newEventID is a ULID: 48 bits of milliseconds then 80 random bits, in
// 26 characters, so IDs sort by time.
func newEventID(now time.Time) string {
	var b [16]byte
	ms := uint64(now.UnixMilli())
	for i := 5; i >= 0; i-- {
		b[i] = byte(ms)
		ms >>= 8
	}
	rand.Read(b[6:])
	// 128 bits as 26 base32 digits: two zero bits in front make 130, so
	// the first digit carries the top 3 bits.
	out := make([]byte, 26)
	var acc uint64
	bits, j := 2, 0
	for _, x := range b {
		acc = acc<<8 | uint64(x)
		bits += 8
		for bits >= 5 {
			bits -= 5
			out[j] = crockford[(acc>>uint(bits))&31]
			j++
		}
	}
	return string(out)
}

// event is something the UI shows in a scale set's or server's history.
type event struct {
	severity, kind, object, reason, message string
}

// recordEvent writes an event in the caller's transaction, so the event
// and the change it describes are committed together, or neither is.
func recordEvent(ctx context.Context, q interface {
	InsertEvent(context.Context, db.InsertEventParams) error
}, now time.Time, e event) error {
	// Messages can carry what registries and agents said: only safe text
	// is kept, for every reader.
	clean := func(s string) string { return agentapi.Sanitize(s, agentapi.MaxErrorBytes) }
	return q.InsertEvent(ctx, db.InsertEventParams{
		ID: newEventID(now), At: now.UnixMilli(), Severity: e.severity, Kind: clean(e.kind),
		Object: clean(e.object), Reason: clean(e.reason), Message: clean(e.message),
	})
}
