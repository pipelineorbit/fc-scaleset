package controller

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"oras.land/oras-go/v2/registry"

	"github.com/pipelineorbit/fc-scaleset/internal/agentapi"
	"github.com/pipelineorbit/fc-scaleset/internal/store"
	"github.com/pipelineorbit/fc-scaleset/internal/store/db"
)

const (
	// schedulePeriod is how often the scheduler runs without a wake-up.
	schedulePeriod = 5 * time.Second
	// vmOverheadMiB is what a microVM takes beyond its guest's memory:
	// Firecracker, and the kernel's page tables for the guest.
	vmOverheadMiB = 64
	// maxRegistering bounds a scale set's runners waiting for GitHub, so a
	// slow GitHub can't hold room on many servers.
	maxRegistering = 5
	// readyWithin is how recent a server's last report must be.
	readyWithin = leaseDuration
	// lowDiskGiB is the free space below which a server gets no runners,
	// whatever its allocatable disk says: with diskOvercommit above 1, the
	// file system can fill before allocations reach it. It's the agent's
	// smallest headroom.
	lowDiskGiB = 10
)

// scheduler places pending runners on servers
// (docs/design/02-controller.md#scheduling). Only one goroutine runs it, so
// two placements can't take the same room.
type scheduler struct {
	store       *store.Store
	srv         *agentServer
	logger      *slog.Logger
	strategy    string
	strategyNow func() string
	passMu      sync.Mutex
	now         func() time.Time

	// listening, if set, says whether a scale set has a live listener:
	// without one, nobody would take its runners' jobs.
	listening func(scaleSet string) bool
	// placed, if set, is told which scale sets got runners, to wake their
	// workers.
	placed func(scaleSet string)
	// breakers, if set, keep runners off what keeps failing.
	breakers *breakers

	wakeCh chan struct{}
	// afterRead, if set, runs after a server's latest report is read, and
	// beforeCommit before placements are checked again and written: for
	// tests.
	afterRead    func(serverID string)
	beforeCommit func()

	// cursor is the scale set that got the last placement: the next pass
	// starts after it, so turns carry over between passes.
	cursor string

	mu sync.Mutex
	// pending is why each runner left pending couldn't be placed.
	pending map[string]string
}

func newScheduler(srv *agentServer, strategy string) *scheduler {
	return &scheduler{
		store: srv.store, srv: srv, logger: srv.logger, strategy: strategy,
		now:    func() time.Time { return srv.now() },
		wakeCh: make(chan struct{}, 1), pending: map[string]string{},
	}
}

// wake asks for a pass soon.
func (s *scheduler) wake() {
	select {
	case s.wakeCh <- struct{}{}:
	default:
	}
}

