package controller

import "sync"

// notifier wakes waiters: a server's long poll when its assignments
// change. A lost wake-up only delays an answer until the poll's wait ends.
type notifier struct {
	mu      sync.Mutex
	servers map[string]chan struct{}
	all     chan struct{}
}

func newNotifier() *notifier {
	return &notifier{servers: map[string]chan struct{}{}, all: make(chan struct{})}
}

// server returns a channel closed at the next change for serverID, or for
// every server.
func (n *notifier) server(serverID string) (mine, everyone <-chan struct{}) {
	n.mu.Lock()
	defer n.mu.Unlock()
	c, ok := n.servers[serverID]
	if !ok {
		c = make(chan struct{})
		n.servers[serverID] = c
	}
	return c, n.all
}

// changed wakes serverID's waiters.
func (n *notifier) changed(serverID string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if c, ok := n.servers[serverID]; ok {
		close(c)
		delete(n.servers, serverID)
	}
}

// changedAll wakes every waiter: images or the Firecracker release changed,
// or the controller is shutting down.
func (n *notifier) changedAll() {
	n.mu.Lock()
	defer n.mu.Unlock()
	close(n.all)
	n.all = make(chan struct{})
}
