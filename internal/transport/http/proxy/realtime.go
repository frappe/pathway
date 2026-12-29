package proxy

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"sync"
	"time"
)

// Why the gateway ended a realtime session itself, for the access line.
const (
	reasonMaxDuration = "realtime session reached realtime_max_duration"
	reasonDraining    = "gateway draining"
	reasonClientIdle  = "client stopped reading the realtime session"
)

func (p *Proxy) realtimeMaxDuration() time.Duration {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.opts.RealtimeMaxDuration
}

func (p *Proxy) RealtimeWG() *sync.WaitGroup { return &p.rtWG }

func (p *Proxy) trackRealtime(upstream io.ReadWriteCloser, cut context.CancelCauseFunc, tick func()) *realtimeSession {
	session := &realtimeSession{ReadWriteCloser: upstream, takeWithin: p.readTimeout(), done: make(chan struct{})}
	// Started by each read that brings bytes, stopped by the next: see Read. The reason and the
	// cut are both set before anything closes, since the first close lets the hop read them.
	session.taking = time.AfterFunc(session.takeWithin, func() {
		session.keepReason(reasonClientIdle)
		cut(errClientIdle)
		_ = session.Close()
	})
	session.taking.Stop()
	session.onClose = func() {
		p.rtMu.Lock()
		delete(p.rt, session)
		p.rtMu.Unlock()
	}
	p.rtMu.Lock()
	if p.rtClosed {
		p.rtMu.Unlock()
		session.end(reasonDraining)
		return session
	}
	p.rt[session] = struct{}{}
	p.rtMu.Unlock()
	if limit := p.realtimeMaxDuration(); limit > 0 {
		session.mu.Lock()
		if !session.closed {
			session.timer = time.AfterFunc(limit, func() { session.end(reasonMaxDuration) })
		}
		session.mu.Unlock()
	}
	if tick != nil {
		p.mu.RLock()
		interval := p.opts.RealtimeTick
		p.mu.RUnlock()
		if interval > 0 {
			go session.every(interval, tick)
		}
	}
	return session
}

// every calls tick at each interval the session is still open.
func (s *realtimeSession) every(interval time.Duration, tick func()) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-s.done:
			return
		case <-ticker.C:
			tick()
		}
	}
}

// CloseRealtime ends every open session and waits for each to be metered. Run once the servers
// have shut down: Shutdown neither closes nor waits for a hijacked connection.
func (p *Proxy) CloseRealtime() {
	p.rtMu.Lock()
	p.rtClosed = true
	active := make([]*realtimeSession, 0, len(p.rt))
	for session := range p.rt {
		active = append(active, session)
	}
	p.rtMu.Unlock()
	for _, session := range active {
		session.end(reasonDraining)
	}
	p.rtWG.Wait()
}

// realtimeSession is both sides of one upgraded connection: the upstream's, which ReverseProxy
// reads and writes through it, and the client's once it is hijacked. Closing the upstream alone
// leaves the handler blocked on a client that stopped reading — its slot held and nothing metered —
// so a session closes both.
type realtimeSession struct {
	io.ReadWriteCloser
	// taking runs while the client has bytes to take, for takeWithin at most.
	taking     *time.Timer
	takeWithin time.Duration
	done       chan struct{} // closed with the session

	mu      sync.Mutex
	timer   *time.Timer
	client  net.Conn
	onClose func()
	closed  bool
	reason  string
}

// Read hands on what the upstream sent and starts the client's clock on taking it; ReverseProxy
// asks for more only once they have. A client that takes nothing for the read timeout is let go
// like one that stopped reading any other response. A silent upstream is never cut: a session
// nobody is speaking into is not a stalled one.
func (s *realtimeSession) Read(p []byte) (int, error) {
	s.taking.Stop()
	n, err := s.ReadWriteCloser.Read(p)
	if n > 0 && err == nil {
		s.taking.Reset(s.takeWithin)
	}
	return n, err
}

// attach gives the session the client's side. A session ended between the 101 and the hijack
// takes the client with it.
func (s *realtimeSession) attach(client net.Conn) {
	s.mu.Lock()
	s.client = client
	closed := s.closed
	s.mu.Unlock()
	if closed {
		_ = client.Close()
	}
}

// end closes a session the gateway ends itself, and keeps why.
func (s *realtimeSession) end(reason string) {
	s.keepReason(reason)
	_ = s.Close()
}

// keepReason records why the gateway is ending a session that is not over yet.
func (s *realtimeSession) keepReason(reason string) {
	s.mu.Lock()
	if !s.closed {
		s.reason = reason
	}
	s.mu.Unlock()
}

// endedBy is why the gateway ended the session, blank when either side did.
func (s *realtimeSession) endedBy() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reason
}

// CloseWrite keeps the half-close ReverseProxy passes on when the client finishes sending.
func (s *realtimeSession) CloseWrite() error {
	if upstream, ok := s.ReadWriteCloser.(interface{ CloseWrite() error }); ok {
		return upstream.CloseWrite()
	}
	return errors.ErrUnsupported
}

func (s *realtimeSession) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	close(s.done)
	s.taking.Stop()
	if s.timer != nil {
		s.timer.Stop()
	}
	client := s.client
	s.mu.Unlock()
	err := s.ReadWriteCloser.Close()
	if client != nil {
		_ = client.Close()
	}
	s.onClose()
	return err
}

// clientSide hands a session the client's connection as ReverseProxy hijacks it.
type clientSide struct {
	http.ResponseWriter
	taken func(net.Conn)
}

func (c clientSide) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, buffered, err := http.NewResponseController(c.ResponseWriter).Hijack()
	if err == nil {
		c.taken(conn)
	}
	return conn, buffered, err
}

func (c clientSide) Unwrap() http.ResponseWriter { return c.ResponseWriter }
