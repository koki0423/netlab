package scenario

import (
	"context"
	"errors"
	"sync"

	"github.com/google/uuid"
)

// ControlGate serializes reservation with in-flight manual mutations. The
// initial implementation reserves the entire control plane while a scenario
// runs; read-only monitoring remains available. Every manual mutation entry
// point must hold its returned release function through the whole operation.
type ControlGate struct {
	mu             sync.Mutex
	owner, waiting string
	active         int
	changed        chan struct{}
}

func (g *ControlGate) notify() {
	if g.changed != nil {
		close(g.changed)
	}
	g.changed = make(chan struct{})
}
func (g *ControlGate) EnterManual() (func(), error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.owner != "" || g.waiting != "" {
		return nil, ErrRunConflict
	}
	g.active++
	var once sync.Once
	return func() { once.Do(func() { g.mu.Lock(); g.active--; g.notify(); g.mu.Unlock() }) }, nil
}
func (g *ControlGate) Reserve(id string) error { return g.ReserveContext(context.Background(), id) }
func (g *ControlGate) ReserveContext(ctx context.Context, id string) error {
	if _, err := uuid.Parse(id); err != nil {
		return errors.New("invalid reservation id")
	}
	if ctx == nil {
		return errors.New("context required")
	}
	g.mu.Lock()
	if g.owner == id {
		g.mu.Unlock()
		return nil
	}
	if g.owner != "" || g.waiting != "" {
		g.mu.Unlock()
		return ErrRunConflict
	}
	g.waiting = id
	for g.active > 0 {
		if g.changed == nil {
			g.changed = make(chan struct{})
		}
		changed := g.changed
		g.mu.Unlock()
		select {
		case <-ctx.Done():
			g.mu.Lock()
			if g.waiting == id {
				g.waiting = ""
				g.notify()
			}
			g.mu.Unlock()
			return ctx.Err()
		case <-changed:
		}
		g.mu.Lock()
	}
	if err := ctx.Err(); err != nil {
		g.waiting = ""
		g.notify()
		g.mu.Unlock()
		return err
	}
	g.waiting = ""
	g.owner = id
	g.notify()
	g.mu.Unlock()
	return nil
}
func (g *ControlGate) Release(id string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.owner == "" {
		return nil
	}
	if g.owner != id {
		return ErrRunConflict
	}
	g.owner = ""
	g.notify()
	return nil
}
func (g *ControlGate) Owner() string { g.mu.Lock(); defer g.mu.Unlock(); return g.owner }
