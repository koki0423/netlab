package scenario

import (
	"context"
	"errors"
	"fmt"
	"math"
	"reflect"
	"sync"
	"time"

	"github.com/google/uuid"
	"netlab/internal/domain"
)

var ErrRunConflict = errors.New("another scenario is active or recovery is required")
var ErrRunNotFound = errors.New("scenario run not found")
var errStopRequested = errors.New("scenario stop requested")

// Bindings identify the two actual bridge ports. Endpoint targets are specified
// directly in each event. They are validated by the backend before use.
type Bindings struct {
	PortA string `json:"port_a,omitempty"`
	PortB string `json:"port_b,omitempty"`
}
type EventResult struct {
	Index       int    `json:"index"`
	ScheduledMS int64  `json:"scheduled_ms"`
	StartedMS   int64  `json:"started_ms"`
	ElapsedNS   int64  `json:"elapsed_ns"`
	DelayNS     int64  `json:"delay_ns"`
	FinishedMS  int64  `json:"finished_ms"`
	Outcome     string `json:"outcome"`
	Error       string `json:"error,omitempty"`
}
type Run struct {
	ID           string        `json:"id"`
	User         string        `json:"user"`
	Scenario     Scenario      `json:"scenario"`
	Bindings     Bindings      `json:"bindings"`
	Status       string        `json:"status"`
	StartedMS    int64         `json:"started_ms"`
	FinishedMS   int64         `json:"finished_ms,omitempty"`
	ActiveIndex  int           `json:"active_index"`
	CommitIntent bool          `json:"commit_intent,omitempty"`
	Results      []EventResult `json:"results"`
	Error        string        `json:"error,omitempty"`
}

// RunJournal must atomically and durably replace the complete run record.
type RunJournal interface {
	LoadRun() (Run, error)
	SaveRun(Run) error
}

// ExecutionBackend must durably reserve all targets and their original state
// before Prepare returns. Restore and Release must be idempotent after a crash,
// including a crash partway through Prepare, Apply, Restore, or Release.
// Apply must write its own recovery intent before mutating kernel state.
type ExecutionBackend interface {
	Prepare(context.Context, string, string, Scenario, Bindings) error
	Apply(context.Context, string, int, Event) error
	// mayHaveMutated is false only if no Apply intent was ever recorded.
	Restore(context.Context, string, bool) error
	Release(context.Context, string, bool) error
	// Finalize may release the control fence only after terminal state is durable.
	Finalize(context.Context, string) error
}

// DefinitionValidator rejects unsupported modes before a run is accepted.
type DefinitionValidator interface {
	ValidateDefinition(Scenario, Bindings) error
}

type Engine struct {
	mu         sync.Mutex
	journal    RunJournal
	backend    ExecutionBackend
	limits     domain.Limits
	parent     context.Context
	run        Run
	cancel     context.CancelCauseFunc
	done       chan struct{}
	running    bool
	heartbeats chan struct{}
}

