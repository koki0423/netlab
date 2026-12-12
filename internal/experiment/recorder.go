package experiment

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"netlab/internal/agent"
	"netlab/internal/monitor"
)

type active struct {
	experiment   Experiment
	targets      []string
	start        time.Time
	previous     map[string]previousSample
	lastSequence uint64
}
type previousSample struct {
	counters    agent.Counters
	at          time.Time
	timestampMS int64
}
type pendingEvent struct {
	target, other, kind string
	payload             any
	at                  time.Time
}
type stopRequest struct {
	id     string
	status string
	reason string
	result chan error
}

// Recorder has its own bounded work queue. A missed collector snapshot or event
// fails the recording explicitly instead of reporting a complete data set.
type Recorder struct {
	store     *Store
	collector *monitor.Collector
	mu        sync.Mutex
	active    map[string]*active
	errors    map[string]string
	events    chan pendingEvent
	stops     chan stopRequest
	done      chan struct{}
	overflow  atomic.Bool
}

func NewRecorder(s *Store, c *monitor.Collector) *Recorder {
	return &Recorder{store: s, collector: c, active: map[string]*active{}, errors: map[string]string{}, events: make(chan pendingEvent, 256), stops: make(chan stopRequest), done: make(chan struct{})}
}

func (r *Recorder) Start(name, target, mode string, metadata any) (Experiment, error) {
	return r.StartTargets(name, []string{target}, mode, metadata)
}
func (r *Recorder) StartTargets(name string, targets []string, mode string, metadata any) (Experiment, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	e, err := r.store.StartTargets(name, targets, mode, metadata)
	if err != nil {
		return e, err
	}
	r.active[e.ID] = &active{experiment: e, targets: append([]string(nil), targets...), previous: map[string]previousSample{}, start: time.Now(), lastSequence: r.collector.Current().Sequence}
	return e, nil
}
func (r *Recorder) Stop(id string) error {
	return r.finish(id, "stopped", "")
}
func (r *Recorder) Fail(id, reason string) error {
	if reason == "" {
		return errors.New("failure reason required")
	}
	return r.finish(id, "failed", reason)
}
func (r *Recorder) finish(id, status, reason string) error {
	request := stopRequest{id: id, status: status, reason: reason, result: make(chan error, 1)}
	select {
	case r.stops <- request:
	case <-r.done:
		return errors.New("recorder stopped")
	case <-time.After(5 * time.Second):
		return errors.New("recorder unavailable")
	}
	select {
	case err := <-request.result:
		return err
	case <-r.done:
		return errors.New("recorder stopped")
	case <-time.After(5 * time.Second):
		return errors.New("recorder unavailable")
	}
}
func (r *Recorder) stopLocked(id, status, reason string) error {
	a := r.active[id]
	if a == nil {
		return ErrConflict
	}
	if err := r.store.Finish(id, status, reason, time.Since(a.start)); err != nil {
		return err
	}
	delete(r.active, id)
	if status == "failed" {
		r.errors[id] = reason
	}
	return nil
}
func (r *Recorder) processEvent(event pendingEvent) {
	for _, a := range r.active {
		if event.at.Before(a.start) {
			continue
		}
		match := event.target == ""
		targets := a.targets
		if len(targets) == 0 {
			targets = []string{a.experiment.Target}
		}
		for _, target := range targets {
			if event.target == target || event.other == target {
				match = true
				break
			}
		}
		if match {
			if err := r.store.AddEvent(a.experiment.ID, event.kind, event.payload, event.at, event.at.Sub(a.start)); err != nil {
				r.fail(a, fmt.Sprintf("event storage: %v", err))
			}
		}
	}
}
func (r *Recorder) checkOverflow() {
	if r.overflow.Swap(false) {
		for _, a := range r.active {
			r.fail(a, "experiment event queue overflow")
		}
	}
}
func (r *Recorder) Error(id string) string { r.mu.Lock(); defer r.mu.Unlock(); return r.errors[id] }
func (r *Recorder) SubmitEvent(target, other, kind string, payload any) {
	e := pendingEvent{target: target, other: other, kind: kind, payload: payload, at: time.Now()}
	select {
	case r.events <- e:
	default:
		r.overflow.Store(true)
	}
}
func (r *Recorder) fail(a *active, reason string) {
	id := a.experiment.ID
	r.errors[id] = reason
	if err := r.store.Finish(id, "failed", reason, time.Since(a.start)); err != nil {
		log.Printf("experiment %s failure status: %v", id, err)
	}
	delete(r.active, id)
}
func (r *Recorder) processSnapshot(snap monitor.Snapshot) {
	for _, a := range r.active {
		if snap.ObservedAt.Before(a.start) || snap.Sequence <= a.lastSequence {
			continue
		}
		if a.lastSequence > 0 && snap.Sequence > a.lastSequence+1 {
			r.fail(a, "experiment monitoring samples were lost")
			continue
		}
		a.lastSequence = snap.Sequence
		targets := a.targets
		if len(targets) == 0 {
			targets = []string{a.experiment.Target}
		}
		if a.previous == nil {
			a.previous = map[string]previousSample{}
		}
		for _, target := range targets {
			rec := Record{Target: target, TimestampMS: snap.Timestamp.UnixMilli(), ElapsedNS: snap.ObservedAt.Sub(a.start).Nanoseconds(), Sequence: snap.Sequence, Available: snap.Available}
			for i := range snap.Samples {
				if snap.Samples[i].Interface.ID == target {
					v := snap.Samples[i]
					rec.Sample = &v
					break
				}
			}
			rec.Available = rec.Available && rec.Sample != nil
			if rec.Sample != nil && rec.Sample.Interface.Counters != nil {
				cur := *rec.Sample.Interface.Counters
				previous, havePrevious := a.previous[target]
				if !havePrevious {
					rec.Sample.Rates = monitor.Rates{}
				}
				if havePrevious && snap.ObservedAt.After(previous.at) {
					d := snap.ObservedAt.Sub(previous.at).Nanoseconds()
					rec.IntervalNS = &d
					startMS := previous.timestampMS
					rec.IntervalStartMS = &startMS
					if cur.RXBytes >= previous.counters.RXBytes && rec.Sample.Rates.RXBPS != nil {
						v := strconv.FormatUint(cur.RXBytes-previous.counters.RXBytes, 10)
						rec.RXDelta = &v
					}
					if cur.TXBytes >= previous.counters.TXBytes && rec.Sample.Rates.TXBPS != nil {
						v := strconv.FormatUint(cur.TXBytes-previous.counters.TXBytes, 10)
						rec.TXDelta = &v
					}
				}
				a.previous[target] = previousSample{counters: cur, at: snap.ObservedAt, timestampMS: snap.Timestamp.UnixMilli()}
			} else {
				delete(a.previous, target)
			}
			if err := r.store.AddSample(a.experiment.ID, rec); err != nil {
				r.fail(a, fmt.Sprintf("sample storage: %v", err))
				break
			}
		}
	}
}
func (r *Recorder) Run(ctx context.Context) {
	defer close(r.done)
	_, ch, unsubscribe := r.collector.Subscribe()
	defer unsubscribe()
	for {
		select {
		case <-ctx.Done():
			r.mu.Lock()
			for _, a := range r.active {
				r.fail(a, "Web process stopped while recording")
			}
			r.mu.Unlock()
			return
		case event := <-r.events:
			r.mu.Lock()
			r.checkOverflow()
			r.processEvent(event)
			r.mu.Unlock()
		case req := <-r.stops:
			r.mu.Lock()
			r.checkOverflow()
			for drain := true; drain; {
				select {
				case event := <-r.events:
					r.processEvent(event)
				default:
					drain = false
				}
			}
			r.checkOverflow()
			select {
			case snap := <-ch:
				r.processSnapshot(snap)
			default:
			}
			// Current also covers a sample published between the channel drain and stop.
			r.processSnapshot(r.collector.Current())
			err := r.stopLocked(req.id, req.status, req.reason)
			r.mu.Unlock()
			req.result <- err
		case snap := <-ch:
			r.mu.Lock()
			r.checkOverflow()
			r.processSnapshot(snap)
			r.mu.Unlock()
		}
	}
}
