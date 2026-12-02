package cdp

import (
	"context"
	"errors"
	"strings"
	"sync"
)

// Pool caches persistent CDP WebSocket connections keyed by WebSocket URL.
type Pool struct {
	mu    sync.Mutex
	conns map[string]*Conn
}

// NewPool creates an empty CDP connection pool.
func NewPool() *Pool {
	return &Pool{
		conns: make(map[string]*Conn),
	}
}

// GetOrConnect returns an existing open connection for wsURL, or dials a new one.
func (p *Pool) GetOrConnect(ctx context.Context, wsURL string) (*Conn, error) {
	wsURL = strings.TrimSpace(wsURL)
	if wsURL == "" {
		return nil, errors.New("cdp: empty websocket URL")
	}

	p.mu.Lock()
	if p.conns != nil {
		if c, ok := p.conns[wsURL]; ok {
			if !c.IsClosed() {
				p.mu.Unlock()
				return c, nil
			}
			delete(p.conns, wsURL)
		}
	}
	p.mu.Unlock()

	c, err := Connect(ctx, wsURL)
	if err != nil {
		return nil, err
	}

	p.mu.Lock()
	if p.conns == nil {
		p.conns = make(map[string]*Conn)
	}
	if existing, ok := p.conns[wsURL]; ok && !existing.IsClosed() {
		p.mu.Unlock()
		_ = c.Close()
		return existing, nil
	}
	p.conns[wsURL] = c
	p.mu.Unlock()
	return c, nil
}

// Invalidate removes and closes any cached connection for wsURL.
func (p *Pool) Invalidate(wsURL string) {
	wsURL = strings.TrimSpace(wsURL)
	p.mu.Lock()
	c, ok := p.conns[wsURL]
	if ok {
		delete(p.conns, wsURL)
	}
	p.mu.Unlock()
	if ok && c != nil {
		_ = c.Close()
	}
}

// CloseAll closes and removes all cached connections in the pool.
func (p *Pool) CloseAll() error {
	p.mu.Lock()
	conns := make([]*Conn, 0, len(p.conns))
	for k, c := range p.conns {
		if c != nil {
			conns = append(conns, c)
		}
		delete(p.conns, k)
	}
	p.mu.Unlock()

	var errs []error
	for _, c := range conns {
		if err := c.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
