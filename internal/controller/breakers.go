package controller

import (
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/pipelineorbit/fc-scaleset/internal/store/db"
)

// Breakers (docs/design/02-controller.md#failures-and-breakers).
const (
	// breakerThreshold failures in a row open a breaker.
	breakerThreshold = 3
	// A breaker waits breakerFirstWait, doubling each time it opens again
	// to breakerMaxWait, then lets one runner through.
	breakerFirstWait = 30 * time.Second
	breakerMaxWait   = 10 * time.Minute
	// breakerProbation is how long a breaker that closed opens again at
	// its next failure, with a longer wait.
	breakerProbation = 10 * time.Minute
	// trialTimeout is how long the runner let through has before another
	// may be: one placed is either listening or ended by then.
	trialTimeout = bootTimeout + time.Minute
)

// breaker counts failures in a row against a server, or against a scale
// set on a server.
type breaker struct {
	// fails are the runners that failed in a row since the last success.
	fails []string
	// refusals are a server's refusals in a row.
	refusals int
	open     bool
	// openedAt is when it last opened, wait how long it waits from then,
	// and openedBy the failures that opened it. openedAt stays once it
	// closes: runners placed before it don't count.
	openedAt time.Time
	wait     time.Duration
	openedBy []string
	// trial is the runner let through, at trialAt.
	trial   string
	trialAt time.Time
	// probation is when a breaker that closed stops opening at its next
	// failure.
	probation time.Time
	// last is the runner that failed last.
	last string
}

// trip opens the breaker, or opens it again with a longer wait.
func (b *breaker) trip(now time.Time) {
	if b.open || now.Before(b.probation) {
		b.wait = min(b.wait*2, breakerMaxWait)
	} else {
		b.wait = breakerFirstWait
	}
	// In whole milliseconds, as placements are stored: one in the same
	// millisecond counts as after.
	b.open, b.openedAt, b.openedBy = true, now.Truncate(time.Millisecond), b.fails
	b.fails, b.refusals, b.trial = nil, 0, ""
}

// close closes the breaker, on probation after a success.
func (b *breaker) close(now time.Time, probation bool) {
	b.open, b.trial, b.fails, b.openedBy, b.refusals = false, "", nil, nil, 0
	if probation {
		b.probation = now.Add(breakerProbation)
	}
}

// countsFailure says whether a runner placed at placed failing counts:
// while it's open, only the runner let through; while it's closed, any
// runner placed since it last opened.
func (b *breaker) countsFailure(name string, placed time.Time) bool {
	if b.open {
		return name == b.trial
	}
	return !placed.Before(b.openedAt)
}

// fail counts a failure, and reports whether it opened the breaker.
func (b *breaker) fail(name string, placed, now time.Time) bool {
	if !b.countsFailure(name, placed) {
		return false
	}
	b.last = name
	if b.open {
		b.fails = []string{name}
		b.trip(now)
		return true
	}
	b.fails = append(b.fails, name)
	if now.Before(b.probation) || len(b.fails) >= breakerThreshold {
		b.trip(now)
		return true
	}
	return false
}

// refuse counts a server's refusal, and reports whether it opened the
// breaker. The runner let through being refused counts as its failure.
func (b *breaker) refuse(name string, placed, now time.Time) bool {
	if b.open {
		return b.fail(name, placed, now)
	}
	if !b.countsFailure(name, placed) {
		return false
	}
	b.last = name
	b.refusals++
	if b.refusals >= breakerThreshold {
		b.trip(now)
		return true
	}
	return false
}

// succeed counts a runner placed at placed getting to listening, and
// reports whether that closed the breaker. Runners placed before it last
// opened don't count.
func (b *breaker) succeed(placed, now time.Time) bool {
	if placed.Before(b.openedAt) {
		return false
	}
	if !b.open {
		b.fails, b.refusals = nil, 0
		return false
	}
	b.close(now, true)
	return true
}