// run places runners on a wake-up or every 5 seconds until ctx ends.
func (s *scheduler) run(ctx context.Context) {
	tick := time.NewTicker(schedulePeriod)
	defer tick.Stop()
	for {
		if err := s.pass(ctx); err != nil && ctx.Err() == nil {
			s.logger.Error("failed to place runners", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-s.wakeCh:
		}
	}
}

// reason is why a pending runner wasn't placed, if it's still pending.
func (s *scheduler) reason(runner string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pending[runner]
}

// scaleSetView is what placement needs of a scale set.
type scaleSetView struct {
	name   string
	config ScaleSetConfig
	// refs are the current image first, then earlier ones, newest first,
	// each as the full reference it was accepted under: the configured
	// repository can change since.
	refs   []string
	usable string // why the scale set can't be placed, or ""
	// tooBig is set when the current image's root file system doesn't fit
	// the scale set's disk, and removed when the scale set left the
	// configuration: agents aren't asked to prepare its images either way.
	tooBig, removed bool
}

// serverView is a server and the room its runners hold.
type serverView struct {
	db.Server
	labels    map[string]string
	dedicated []string
	capacity  agentapi.Allocatable
	ready     map[string]bool // digest@diskGiB
	notReady  string          // why it isn't ready, or ""
	excluded  string          // cordoned, draining or held, or ""
	gen       uint64          // the generation its figures are from

	vcpus, memoryMiB, diskGiB, microVMs, launching int
}

func (sv *serverView) setImages(images []agentapi.ImageStatus) {
	for _, img := range images {
		if img.State == agentapi.ImageReady {
			sv.ready[imageKey(img.Digest, img.DiskGiB)] = true
		}
	}
}

func imageKey(digest string, diskGiB int) string { return fmt.Sprintf("%s@%d", digest, diskGiB) }

// scaleSetViews reads the scale sets from the database. A row's config is
// its ScaleSetConfig as JSON.
func scaleSetViews(ctx context.Context, q *db.Queries) ([]scaleSetView, error) {
	rows, err := q.ListScaleSets(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]scaleSetView, 0, len(rows))
	for _, row := range rows {
		v := scaleSetView{name: row.Name}
		if err := json.Unmarshal([]byte(row.Config), &v.config); err != nil {
			v.usable = "its configuration can't be read"
		}
		var recent []string
		_ = json.Unmarshal([]byte(row.RecentDigests), &recent)
		// A bare digest is under the configured repository.
		full := func(d string) string {
			if strings.Contains(d, "@") {
				return d
			}
			if repo := repositoryOf(v.config.Image); repo != "" {
				return repo + "@" + d
			}
			return ""
		}
		if row.ImageDigest != "" && (len(recent) == 0 || digestOf(full(recent[0])) != row.ImageDigest) {
			recent = append([]string{row.ImageDigest}, recent...)
		}
		for _, d := range recent {
			if ref := full(d); ref != "" && !slices.ContainsFunc(v.refs, func(r string) bool { return digestOf(r) == digestOf(ref) }) {
				v.refs = append(v.refs, ref)
			}
		}
		v.tooBig = row.ImageRootfsBytes > int64(v.config.DiskGiB)<<30
		v.removed = row.RemovedAt != nil
		switch {
		case v.usable != "":
		case row.RemovedAt != nil:
			v.usable = "it was removed from the configuration"
		case row.Paused != 0:
			v.usable = "it's paused"
		case row.ImageDigest == "":
			v.usable = "its image hasn't passed the image check yet"
		case v.tooBig:
			v.usable = fmt.Sprintf("its image's root file system (%d bytes) is bigger than its %d GiB disk", row.ImageRootfsBytes, v.config.DiskGiB)
		}
		out = append(out, v)
	}
	return out, nil
}

// fits reports whether a server's labels allow a scale set: it has every
// label the scale set asks for, and the scale set asks for every label the
// server is dedicated to.
func (sv *serverView) fits(cfg ScaleSetConfig) bool {
	for k, v := range cfg.ServerLabels {
		if got, ok := sv.labels[k]; !ok || got != v {
			return false
		}
	}
	for _, k := range sv.dedicated {
		if _, ok := cfg.ServerLabels[k]; !ok {
			return false
		}
	}
	return true
}

// readyRef is the image a server would run a scale set's runner with: the
// current one if it's ready there, else the newest earlier one that is.
func (sv *serverView) readyRef(ss scaleSetView, diskGiB int) string {
	for _, ref := range ss.refs {
		if sv.ready[imageKey(digestOf(ref), diskGiB)] {
			return ref
		}
	}
	return ""
}

// repositoryOf is an image reference's registry and repository.
func repositoryOf(image string) string {
	ref, err := registry.ParseReference(image)
	if err != nil {
		return ""
	}
	return ref.Registry + "/" + ref.Repository
}

// digestOf is the digest a full reference names.
func digestOf(ref string) string {
	_, d, _ := strings.Cut(ref, "@")
	return d
}

