// Package monitor samples the agent once and distributes snapshots to subscribers.
package monitor

import (
	"context"
	"log"
	"sync"
	"time"

	"netlab/internal/agent"
	"netlab/internal/metrics"
)

type Rates struct {
	RXBPS *float64 `json:"rx_bps"`
	TXBPS *float64 `json:"tx_bps"`
	RXPPS *float64 `json:"rx_pps"`
	TXPPS *float64 `json:"tx_pps"`
}
type Sample struct {
	Interface agent.Interface `json:"interface"`
	Rates     Rates           `json:"rates"`
}
type Snapshot struct {
	Sequence  uint64    `json:"sequence"`
	Timestamp time.Time `json:"timestamp"`
	// ObservedAt retains the monotonic component for in-process recorders.
	ObservedAt time.Time `json:"-"`
	Available  bool      `json:"available"`
	Samples    []Sample  `json:"samples"`
}
type Reader func(context.Context) ([]agent.Interface, error)
type Collector struct {
	mu        sync.Mutex
	read      Reader
	interval  time.Duration
	current   Snapshot
	history   []Snapshot
	subs      map[chan Snapshot]struct{}
	previous  map[string]agent.Counters
	last      time.Time
	now       func() time.Time
	lastError string
}

func New(read Reader, interval time.Duration) *Collector {
	return &Collector{read: read, interval: interval, subs: make(map[chan Snapshot]struct{}), previous: make(map[string]agent.Counters), current: Snapshot{Samples: []Sample{}}, now: time.Now}
}
func (c *Collector) Run(ctx context.Context) {
	c.sample(ctx)
	ticker := time.NewTicker(c.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			c.sample(ctx)
		}
	}
}
func (c *Collector) sample(ctx context.Context) {
	deadline, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	links, err := c.read(deadline)
	now := c.now()
	c.mu.Lock()
	defer c.mu.Unlock()
	if err != nil && err.Error() != c.lastError {
		log.Printf("agent observation unavailable: %v", err)
		c.lastError = err.Error()
	}
	if err == nil && c.lastError != "" {
		log.Print("agent observation recovered")
		c.lastError = ""
	}
	next := Snapshot{Sequence: c.current.Sequence + 1, Timestamp: now.UTC(), ObservedAt: now, Available: err == nil, Samples: make([]Sample, 0, len(links))}
	if err == nil {
		newPrevious := make(map[string]agent.Counters, len(links))
		for _, link := range links {
			s := Sample{Interface: link}
			if link.Counters != nil {
				newPrevious[link.ID] = *link.Counters
				if prev, ok := c.previous[link.ID]; ok && !c.last.IsZero() {
					d := now.Sub(c.last)
					s.Rates.RXBPS = metrics.Rate(prev.RXBytes, link.Counters.RXBytes, d)
					s.Rates.TXBPS = metrics.Rate(prev.TXBytes, link.Counters.TXBytes, d)
					s.Rates.RXPPS = packets(prev.RXPackets, link.Counters.RXPackets, d)
					s.Rates.TXPPS = packets(prev.TXPackets, link.Counters.TXPackets, d)
				}
			}
			next.Samples = append(next.Samples, s)
		}
		c.previous = newPrevious
		c.last = now
	} else {
		c.previous = make(map[string]agent.Counters)
		c.last = time.Time{}
	}
	c.current = next
	c.history = append(c.history, next)
	if len(c.history) > 300 {
		c.history = append([]Snapshot(nil), c.history[len(c.history)-300:]...)
	}
	for ch := range c.subs {
		select {
		case ch <- next:
		default:
			select {
			case <-ch:
			default:
			}
			select {
			case ch <- next:
			default:
			}
		}
	}
}
func packets(prev, next uint64, d time.Duration) *float64 {
	v := metrics.Rate(prev, next, d)
	if v != nil {
		*v /= 8
	}
	return v
}
func (c *Collector) Current() Snapshot { c.mu.Lock(); defer c.mu.Unlock(); return c.current }
func (c *Collector) History() []Snapshot {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]Snapshot(nil), c.history...)
}
func (c *Collector) Subscribe() (Snapshot, <-chan Snapshot, func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	ch := make(chan Snapshot, 1)
	c.subs[ch] = struct{}{}
	return c.current, ch, func() { c.mu.Lock(); defer c.mu.Unlock(); delete(c.subs, ch) }
}