// takeBack takes back a failure that turned out to be a short job, which
// is a success: the failures before it no longer count. It reports
// whether that closed the breaker.
func (b *breaker) takeBack(name string, now time.Time) bool {
	if i := slices.Index(b.fails, name); i >= 0 {
		b.fails = slices.Clone(b.fails[i+1:])
	}
	if !b.open {
		return false
	}
	i := slices.Index(b.openedBy, name)
	if i < 0 {
		return false
	}
	// Its opening is undone, without the probation a success after it
	// would start.
	after := slices.Clone(b.openedBy[i+1:])
	b.close(now, false)
	b.fails = after
	return true
}

// allows says whether a runner may be placed: always while it's closed,
// and one at a time once its wait is over while it's open (then trial is
// true).
func (b *breaker) allows(now time.Time) (ok, trial bool) {
	if b == nil || !b.open {
		return true, false
	}
	if b.trial != "" && now.Sub(b.trialAt) < trialTimeout {
		return false, false
	}
	return !now.Before(b.openedAt.Add(b.wait)), true
}

// breakerKey is a scale set on a server.
type breakerKey struct{ scaleSet, serverID string }

// breakers are every breaker, in memory: a restart closes them, and
// failures open them again if the cause is still there.
type breakers struct {
	logger *slog.Logger
	now    func() time.Time

	mu      sync.Mutex
	servers map[string]*breaker
	sets    map[breakerKey]*breaker
	// running are the starting runners whose microVM was reported
	// running: a boot timeout is then the image's fault, not the server's.
	running map[string]bool
	// listened are the runners seen listening, counted once.
	listened map[string]bool
	// settled are exits a job message settled as short jobs, and when: an
	// exit counted after its settlement mustn't count.
	settled map[string]time.Time
}

func newBreakers(logger *slog.Logger, now func() time.Time) *breakers {
	return &breakers{
		logger: logger, now: now, servers: map[string]*breaker{}, sets: map[breakerKey]*breaker{},
		running: map[string]bool{}, listened: map[string]bool{}, settled: map[string]time.Time{},
	}
}

func (bs *breakers) server(id string) *breaker {
	b := bs.servers[id]
	if b == nil {
		b = &breaker{}
		bs.servers[id] = b
	}
	return b
}

func (bs *breakers) set(scaleSet, serverID string) *breaker {
	k := breakerKey{scaleSet, serverID}
	b := bs.sets[k]
	if b == nil {
		b = &breaker{}
		bs.sets[k] = b
	}
	return b
}

// placedAt is when a runner was placed.
func placedAt(rn db.Runner) time.Time {
	if rn.RegisteringAt == nil {
		return time.Time{}
	}
	return time.UnixMilli(*rn.RegisteringAt)
}

// vmRunning notes that a starting runner's microVM is running.
func (bs *breakers) vmRunning(name string) {
	bs.mu.Lock()
	defer bs.mu.Unlock()
	bs.running[name] = true
}

// ended counts a runner's end against what it was probably the fault of.
func (bs *breakers) ended(rn db.Runner, reason string) {
	if rn.ServerID == nil {
		return
	}
	bs.mu.Lock()
	defer bs.mu.Unlock()
	running := bs.running[rn.Name]
	delete(bs.running, rn.Name)
	delete(bs.listened, rn.Name)
	now := bs.now()
	bs.prune(now)
	if _, ok := bs.settled[rn.Name]; ok && reason == endExited {
		// A job message settled it first: a short job, not a failure.
		delete(bs.settled, rn.Name)
		return
	}
	server, placed := *rn.ServerID, placedAt(rn)
	switch {
	case reason == endBootFailed, reason == endBootTimeout && !running:
		if b := bs.server(server); b.fail(rn.Name, placed, now) {
			bs.opened("server", rn.ServerName, "", rn.Name, b.wait)
		}
	case reason == endRefused:
		if b := bs.server(server); b.refuse(rn.Name, placed, now) {
			bs.opened("server", rn.ServerName, "", rn.Name, b.wait)
		}
	case reason == endExited, reason == endBootTimeout:
		if b := bs.set(rn.ScaleSet, server); b.fail(rn.Name, placed, now) {
			bs.opened("scale set", rn.ServerName, rn.ScaleSet, rn.Name, b.wait)
		}
	}
}