func (s *scheduler) serverViews(ctx context.Context) ([]*serverView, error) {
	servers, err := s.store.Read.ListServers(ctx)
	if err != nil {
		return nil, err
	}
	allocs, err := s.store.Read.ServerAllocations(ctx)
	if err != nil {
		return nil, err
	}
	used := map[string]db.ServerAllocationsRow{}
	for _, a := range allocs {
		if a.ServerID != nil {
			used[*a.ServerID] = a
		}
	}
	now := s.now()
	out := make([]*serverView, 0, len(servers))
	for _, srv := range servers {
		sv := &serverView{Server: srv, labels: labelsOf(srv.Labels), ready: map[string]bool{}}
		_ = json.Unmarshal([]byte(srv.Dedicated), &sv.dedicated)
		a := used[srv.ID]
		sv.vcpus, sv.memoryMiB, sv.diskGiB = int(a.VCPUs), int(a.MemoryMiB)+int(a.MicroVMs)*vmOverheadMiB, int(a.DiskGiB)
		sv.microVMs, sv.launching = int(a.MicroVMs), int(a.Launching)

		// Only a report from the agent's current run counts, and its
		// figures are the ones placement uses.
		latest, ok := s.srv.latest(srv.ID)
		if s.afterRead != nil {
			s.afterRead(srv.ID)
		}
		switch {
		case !ok || now.Sub(latest.at) > readyWithin:
			sv.notReady = "no report in the last " + readyWithin.String()
		default:
			sv.gen = latest.gen
			sv.capacity = latest.host.Allocatable
			sv.setImages(latest.images)
			for _, c := range latest.host.Checks {
				if !c.OK {
					sv.notReady = "check " + c.Name + " failing"
					break
				}
			}
		}
		switch {
		case srv.Draining != 0:
			sv.excluded = "draining"
		case ok && latest.strays > 0:
			sv.excluded = fmt.Sprintf("stopping %d microVMs the controller gave up on", latest.strays)
		case ok && latest.host.Usage.DiskFreeGiB < lowDiskGiB:
			sv.excluded = fmt.Sprintf("low on disk (%d GiB free)", latest.host.Usage.DiskFreeGiB)
		case srv.Cordoned != 0:
			sv.excluded = "cordoned"
		case ok && latest.held:
			sv.excluded = "held after refusing a runner"
		}
		out = append(out, sv)
	}
	return out, nil
}

// heldBy says whether a scale set is held: its breakers are open on two
// servers, or on the only one it can use. Only servers it can use that
// take runners (ready, not cordoned or draining) count, so breakers left
// open where no runner can go through to close them don't hold it
// forever.
func heldBy(ss scaleSetView, servers []*serverView, open map[string]bool) bool {
	var usable []string
	openThere := 0
	for _, sv := range servers {
		if sv.notReady == "" && sv.excluded == "" && sv.fits(ss.config) {
			usable = append(usable, sv.ID)
			if open[sv.ID] {
				openThere++
			}
		}
	}
	return openThere >= 2 || (len(usable) == 1 && open[usable[0]])
}

// trialKeys name the breakers that would let a runner through.
func trialKeys(scaleSet, serverID string, t trials) []string {
	var keys []string
	if t.server {
		keys = append(keys, "server/"+serverID)
	}
	if t.set {
		keys = append(keys, "set/"+scaleSet+"/"+serverID)
	}
	return keys
}

// placement is a runner put on a server.
type placement struct {
	runner db.Runner
	server *serverView
	image  string
}

