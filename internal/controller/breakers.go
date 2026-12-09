package controller

import (
	"log/slog"
	"slices"
	"strings"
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
	// closes: runners placed before it don't count. reopened says the
	// runner it let through opened it again.
	openedAt time.Time
	wait     time.Duration
	openedBy []string
	reopened bool
	// waitBefore is the wait before it last opened, which undoing that
	// opening restores.
	waitBefore time.Duration
	// trial is the runner let through, until it ends: every way a runner
	// ends frees it, a failure by opening the breaker again.
	trial string
	// probation is when a breaker that closed stops opening at its next
	// failure.
	probation time.Time
	// last is the runner that failed last.
	last string
}

// trip opens the breaker, or opens it again with a longer wait.
func (b *breaker) trip(now time.Time) {
	b.waitBefore = b.wait
	if b.open || now.Before(b.probation) {
		b.wait = min(b.wait*2, breakerMaxWait)
	} else {
		b.wait = breakerFirstWait
	}
	// In whole milliseconds, as placements are stored: one in the same
	// millisecond counts as after.
	b.reopened = b.open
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
	if now.Before(b.probation) || b.refusals >= breakerThreshold {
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
	// Its opening is undone. If the runner let through opened it again,
	// that runner succeeded, which starts a probation; a third failure in
	// a row undone doesn't.
	after := slices.Clone(b.openedBy[i+1:])
	b.close(now, b.reopened)
	b.fails, b.wait = after, b.waitBefore
	return true
}

// shortJob counts a short job whose settlement came before its exit was
// counted, to the same effect as takeBack in the other order: a success,
// so the failures before it stop counting, and the runner let through
// closes the breaker. It reports whether it closed the breaker.
func (b *breaker) shortJob(name string, placed, now time.Time) bool {
	if b.open {
		if name != b.trial {
			return false
		}
		b.close(now, true)
		return true
	}
	if !placed.Before(b.openedAt) {
		b.fails = nil
	}
	return false
}

// allows says whether a runner may be placed: always while it's closed,
// and one at a time once its wait is over while it's open (then trial is
// true).
func (b *breaker) allows(now time.Time) (ok, trial bool) {
	if b == nil || !b.open {
		return true, false
	}
	if b.trial != "" {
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
	// exit counted after its settlement mustn't count. gone are runners
	// terminated: a late callback about one keeps nothing, and a late
	// success of one still counts, once.
	settled map[string]time.Time
	gone    map[string]goneRunner
}

// goneRunner is a terminated runner: when, and whether it was counted as
// listening.
type goneRunner struct {
	at       time.Time
	listened bool
}

func newBreakers(logger *slog.Logger, now func() time.Time) *breakers {
	return &breakers{
		logger: logger, now: now, servers: map[string]*breaker{}, sets: map[breakerKey]*breaker{},
		running: map[string]bool{}, listened: map[string]bool{}, settled: map[string]time.Time{}, gone: map[string]goneRunner{},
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
	if _, gone := bs.gone[name]; !gone {
		bs.running[name] = true
	}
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
	now := bs.now()
	bs.prune(now)
	server, placed := *rn.ServerID, placedAt(rn)
	// A runner let through that ends for a reason that isn't a failure
	// (scaled down, lost, interrupted, a short job) frees its breakers'
	// trials; one that failed opened its breaker again, which freed it.
	defer bs.freeTrial(rn.Name)
	if _, ok := bs.settled[rn.Name]; ok && reason == endExited {
		// A job message settled it first: a short job, so a success.
		delete(bs.settled, rn.Name)
		if b := bs.sets[breakerKey{rn.ScaleSet, server}]; b != nil && b.shortJob(rn.Name, placed, now) {
			bs.logger.Info("a breaker closed", "on", "scale set", "scaleSet", rn.ScaleSet, "server", rn.ServerName, "runner", rn.Name, "reason", "it ran a short job")
		}
		bs.serverSucceeded(rn, now)
		return
	}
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
	if g, gone := bs.gone[rn.Name]; gone {
		// Terminated already: count it if it wasn't, and keep nothing.
		if g.listened {
			return
		}
		g.listened = true
		bs.gone[rn.Name] = g
	} else {
		if bs.listened[rn.Name] {
			return
		}
		bs.listened[rn.Name] = true
		delete(bs.running, rn.Name)
	}
	now, placed := bs.now(), placedAt(rn)
	if bs.server(*rn.ServerID).succeed(placed, now) {
		bs.logger.Info("a breaker closed", "on", "server", "server", rn.ServerName, "runner", rn.Name)
	}
	if bs.set(rn.ScaleSet, *rn.ServerID).succeed(placed, now) {
		bs.logger.Info("a breaker closed", "on", "scale set", "scaleSet", rn.ScaleSet, "server", rn.ServerName, "runner", rn.Name)
	}
}

// takeBack takes back the failure a runner's exit counted: a job message
// showed it ran a short job. That also shows its server works.
func (bs *breakers) takeBack(rn db.Runner) {
	bs.mu.Lock()
	defer bs.mu.Unlock()
	now := bs.now()
	bs.prune(now)
	bs.settled[rn.Name] = now
	for k, b := range bs.sets {
		if b.takeBack(rn.Name, now) {
			bs.logger.Info("a breaker closed", "on", "scale set", "scaleSet", k.scaleSet, "runner", rn.Name, "reason", "its exit was a short job")
		}
	}
	bs.serverSucceeded(rn, now)
}

// serverSucceeded counts a runner that ran a job as a success for its
// server, once: it booted a microVM there whose runner connected. The
// caller holds bs.mu.
func (bs *breakers) serverSucceeded(rn db.Runner, now time.Time) {
	if rn.ServerID == nil {
		return
	}
	if g, gone := bs.gone[rn.Name]; gone {
		if g.listened {
			return
		}
		g.listened = true
		bs.gone[rn.Name] = g
	} else {
		if bs.listened[rn.Name] {
			return
		}
		bs.listened[rn.Name] = true
	}
	if bs.server(*rn.ServerID).succeed(placedAt(rn), now) {
		bs.logger.Info("a breaker closed", "on", "server", "server", rn.ServerName, "runner", rn.Name, "reason", "it ran a job")
	}
}

// prune forgets settlements and terminations too old for a late
// callback to arrive after.
func (bs *breakers) prune(now time.Time) {
	for name, at := range bs.settled {
		if now.Sub(at) > settleWindow {
			delete(bs.settled, name)
		}
	}
	for name, g := range bs.gone {
		if now.Sub(g.at) > settleWindow {
			delete(bs.gone, name)
		}
	}
}

func (bs *breakers) opened(on, server, scaleSet, runner string, wait time.Duration) {
	bs.logger.Warn("a breaker opened", "on", on, "server", server, "scaleSet", scaleSet, "lastFailure", runner, "wait", wait)
}

// trials says which breakers would take a runner placed now as the one
// they let through.
type trials struct{ server, set bool }

// breakerTxn holds the breakers still from a placement's last check
// through its commit, so no failure opens one in between.
type breakerTxn struct {
	bs  *breakers
	now time.Time
}

// begin starts a breakerTxn; end ends it.
func (bs *breakers) begin() *breakerTxn {
	bs.mu.Lock()
	return &breakerTxn{bs: bs, now: bs.now()}
}

func (t *breakerTxn) end() { t.bs.mu.Unlock() }

// allows says whether a runner of a scale set may be placed on a server,
// which breakers would let it through, and why not. held says the scale
// set is held everywhere but where one of its breakers lets a runner
// through.
func (t *breakerTxn) allows(scaleSet, serverID string, held bool) (ok bool, tr trials, why string) {
	ok, tr.server = t.bs.servers[serverID].allows(t.now)
	if !ok {
		return false, tr, "the server's breaker is open"
	}
	ok, tr.set = t.bs.sets[breakerKey{scaleSet, serverID}].allows(t.now)
	switch {
	case !ok:
		return false, tr, "its breaker on the server is open"
	case held && !tr.set:
		return false, tr, "its runners failed on other servers"
	}
	return true, tr, ""
}

// openOn is the servers a scale set's breakers are open on.
func (t *breakerTxn) openOn(scaleSet string) map[string]bool {
	out := map[string]bool{}
	for k, b := range t.bs.sets {
		if k.scaleSet == scaleSet && b.open {
			out[k.serverID] = true
		}
	}
	return out
}

// placed notes a runner placed, once its placement committed: a breaker
// letting one through takes it as that runner.
func (t *breakerTxn) placed(scaleSet, serverID, runner string) {
	for _, b := range []*breaker{t.bs.servers[serverID], t.bs.sets[breakerKey{scaleSet, serverID}]} {
		if ok, trial := b.allows(t.now); ok && trial {
			b.trial = runner
		}
	}
}

func (bs *breakers) allows(scaleSet, serverID string, held bool) (bool, trials, string) {
	t := bs.begin()
	defer t.end()
	return t.allows(scaleSet, serverID, held)
}

func (bs *breakers) openOn(scaleSet string) map[string]bool {
	t := bs.begin()
	defer t.end()
	return t.openOn(scaleSet)
}

func (bs *breakers) placed(scaleSet, serverID, runner string) {
	t := bs.begin()
	defer t.end()
	t.placed(scaleSet, serverID, runner)
}

// forget drops what's kept about a runner that's terminated, and frees
// a trial it held.
func (bs *breakers) forget(name string) {
	bs.mu.Lock()
	defer bs.mu.Unlock()
	now := bs.now()
	bs.prune(now)
	delete(bs.running, name)
	bs.gone[name] = goneRunner{at: now, listened: bs.listened[name] || bs.gone[name].listened}
	delete(bs.listened, name)
	bs.freeTrial(name)
}

// freeTrial frees the trial a runner holds on a breaker that's still
// open, so another runner can go through without waiting for
// its breaker's wait. The caller holds bs.mu.
func (bs *breakers) freeTrial(name string) {
	for _, b := range bs.servers {
		if b.trial == name {
			b.trial = ""
		}
	}
	for _, b := range bs.sets {
		if b.trial == name {
			b.trial = ""
		}
	}
}

// openBreaker is an open breaker, as ctl and the UI show it.
type openBreaker struct {
	// ScaleSet is empty for a server's own breaker.
	ScaleSet    string
	ServerID    string
	Since       time.Time
	Wait        time.Duration
	LastFailure string
	// Trial is the runner it's letting through, if any.
	Trial string
}

// list is every open breaker.
func (bs *breakers) list() []openBreaker {
	bs.mu.Lock()
	defer bs.mu.Unlock()
	var out []openBreaker
	for id, b := range bs.servers {
		if b.open {
			out = append(out, openBreaker{ServerID: id, Since: b.openedAt, Wait: b.wait, LastFailure: b.last, Trial: b.trial})
		}
	}
	for k, b := range bs.sets {
		if b.open {
			out = append(out, openBreaker{ScaleSet: k.scaleSet, ServerID: k.serverID, Since: b.openedAt, Wait: b.wait, LastFailure: b.last, Trial: b.trial})
		}
	}
	slices.SortFunc(out, func(a, b openBreaker) int {
		return strings.Compare(a.ScaleSet+"/"+a.ServerID, b.ScaleSet+"/"+b.ServerID)
	})
	return out
}

// forgetServer drops the breakers of a server that was deleted.
func (bs *breakers) forgetServer(id string) {
	bs.mu.Lock()
	defer bs.mu.Unlock()
	delete(bs.servers, id)
	for k := range bs.sets {
		if k.serverID == id {
			delete(bs.sets, k)
		}
	}
}

func (bs *breakers) forgetScaleSet(name string) {
	bs.mu.Lock()
	defer bs.mu.Unlock()
	for k := range bs.sets {
		if k.scaleSet == name {
			delete(bs.sets, k)
		}
	}
}
