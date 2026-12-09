package controller

import (
	"context"
	"sync"
)

type supervisedWorker struct {
	worker *worker
	cancel context.CancelFunc
	done   chan struct{}
}

// workerSupervisor owns worker lifetimes. Readers never hold its lock
// while calling a worker or waiting for it to stop.
type workerSupervisor struct {
	ctx context.Context
	// changeMu serializes operator removals (and configuration changes).
	changeMu sync.Mutex
	mu       sync.Mutex
	workers  map[string]*supervisedWorker
}

func newWorkerSupervisor(ctx context.Context) *workerSupervisor {
	return &workerSupervisor{ctx: ctx, workers: map[string]*supervisedWorker{}}
}

func (s *workerSupervisor) startInitial(workers []*worker) {
	s.changeMu.Lock()
	defer s.changeMu.Unlock()
	for _, w := range workers {
		s.start(w)
	}
}

// start is called under changeMu, before publishing a replacement.
func (s *workerSupervisor) start(w *worker) {
	ctx, cancel := context.WithCancel(s.ctx)
	entry := &supervisedWorker{worker: w, cancel: cancel, done: make(chan struct{})}
	s.mu.Lock()
	s.workers[w.name] = entry
	s.mu.Unlock()
	go func() {
		defer close(entry.done)
		w.run(ctx)
	}()
}

func (s *workerSupervisor) get(name string) *worker {
	s.mu.Lock()
	defer s.mu.Unlock()
	if entry := s.workers[name]; entry != nil {
		return entry.worker
	}
	return nil
}

func (s *workerSupervisor) snapshot() []*worker {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*worker, 0, len(s.workers))
	for _, entry := range s.workers {
		out = append(out, entry.worker)
	}
	return out
}

func (s *workerSupervisor) wake(name string) {
	if w := s.get(name); w != nil {
		w.wake()
	}
}

func (s *workerSupervisor) wakeAll() {
	for _, w := range s.snapshot() {
		w.wake()
	}
}

func (s *workerSupervisor) listening(name string) bool {
	w := s.get(name)
	return w != nil && w.listening()
}

// stop unpublishes a worker, cancels it and waits for every GitHub call
// and database write to finish. The caller holds changeMu.
func (s *workerSupervisor) stop(name string) *worker {
	s.mu.Lock()
	entry := s.workers[name]
	delete(s.workers, name)
	s.mu.Unlock()
	if entry == nil {
		return nil
	}
	entry.cancel()
	<-entry.done
	return entry.worker
}

func (s *workerSupervisor) close() {
	s.changeMu.Lock()
	defer s.changeMu.Unlock()
	for _, w := range s.snapshot() {
		s.stop(w.name)
	}
}