// pass places what it can of the pending runners.
func (s *scheduler) pass(ctx context.Context) error {
	s.passMu.Lock()
	defer s.passMu.Unlock()
	pending, err := s.store.Read.PendingRunners(ctx)
	if err != nil {
		return err
	}
	if len(pending) == 0 {
		s.mu.Lock()
		clear(s.pending)
		s.mu.Unlock()
		return nil
	}
	scaleSets, err := scaleSetViews(ctx, s.store.Read)
	if err != nil {
		return err
	}
	servers, err := s.serverViews(ctx)
	if err != nil {
		return err
	}
	counts, err := s.store.Read.CountRunnersByPhase(ctx)
	if err != nil {
		return err
	}
	registering := map[string]int{}
	for _, c := range counts {
		if c.Phase == "registering" {
			registering[c.ScaleSet] = int(c.Runners)
		}
	}
	byName := map[string]scaleSetView{}
	for _, ss := range scaleSets {
		byName[ss.name] = ss
	}

	// A scale set whose breakers are open on two servers, or on the only
	// one it can use, is held everywhere but where a breaker lets a runner
	// through.
	held := map[string]bool{}
	heldOf := func(ss scaleSetView) bool {
		if s.breakers == nil {
			return false
		}
		if h, ok := held[ss.name]; ok {
			return h
		}
		h := heldBy(ss, servers, s.breakers.openOn(ss.name))
		held[ss.name] = h
		return h
	}

	reasons := map[string]string{}
	var placements []placement
	// trialsTaken are the breakers letting a runner through that this pass
	// placed one on.
	trialsTaken := map[string]bool{}
	for _, rn := range roundRobin(pending, s.cursor) {
		ss, ok := byName[rn.ScaleSet]
		switch {
		case !ok:
			reasons[rn.Name] = "its scale set isn't known"
			continue
		case ss.usable != "":
			reasons[rn.Name] = "its scale set can't be placed: " + ss.usable
			continue
		case s.listening != nil && !s.listening(ss.name):
			reasons[rn.Name] = "its scale set has no live listener"
			continue
		case registering[ss.name] >= maxRegistering:
			reasons[rn.Name] = fmt.Sprintf("%d of its scale set's runners are registering already", maxRegistering)
			continue
		}
		sv, image, why := s.choose(rn, ss, servers, heldOf(ss), trialsTaken)
		if sv == nil {
			reasons[rn.Name] = why
			continue
		}
		if s.breakers != nil {
			// A breaker lets one runner through: no more this pass. The
			// breaker takes it once its placement commits.
			_, t, _ := s.breakers.allows(ss.name, sv.ID, heldOf(ss))
			for _, k := range trialKeys(ss.name, sv.ID, t) {
				trialsTaken[k] = true
			}
		}
		sv.vcpus += int(rn.VCPUs)
		sv.memoryMiB += int(rn.MemoryMiB) + vmOverheadMiB
		sv.diskGiB += int(rn.DiskGiB)
		sv.microVMs++
		sv.launching++
		registering[ss.name]++
		placements = append(placements, placement{runner: rn, server: sv, image: image})
		s.cursor = ss.name
	}

	placedSets := map[string]bool{}
	if len(placements) > 0 {
		// The placements are checked and written while no report is applied
		// and no run connects on their servers. One whose server has
		// reported or reconnected since its figures were read is dropped,
		// and the scheduler runs again.
		ids := make([]string, 0, len(placements))
		for _, p := range placements {
			ids = append(ids, p.server.ID)
		}
		if s.beforeCommit != nil {
			s.beforeCommit()
		}
		unlock := s.srv.lockServers(ids)
		// And while no failure opens a breaker: they're checked again, and
		// one letting a runner through takes it only if it's placed.
		var bt *breakerTxn
		if s.breakers != nil {
			bt = s.breakers.begin()
		}
		stale := false
		taken := map[string]bool{}
		placements = slices.DeleteFunc(placements, func(p placement) bool {
			if s.srv.generation(p.server.ID) != p.server.gen {
				stale = true
				reasons[p.runner.Name] = "its server reported again while it was being placed"
				return true
			}
			if bt == nil {
				return false
			}
			ss := byName[p.runner.ScaleSet]
			ok, t, why := bt.allows(ss.name, p.server.ID, heldBy(ss, servers, bt.openOn(ss.name)))
			keys := trialKeys(ss.name, p.server.ID, t)
			if ok && slices.ContainsFunc(keys, func(k string) bool { return taken[k] }) {
				ok, why = false, "a breaker there is letting a runner through"
			}
			if !ok {
				stale = true
				reasons[p.runner.Name] = "a breaker opened while it was being placed: " + why
				return true
			}
			for _, k := range keys {
				taken[k] = true
			}
			return false
		})
		var done []placement
		out := map[string]string{}
		err := s.store.Tx(ctx, func(q *db.Queries) error {
			clear(placedSets)
			clear(out)
			done = done[:0]
			if len(placements) == 0 {
				return nil
			}
			rev, err := q.NextRevision(ctx)
			if err != nil {
				return err
			}
			now := s.now().UnixMilli()
			for _, p := range placements {
				id := p.server.ID
				// Deleted, cordoned, drained or relabeled since it was
				// read: in this transaction, so a change that committed
				// first is seen, and one that commits later sees the
				// runner.
				srv, err := q.GetServer(ctx, id)
				if errors.Is(err, sql.ErrNoRows) {
					out[p.runner.Name] = "its server was deleted while it was being placed"
					continue
				}
				if err != nil {
					return err
				}
				if srv.Cordoned != 0 || srv.Draining != 0 {
					out[p.runner.Name] = "its server was cordoned while it was being placed"
					continue
				}
				cur := &serverView{labels: labelsOf(srv.Labels)}
				_ = json.Unmarshal([]byte(srv.Dedicated), &cur.dedicated)
				if !cur.fits(byName[p.runner.ScaleSet].config) {
					out[p.runner.Name] = "its server's labels changed while it was being placed"
					continue
				}
				n, err := q.MarkRegistering(ctx, db.MarkRegisteringParams{
					ServerID: &id, ServerName: p.server.Name, Image: p.image, Now: now, Revision: rev, Name: p.runner.Name,
				})
				if err != nil {
					return err
				}
				// Zero rows: cancelled meanwhile.
				if n > 0 {
					placedSets[p.runner.ScaleSet] = true
					done = append(done, p)
				}
			}
			return nil
		})
		if bt != nil {
			if err == nil {
				for _, p := range done {
					bt.placed(p.runner.ScaleSet, p.server.ID, p.runner.Name)
				}
			}
			bt.end()
		}
		unlock()
		if err != nil {
			return fmt.Errorf("failed to place runners: %w", err)
		}
		for name, why := range out {
			reasons[name] = why
			stale = true
		}
		for _, p := range done {
			s.logger.Info("placed a runner", "runner", p.runner.Name, "scaleSet", p.runner.ScaleSet, "server", p.server.Name)
		}
		if stale {
			s.wake()
		}
	}
	s.mu.Lock()
	s.pending = reasons
	s.mu.Unlock()
	if s.placed != nil {
		for _, name := range slices.Sorted(maps.Keys(placedSets)) {
			s.placed(name)
		}
	}
	return nil
}

