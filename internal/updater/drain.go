package updater

import (
	"context"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"
)

// HandoffDrainer lets a worker that shares its listening socket with its
// successor stop serving without dropping requests.
//
// http.Server.Shutdown alone is not enough there. A connection the old worker
// accepted just before Shutdown, whose request it reads just after, is closed
// without a response: net/http drops any request read once shutdown has begun.
// With a shared socket that window is real, since the old worker keeps taking
// connections from the shared queue right up to Shutdown. Drain closes the
// listener first, lets every connection it already accepted finish its
// request with keep-alives off, and only then calls Shutdown.
type HandoffDrainer struct {
	srv *http.Server
	ln  net.Listener

	mu    sync.Mutex
	conns map[net.Conn]connInfo

	closing    atomic.Bool
	acceptOnce sync.Once
	acceptDone chan struct{}
}

type connInfo struct {
	state http.ConnState
	since time.Time
}

// abandonAfter is how long a connection may sit without sending a request
// before Drain stops waiting for it, as net/http itself treats such a
// connection as idle after five seconds.
const abandonAfter = 5 * time.Second

// NewHandoffDrainer tracks srv's connections and returns the listener srv
// must Serve on. Call it before Serve.
func NewHandoffDrainer(srv *http.Server, ln net.Listener) (*HandoffDrainer, net.Listener) {
	d := &HandoffDrainer{srv: srv, ln: ln, conns: map[net.Conn]connInfo{}, acceptDone: make(chan struct{})}
	prev := srv.ConnState
	srv.ConnState = func(c net.Conn, s http.ConnState) {
		d.mu.Lock()
		switch s {
		case http.StateClosed, http.StateHijacked:
			delete(d.conns, c)
		default:
			d.conns[c] = connInfo{state: s, since: time.Now()}
		}
		d.mu.Unlock()
		if prev != nil {
			prev(c, s)
		}
	}
	return d, drainListener{Listener: ln, d: d}
}

type drainListener struct {
	net.Listener
	d *HandoffDrainer
}

func (l drainListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil && l.d.closing.Load() {
		l.d.acceptOnce.Do(func() { close(l.d.acceptDone) })
	}
	return c, err
}

// Drain stops accepting, waits until every connection already accepted has
// been answered, and shuts the server down. ctx bounds the whole drain, as
// it bounds Shutdown.
func (d *HandoffDrainer) Drain(ctx context.Context) error {
	d.closing.Store(true)
	_ = d.ln.Close()
	// Serve registers each accepted connection before it calls Accept again,
	// so once Accept has failed every accepted connection is tracked. If Serve
	// already returned, Accept is never called again: don't wait long for it.
	select {
	case <-d.acceptDone:
	case <-time.After(time.Second):
	case <-ctx.Done():
	}
	d.srv.SetKeepAlivesEnabled(false)
	tk := time.NewTicker(10 * time.Millisecond)
	defer tk.Stop()
	for d.busy() {
		select {
		case <-ctx.Done():
			return d.srv.Shutdown(ctx)
		case <-tk.C:
		}
	}
	return d.srv.Shutdown(ctx)
}

// busy reports whether a connection still has a request to read or answer.
func (d *HandoffDrainer) busy() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, ci := range d.conns {
		switch ci.state {
		case http.StateActive:
			return true
		case http.StateNew:
			if time.Since(ci.since) < abandonAfter {
				return true
			}
		}
	}
	return false
}
