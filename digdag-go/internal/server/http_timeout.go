package server

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/treasure-data/digdag/digdag-go/internal/config"
)

// net/http's ReadTimeout includes the request body, and ReadHeaderTimeout
// starts at accept for the first request. Undertow instead starts parsing
// at the first byte and renews a separate idle limit on each I/O operation.
type timeoutListener struct {
	net.Listener
	limits *config.ListenerTimeouts
}

func (l timeoutListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &timeoutConn{Conn: conn, limits: l.limits}, nil
}

type timeoutConnKey struct{}

func newHTTPServer(next http.Handler, workers int) *http.Server {
	slots := make(chan struct{}, workers)
	return &http.Server{
		ConnState: trackHTTPPhase,
		ConnContext: func(ctx context.Context, conn net.Conn) context.Context {
			return context.WithValue(ctx, timeoutConnKey{}, conn)
		},
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			c := r.Context().Value(timeoutConnKey{}).(*timeoutConn)
			// A background EOF cancels r.Context even when the client only
			// closed its write side and is still waiting for the response.
			select {
			case slots <- struct{}{}:
				defer func() { <-slots }()
			case <-c.done:
				panic(http.ErrAbortHandler)
			}
			if !c.admit(r.ContentLength) {
				// Returning normally would send an implicit 200.
				panic(http.ErrAbortHandler)
			}
			next.ServeHTTP(w, r)
		}),
	}
}

type timeoutConn struct {
	net.Conn
	limits *config.ListenerTimeouts
	done   chan struct{}

	mu      sync.Mutex // net/http can read concurrently with response writes
	waiting bool
	aborted bool
	parseBy time.Time
	expires time.Time
	timer   *time.Timer

	// Keep read-ahead visible across net/http's StateIdle transition.
	pending   []byte
	bodyLeft  int64
	inLine    bool
	readAhead bool
}

// Admission and timeout share a clock and lock. A worker can become free
// after the deadline but before the timer callback has run.
func (c *timeoutConn) admit(length int64) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.aborted || c.expired(time.Now()) {
		return false
	}
	// Use net/http's framing decision before any content decoding.
	c.bodyLeft = length
	return true
}

// Caller holds mu. A reset and a timer can both end the same wait.
func (c *timeoutConn) abort() {
	if !c.aborted {
		c.aborted = true
		close(c.done)
	}
}

func trackHTTPPhase(conn net.Conn, state http.ConnState) {
	c := conn.(*timeoutConn)
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	switch state {
	case http.StateNew:
		c.done = make(chan struct{})
		c.waiting = true
	case http.StateIdle:
		c.waiting = len(c.pending) == 0 && !c.readAhead
		if !c.waiting {
			c.parseBy = now.Add(c.limits.RequestParse)
		}
	case http.StateActive:
		// Headers have been parsed. Body reads use only the I/O idle limit.
		c.waiting = false
		c.inLine = false
		c.readAhead = false
		c.parseBy = time.Time{}
	case http.StateClosed, http.StateHijacked:
		c.timer.Stop()
		c.expires = time.Time{}
		return
	}
	c.arm(now)
}

func (c *timeoutConn) Read(p []byte) (int, error) {
	// net/http probes for a disconnect with a one-byte buffer after
	// the body. Even a lone CR or LF counts, independent of line state.
	probe := len(p) == 1
	c.mu.Lock()
	if c.bodyLeft > 0 {
		p = p[:min(int64(len(p)), c.bodyLeft)]
	}
	if len(c.pending) > 0 {
		defer c.mu.Unlock()
		n := c.readSize(c.pending[:min(len(p), len(c.pending))], probe)
		copy(p, c.pending[:n])
		c.pending = c.pending[n:]
		if len(c.pending) == 0 {
			c.pending = nil
		}
		return n, nil
	}
	c.mu.Unlock()
	n, err := c.Conn.Read(p)
	if n == 0 {
		// net/http interrupts its own background reads with a temporary
		// read deadline. Neither that nor a clean FIN is a connection reset.
		if err != nil && err != io.EOF && !errors.Is(err, os.ErrDeadlineExceeded) {
			c.mu.Lock()
			c.abort()
			c.mu.Unlock()
		}
		return n, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	if c.waiting {
		c.waiting = false
		c.parseBy = now.Add(c.limits.RequestParse)
	}
	c.arm(now)
	size := c.readSize(p[:n], probe)
	if size < n {
		c.pending = bytes.Clone(p[size:n])
		return size, nil
	}
	return n, err
}

// Stop a read at a blank line so net/http cannot privately buffer the next
// request along with the headers or the final chunk trailer. A blank line
// inside chunk data only splits a Read; net/http still parses all framing.
// Fixed-length bodies need no scanning and cannot consume the next byte.
func (c *timeoutConn) readSize(p []byte, probe bool) int {
	if c.bodyLeft > 0 {
		c.bodyLeft -= int64(len(p))
		return len(p)
	}
	c.readAhead = probe && len(p) != 0
	for pos := 0; pos < len(p); {
		n := bytes.IndexByte(p[pos:], '\n')
		if n < 0 {
			if len(p)-pos > 1 || p[pos] != '\r' {
				c.inLine = true
			}
			break
		}
		blank := !c.inLine && (n == 0 || n == 1 && p[pos] == '\r')
		c.inLine = false
		pos += n + 1
		if blank {
			return pos
		}
	}
	return len(p)
}

func (c *timeoutConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	if n > 0 {
		c.mu.Lock()
		c.arm(time.Now())
		c.mu.Unlock()
	}
	return n, err
}

func (c *timeoutConn) expired(now time.Time) bool {
	return !c.expires.IsZero() && !now.Before(c.expires)
}

// Late I/O must not revive an expired connection while its timer is pending.
func (c *timeoutConn) arm(now time.Time) {
	if c.aborted || c.expired(now) {
		return
	}
	d := c.limits.IOIdle
	if c.waiting {
		d = min(d, c.limits.NoRequest)
	} else if !c.parseBy.IsZero() {
		d = min(d, c.parseBy.Sub(now))
	}
	c.expires = now.Add(d)
	if c.timer == nil {
		c.timer = time.AfterFunc(d, c.expire)
	} else {
		c.timer.Reset(d)
	}
}

func (c *timeoutConn) expire() {
	c.mu.Lock()
	expired := c.expired(time.Now())
	if expired {
		c.abort()
	}
	c.mu.Unlock()
	if expired {
		c.Conn.Close()
	}
}