// roundRobin orders pending runners one scale set at a time, oldest first
// within each, so a large matrix in one scale set can't hold up the others.
// Scale sets take turns in name order, starting after the one named by
// after.
func roundRobin(pending []db.Runner, after string) []db.Runner {
	queues := map[string][]db.Runner{}
	for _, rn := range pending {
		queues[rn.ScaleSet] = append(queues[rn.ScaleSet], rn)
	}
	order := slices.Sorted(maps.Keys(queues))
	start, _ := slices.BinarySearch(order, after)
	if start < len(order) && order[start] == after {
		start++
	}
	order = slices.Concat(order[start:], order[:start])
	out := make([]db.Runner, 0, len(pending))
	for len(out) < len(pending) {
		for _, name := range order {
			if q := queues[name]; len(q) > 0 {
				out = append(out, q[0])
				queues[name] = q[1:]
			}
		}
	}
	return out
}

// choose picks a server for a runner, or says why none would do: the
// check that the servers that got furthest failed.
func (s *scheduler) choose(rn db.Runner, ss scaleSetView, servers []*serverView, held bool, trialsTaken map[string]bool) (*serverView, string, string) {
	var candidates []*serverView
	images := map[*serverView]string{}
	furthest, why := -1, "no servers have joined"
	fail := func(stage int, reason string) {
		if stage > furthest {
			furthest, why = stage, reason
		}
	}
	disk := int(rn.DiskGiB)
	for _, sv := range servers {
		if sv.notReady != "" {
			fail(0, "no ready server")
			continue
		}
		if sv.excluded != "" {
			fail(1, "no ready server it can use: "+sv.Name+" is "+sv.excluded)
			continue
		}
		if !sv.fits(ss.config) {
			fail(2, "no ready server with its server labels"+labelsText(ss.config.ServerLabels))
			continue
		}
		if s.breakers != nil {
			ok, t, why := s.breakers.allows(ss.name, sv.ID, held)
			if ok && slices.ContainsFunc(trialKeys(ss.name, sv.ID, t), func(k string) bool { return trialsTaken[k] }) {
				ok, why = false, "a breaker there is letting a runner through"
			}
			if !ok {
				fail(3, "no server it can use without an open breaker: on "+sv.Name+", "+why)
				continue
			}
		}
		ready := sv.readyRef(ss, disk)
		if ready == "" {
			fail(4, fmt.Sprintf("its image isn't ready at %d GiB on any server it can use", disk))
			continue
		}
		c := sv.capacity
		switch {
		case sv.vcpus+int(rn.VCPUs) > c.VCPUs || sv.memoryMiB+int(rn.MemoryMiB)+vmOverheadMiB > c.MemoryMiB || sv.diskGiB+disk > c.DiskGiB:
			fail(5, fmt.Sprintf("no server it can use with room for %d vCPUs, %d MiB of memory and %d GiB of disk", rn.VCPUs, rn.MemoryMiB, rn.DiskGiB))
			continue
		case sv.microVMs+1 > c.MicroVMs:
			fail(5, "no server it can use with room for another microVM")
			continue
		case sv.launching >= 2*max(c.ParallelLaunches, 1):
			fail(6, "every server it can use is busy launching microVMs")
			continue
		}
		images[sv] = ready
		candidates = append(candidates, sv)
	}
	if len(candidates) == 0 {
		return nil, "", why
	}
	free := func(sv *serverView) int { return sv.capacity.MemoryMiB - sv.memoryMiB }
	strategy := s.strategy
	if s.strategyNow != nil {
		strategy = s.strategyNow()
	}
	best := slices.MinFunc(candidates, func(a, b *serverView) int {
		byMemory := cmp.Compare(free(b), free(a)) // spread: most free first
		if strategy == "pack" {
			byMemory = -byMemory
		}
		return cmp.Or(byMemory, cmp.Compare(a.microVMs, b.microVMs), cmp.Compare(a.Name, b.Name))
	})
	return best, images[best], ""
}