func cloneRun(r Run) Run {
	r.Scenario.Events = append([]Event(nil), r.Scenario.Events...)
	for i := range r.Scenario.Events {
		if p := r.Scenario.Events[i].Profile.RateBPS; p != nil {
			v := *p
			r.Scenario.Events[i].Profile.RateBPS = &v
		}
	}
	if r.Scenario.RestoreOnFinish != nil {
		v := *r.Scenario.RestoreOnFinish
		r.Scenario.RestoreOnFinish = &v
	}
	r.Results = append([]EventResult(nil), r.Results...)
	return r
}
func terminal(status string) bool {
	return status == "completed" || status == "cancelled" || status == "failed"
}
func validateRunRecord(r Run) error {
	if _, err := uuid.Parse(r.ID); err != nil {
		return errors.New("invalid run id")
	}
	if r.User == "" || len(r.User) > 64 {
		return errors.New("invalid run user")
	}
	if err := r.Scenario.Validate(domain.Limits{MaxDelayMS: math.MaxFloat64, MaxLimitPackets: int(^uint(0) >> 1)}); err != nil {
		return err
	}
	if r.Scenario.Mode == "endpoint" && (r.Bindings.PortA != "" || r.Bindings.PortB != "") {
		return errors.New("invalid endpoint bindings")
	}
	if r.Scenario.Mode == "inline_bridge" && (r.Bindings.PortA == "" || r.Bindings.PortB == "" || r.Bindings.PortA == r.Bindings.PortB || len(r.Bindings.PortA) > 256 || len(r.Bindings.PortB) > 256) {
		return errors.New("invalid bridge bindings")
	}
	switch r.Status {
	case "preparing", "running", "applying", "restoring", "committing", "degraded", "completed", "failed", "cancelled":
	default:
		return errors.New("invalid run status")
	}
	if r.ActiveIndex < -1 || r.ActiveIndex >= len(r.Scenario.Events) || len(r.Results) > len(r.Scenario.Events) {
		return errors.New("invalid event index")
	}
	if (r.Status == "running" || r.Status == "applying" || r.Status == "committing" || r.Status == "completed") && r.StartedMS <= 0 {
		return errors.New("missing start time")
	}
	for i, result := range r.Results {
		if result.Index != i || result.ScheduledMS != r.Scenario.Events[i].AtMS || result.StartedMS <= 0 || result.ElapsedNS < 0 {
			return errors.New("invalid event result")
		}
		if result.ElapsedNS < result.ScheduledMS*int64(time.Millisecond) || result.DelayNS != result.ElapsedNS-result.ScheduledMS*int64(time.Millisecond) {
			return errors.New("invalid event timing")
		}
		switch result.Outcome {
		case "applying":
			if i != len(r.Results)-1 || result.FinishedMS != 0 {
				return errors.New("invalid active event")
			}
		case "applied", "failed":
			if result.FinishedMS <= 0 {
				return errors.New("missing event completion time")
			}
		default:
			return errors.New("invalid event outcome")
		}
	}
	if r.Status == "applying" && (len(r.Results) == 0 || r.ActiveIndex != len(r.Results)-1 || r.Results[len(r.Results)-1].Outcome != "applying") {
		return errors.New("inconsistent active event")
	}
	if r.Status == "committing" && (*r.Scenario.RestoreOnFinish || len(r.Results) != len(r.Scenario.Events)) {
		return errors.New("invalid commit intent")
	}
	if r.Status == "preparing" && (len(r.Results) != 0 || r.ActiveIndex != -1) {
		return errors.New("invalid preparation state")
	}
	if r.Status == "committing" || r.Status == "completed" || r.CommitIntent {
		if len(r.Results) != len(r.Scenario.Events) {
			return errors.New("incomplete successful run")
		}
		for _, result := range r.Results {
			if result.Outcome != "applied" {
				return errors.New("unsuccessful committed event")
			}
		}
	}
	if r.CommitIntent && (*r.Scenario.RestoreOnFinish || (r.Status != "committing" && r.Status != "degraded" && r.Status != "completed")) {
		return errors.New("invalid committed state")
	}
	if r.Status == "committing" && !r.CommitIntent {
		return errors.New("missing commit intent")
	}
	return nil
}