// listening counts a runner getting to listening, once: it shows the
// server boots microVMs and the image's runner connects there.
func (bs *breakers) listening(rn db.Runner) {
	if rn.ServerID == nil {
		return
	}
	bs.mu.Lock()
	defer bs.mu.Unlock()
	if bs.listened[rn.Name] {
		return
	}
	bs.listened[rn.Name] = true
	delete(bs.running, rn.Name)
	now, placed := bs.now(), placedAt(rn)
	if bs.server(*rn.ServerID).succeed(placed, now) {
		bs.logger.Info("a breaker closed", "on", "server", "server", rn.ServerName, "runner", rn.Name)
	}
	if bs.set(rn.ScaleSet, *rn.ServerID).succeed(placed, now) {
		bs.logger.Info("a breaker closed", "on", "scale set", "scaleSet", rn.ScaleSet, "server", rn.ServerName, "runner", rn.Name)
	}
}

// takeBack takes back the failure a runner's exit counted: a job message
// showed it ran a short job.
func (bs *breakers) takeBack(name string) {
	bs.mu.Lock()
	defer bs.mu.Unlock()
	now := bs.now()
	bs.prune(now)
	bs.settled[name] = now
	for k, b := range bs.sets {
		if b.takeBack(name, now) {
			bs.logger.Info("a breaker closed", "on", "scale set", "scaleSet", k.scaleSet, "runner", name, "reason", "its exit was a short job")
		}
	}
}

// prune forgets settlements too old for an exit to arrive after.
func (bs *breakers) prune(now time.Time) {
	for name, at := range bs.settled {
		if now.Sub(at) > settleWindow {
			delete(bs.settled, name)
		}
	}
}

func (bs *breakers) opened(on, server, scaleSet, runner string, wait time.Duration) {
	bs.logger.Warn("a breaker opened", "on", on, "server", server, "scaleSet", scaleSet, "lastFailure", runner, "wait", wait)
}

// trials says which breakers would take a runner placed now as the one
// they let through.
type trials struct{ server, set bool }

// allows says whether a runner of a scale set may be placed on a server,
// which breakers would let it through, and why not. held says the scale
// set is held everywhere but where one of its breakers lets a runner
// through.
func (bs *breakers) allows(scaleSet, serverID string, held bool) (ok bool, t trials, why string) {
	bs.mu.Lock()
	defer bs.mu.Unlock()
	now := bs.now()
	ok, t.server = bs.servers[serverID].allows(now)
	if !ok {
		return false, t, "the server's breaker is open"
	}
	ok, t.set = bs.sets[breakerKey{scaleSet, serverID}].allows(now)
	switch {
	case !ok:
		return false, t, "its breaker on the server is open"
	case held && !t.set:
		return false, t, "its runners failed on other servers"
	}
	return true, t, ""
}

// openOn is the servers a scale set's breakers are open on.
func (bs *breakers) openOn(scaleSet string) map[string]bool {
	bs.mu.Lock()
	defer bs.mu.Unlock()
	out := map[string]bool{}
	for k, b := range bs.sets {
		if k.scaleSet == scaleSet && b.open {
			out[k.serverID] = true
		}
	}
	return out
}

// placed notes a runner placed, once its placement committed: a breaker
// letting one through takes it as that runner.
func (bs *breakers) placed(scaleSet, serverID, runner string) {
	bs.mu.Lock()
	defer bs.mu.Unlock()
	now := bs.now()
	for _, b := range []*breaker{bs.servers[serverID], bs.sets[breakerKey{scaleSet, serverID}]} {
		if ok, trial := b.allows(now); ok && trial {
			b.trial, b.trialAt = runner, now
		}
	}
}