func labelsText(labels map[string]string) string {
	if len(labels) == 0 {
		return ""
	}
	parts := make([]string, 0, len(labels))
	for k, v := range labels {
		parts = append(parts, k+"="+v)
	}
	sort.Strings(parts)
	return " " + strings.Join(parts, ",")
}

// imagesFor is the images a server should have ready: for every scale set
// it can run, the current digest at the scale set's disk size, and, until
// that's ready there, the newest earlier digest that is
// (docs/design/02-controller.md#images-and-firecracker); and the images its
// runners were placed with.
func (s *scheduler) imagesFor(ctx context.Context, server db.Server) ([]agentapi.ImageSpec, error) {
	scaleSets, err := scaleSetViews(ctx, s.store.Read)
	if err != nil {
		return nil, err
	}
	sv := &serverView{Server: server, labels: labelsOf(server.Labels), ready: map[string]bool{}}
	_ = json.Unmarshal([]byte(server.Dedicated), &sv.dedicated)
	if latest, ok := s.srv.latest(server.ID); ok {
		sv.setImages(latest.images)
	} else {
		var images []agentapi.ImageStatus
		_ = json.Unmarshal([]byte(server.Images), &images)
		sv.setImages(images)
	}
	sizes := map[string]map[int]bool{}
	add := func(ref string, disk int) {
		if sizes[ref] == nil {
			sizes[ref] = map[int]bool{}
		}
		sizes[ref][disk] = true
	}
	for _, ss := range scaleSets {
		if len(ss.refs) == 0 || ss.tooBig || ss.removed || !sv.fits(ss.config) {
			continue
		}
		disk := ss.config.DiskGiB
		add(ss.refs[0], disk)
		if ref := sv.readyRef(ss, disk); ref != "" && ref != ss.refs[0] {
			add(ref, disk)
		}
	}
	// And whatever the server's runners were placed with: one still
	// registering isn't known to the agent yet, so nothing else keeps its
	// image there through a rollout.
	runners, err := s.store.Read.ListServerRunners(ctx, &server.ID)
	if err != nil {
		return nil, err
	}
	for _, rn := range runners {
		if rn.Image != "" && rn.VMGoneAt == nil {
			add(rn.Image, int(rn.DiskGiB))
		}
	}
	out := make([]agentapi.ImageSpec, 0, len(sizes))
	for _, ref := range slices.Sorted(maps.Keys(sizes)) {
		out = append(out, agentapi.ImageSpec{Reference: ref, DiskGiB: slices.Sorted(maps.Keys(sizes[ref]))})
	}
	return out, nil
}