// OpenEngine restores any interrupted run before accepting another one. A
// failed recovery returns the engine and an error; its state stays degraded.
func OpenEngine(ctx context.Context, j RunJournal, b ExecutionBackend, limits domain.Limits) (*Engine, error) {
	if ctx == nil || j == nil || b == nil {
		return nil, errors.New("invalid scenario engine dependencies")
	}
	r, err := j.LoadRun()
	if err != nil {
		return nil, err
	}
	e := &Engine{journal: j, backend: b, limits: limits, parent: ctx, run: cloneRun(r)}
	if r.ID == "" {
		return e, nil
	}
	if err = validateRunRecord(r); err != nil {
		return nil, fmt.Errorf("invalid recovery record: %w", err)
	}
	if err = r.Scenario.Validate(limits); err != nil {
		return nil, fmt.Errorf("invalid recovery scenario: %w", err)
	}
	if terminal(r.Status) {
		if err = b.Finalize(ctx, r.ID); err != nil {
			e.run.Status = "degraded"
			e.run.Error = "finalize: " + err.Error()
			_ = j.SaveRun(cloneRun(e.run))
			return e, err
		}
		return e, nil
	}
	if r.CommitIntent {
		if err = b.Release(ctx, r.ID, true); err != nil {
			e.run.Status = "degraded"
			e.run.Error = err.Error()
			_ = j.SaveRun(cloneRun(e.run))
			return e, err
		}
		e.run.Status = "completed"
		e.run.FinishedMS = time.Now().UTC().UnixMilli()
		if err = j.SaveRun(cloneRun(e.run)); err != nil {
			return e, err
		}
		if err = b.Finalize(ctx, r.ID); err != nil {
			e.run.Status = "degraded"
			e.run.Error = "finalize: " + err.Error()
			_ = j.SaveRun(cloneRun(e.run))
			return e, err
		}
		return e, nil
	}
	if err = e.recover(ctx, "interrupted by agent restart", "failed"); err != nil {
		return e, err
	}
	return e, nil
}
func (e *Engine) save() error { return e.journal.SaveRun(cloneRun(e.run)) }
func (e *Engine) Status() Run { e.mu.Lock(); defer e.mu.Unlock(); return cloneRun(e.run) }
func (e *Engine) Start(s Scenario, b Bindings) (Run, error) {
	return e.StartAs("scenario", s, b)
}
func (e *Engine) StartAs(user string, s Scenario, b Bindings) (Run, error) {
	return e.StartAsWithLease(user, s, b, 0)
}

// StartAsWithLease requires Agent-side Web heartbeats when lease is positive.
func (e *Engine) StartAsWithLease(user string, s Scenario, b Bindings, lease time.Duration) (Run, error) {
	return e.StartAsWithID(user, s, b, lease, uuid.NewString())
}

// StartAsWithID makes a retry of the most recent identical request idempotent.
func (e *Engine) StartAsWithID(user string, s Scenario, b Bindings, lease time.Duration, id string) (Run, error) {
	if _, err := uuid.Parse(id); err != nil {
		return Run{}, errors.New("invalid run id")
	}
	if user == "" || len(user) > 64 {
		return Run{}, errors.New("invalid user")
	}
	if err := s.Validate(e.limits); err != nil {
		return Run{}, err
	}
	if s.Mode == "inline_bridge" && (b.PortA == "" || b.PortB == "" || b.PortA == b.PortB) {
		return Run{}, errors.New("two distinct bridge ports are required")
	}
	if s.Mode == "endpoint" && (b.PortA != "" || b.PortB != "") {
		return Run{}, errors.New("endpoint does not accept bridge bindings")
	}
	if lease < 0 || (lease > 0 && (lease < time.Second || lease > time.Minute)) {
		return Run{}, errors.New("invalid heartbeat lease")
	}
	if validator, ok := e.backend.(DefinitionValidator); ok {
		if err := validator.ValidateDefinition(s, b); err != nil {
			return Run{}, err
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.parent.Err() != nil {
		return Run{}, e.parent.Err()
	}
	if e.run.ID == id {
		if e.run.User == user && reflect.DeepEqual(e.run.Scenario, s) && e.run.Bindings == b {
			return cloneRun(e.run), nil
		}
		return Run{}, ErrRunConflict
	}
	if e.running || (e.run.ID != "" && !terminal(e.run.Status)) {
		return Run{}, ErrRunConflict
	}
	r := Run{ID: id, User: user, Scenario: s, Bindings: b, Status: "preparing", ActiveIndex: -1, Results: []EventResult{}}
	old := e.run
	e.run = cloneRun(r)
	if err := e.save(); err != nil {
		e.run = old
		return Run{}, err
	}
	ctx, cancel := context.WithCancelCause(e.parent)
	e.cancel = cancel
	e.done = make(chan struct{})
	e.running = true
	if lease > 0 {
		e.heartbeats = make(chan struct{}, 1)
		go e.watchLease(ctx, cancel, e.heartbeats, lease)
	} else {
		e.heartbeats = nil
	}
	go e.execute(ctx)
	return cloneRun(e.run), nil
}
func (e *Engine) watchLease(ctx context.Context, cancel context.CancelCauseFunc, heartbeats <-chan struct{}, lease time.Duration) {
	timer := time.NewTimer(lease)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			cancel(nil)
			return
		case <-heartbeats:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer.Reset(lease)
		}
	}
}
func (e *Engine) Heartbeat(id, user string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.run.ID != id || e.run.User != user {
		return ErrRunNotFound
	}
	if !e.running || e.heartbeats == nil {
		return ErrRunConflict
	}
	select {
	case e.heartbeats <- struct{}{}:
	default:
	}
	return nil
}
func (e *Engine) Stop(ctx context.Context, id string) (Run, error) {
	e.mu.Lock()
	if e.run.ID != id {
		e.mu.Unlock()
		return Run{}, ErrRunNotFound
	}
	if !e.running {
		r := cloneRun(e.run)
		e.mu.Unlock()
		return r, nil
	}
	cancel, done := e.cancel, e.done
	e.mu.Unlock()
	cancel(errStopRequested)
	select {
	case <-ctx.Done():
		return Run{}, ctx.Err()
	case <-done:
		return e.Status(), nil
	}
}

// RetryRecovery never resumes a schedule; it retries only its durable decision.
func (e *Engine) RetryRecovery(ctx context.Context, id string) (Run, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.run.ID != id {
		return Run{}, ErrRunNotFound
	}
	if e.running || e.run.Status != "degraded" {
		return cloneRun(e.run), ErrRunConflict
	}
	if e.run.CommitIntent {
		if err := e.backend.Release(ctx, id, true); err != nil {
			return cloneRun(e.run), err
		}
		e.run.Status = "completed"
		e.run.FinishedMS = time.Now().UTC().UnixMilli()
		if err := e.save(); err != nil {
			e.run.Status = "degraded"
			e.run.Error = "persist completion: " + err.Error()
			return cloneRun(e.run), err
		}
		if err := e.backend.Finalize(ctx, id); err != nil {
			e.run.Status = "degraded"
			e.run.Error = "finalize: " + err.Error()
			_ = e.save()
			return cloneRun(e.run), err
		}
		return cloneRun(e.run), nil
	}
	err := e.recover(ctx, "manual recovery", "failed")
	return cloneRun(e.run), err
}
func (e *Engine) execute(ctx context.Context) {
	defer func() {
		e.mu.Lock()
		e.running = false
		if e.cancel != nil {
			e.cancel(nil)
		}
		e.cancel = nil
		e.heartbeats = nil
		close(e.done)
		e.mu.Unlock()
	}()
	e.mu.Lock()
	id, user, s, b := e.run.ID, e.run.User, e.run.Scenario, e.run.Bindings
	e.mu.Unlock()
	if err := e.backend.Prepare(ctx, id, user, s, b); err != nil {
		e.endWithRecovery(ctx, fmt.Errorf("prepare: %w", err))
		return
	}
	if ctx.Err() != nil {
		e.endWithRecovery(ctx, ctx.Err())
		return
	}
	start := time.Now()
	e.mu.Lock()
	e.run.StartedMS = start.UTC().UnixMilli()
	e.run.Status = "running"
	err := e.save()
	e.mu.Unlock()
	if err != nil {
		e.endWithRecovery(ctx, fmt.Errorf("journal: %w", err))
		return
	}
	for index, event := range s.Events {
		wait := time.Until(start.Add(time.Duration(event.AtMS) * time.Millisecond))
		if wait > 0 {
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				e.endWithRecovery(ctx, ctx.Err())
				return
			case <-timer.C:
			}
		}
		if ctx.Err() != nil {
			e.endWithRecovery(ctx, ctx.Err())
			return
		}
		at := time.Now()
		elapsed := at.Sub(start)
		res := EventResult{Index: index, ScheduledMS: event.AtMS, StartedMS: at.UTC().UnixMilli(), ElapsedNS: elapsed.Nanoseconds(), DelayNS: (elapsed - time.Duration(event.AtMS)*time.Millisecond).Nanoseconds(), Outcome: "applying"}
		e.mu.Lock()
		e.run.Status = "applying"
		e.run.ActiveIndex = index
		e.run.Results = append(e.run.Results, res)
		err = e.save()
		e.mu.Unlock()
		if err != nil {
			e.endWithRecovery(ctx, fmt.Errorf("journal: %w", err))
			return
		}
		applyErr := e.backend.Apply(ctx, id, index, event)
		e.mu.Lock()
		last := len(e.run.Results) - 1
		e.run.Results[last].FinishedMS = time.Now().UTC().UnixMilli()
		if applyErr != nil {
			e.run.Results[last].Outcome = "failed"
			e.run.Results[last].Error = applyErr.Error()
		} else {
			e.run.Results[last].Outcome = "applied"
		}
		e.run.Status = "running"
		e.run.ActiveIndex = -1
		err = e.save()
		e.mu.Unlock()
		if applyErr != nil {
			e.endWithRecovery(ctx, fmt.Errorf("event: %w", applyErr))
			return
		}
		if err != nil {
			e.endWithRecovery(ctx, fmt.Errorf("journal: %w", err))
			return
		}
	}
	wait := time.Until(start.Add(time.Duration(s.DurationMS) * time.Millisecond))
	if wait > 0 {
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			e.endWithRecovery(ctx, ctx.Err())
			return
		case <-timer.C:
		}
	}
	if ctx.Err() != nil {
		e.endWithRecovery(ctx, ctx.Err())
		return
	}
	if *s.RestoreOnFinish {
		e.end("completed", "")
		return
	}
	e.mu.Lock()
	e.run.Status = "committing"
	e.run.CommitIntent = true
	err = e.save()
	e.mu.Unlock()
	if err != nil {
		// The commit decision may have reached disk before a later sync failed.
		// Keep the reservation until restart can resolve the durable intent.
		e.setDegraded("persist commit intent: " + err.Error())
		return
	}
	cleanup, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err = e.backend.Release(cleanup, id, true); err != nil {
		e.setDegraded("commit: " + err.Error())
		return
	}
	e.mu.Lock()
	e.run.Status = "completed"
	e.run.FinishedMS = time.Now().UTC().UnixMilli()
	if err = e.save(); err != nil {
		e.run.Status = "degraded"
		e.run.Error = "persist completion: " + err.Error()
		e.mu.Unlock()
		return
	}
	if err = e.backend.Finalize(cleanup, id); err != nil {
		e.run.Status = "degraded"
		e.run.Error = "finalize: " + err.Error()
		_ = e.save()
	}
	e.mu.Unlock()
}
func (e *Engine) endWithRecovery(ctx context.Context, err error) {
	status := "failed"
	message := err.Error()
	if ctx.Err() != nil {
		status = "cancelled"
		if context.Cause(ctx) == errStopRequested && errors.Is(err, context.Canceled) {
			message = ""
		}
	}
	e.end(status, message)
}
func (e *Engine) end(status, message string) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	e.mu.Lock()
	defer e.mu.Unlock()
	_ = e.recover(ctx, message, status)
}
func (e *Engine) recover(ctx context.Context, message, status string) error {
	e.run.Status = "restoring"
	e.run.Error = message
	saveErr := e.save()
	if message != "" {
		message += "; "
	}
	if err := e.backend.Restore(ctx, e.run.ID, len(e.run.Results) > 0); err != nil {
		e.run.Status = "degraded"
		e.run.Error = message + "restore: " + err.Error()
		_ = e.save()
		return err
	}
	if err := e.backend.Release(ctx, e.run.ID, false); err != nil {
		e.run.Status = "degraded"
		e.run.Error = message + "release: " + err.Error()
		_ = e.save()
		return err
	}
	e.run.Status = status
	e.run.FinishedMS = time.Now().UTC().UnixMilli()
	if err := e.save(); err != nil {
		e.run.Status = "degraded"
		e.run.Error = "persist recovery: " + err.Error()
		return err
	}
	if err := e.backend.Finalize(ctx, e.run.ID); err != nil {
		e.run.Status = "degraded"
		e.run.Error = "finalize: " + err.Error()
		_ = e.save()
		return err
	}
	return saveErr
}
func (e *Engine) setDegraded(message string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.run.Status = "degraded"
	e.run.Error = message
	_ = e.save()
}
