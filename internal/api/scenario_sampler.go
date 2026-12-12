package api

import (
	"context"
	"errors"
	"fmt"
	"time"

	"netlab/internal/agent"
	"netlab/internal/experiment"
	"netlab/internal/monitor"
	"netlab/internal/scenario"
)

type scenarioSampleResult struct {
	incomplete    bool
	err           error
	lastElapsedNS int64
}

// sampleScenario observes the Agent independently of the Web UI and of the
// experiment collector. Recorded elapsed time uses the Web monotonic clock,
// anchored to the Agent's wall-clock start time, so cross-process alignment is approximate.
func (s *Server) sampleScenario(ctx context.Context, run scenario.Run) (result scenarioSampleResult) {
	var lastElapsed int64
	defer func() { result.lastElapsedNS = lastElapsed }()
	targets, err := scenarioTargets(run.Scenario, run.Bindings)
	if err != nil {
		return scenarioSampleResult{err: err}
	}
	interval := time.Duration(run.Scenario.SamplingIntervalMS) * time.Millisecond
	reader := func(ctx context.Context) ([]agent.Interface, error) {
		response, err := s.invoke(ctx, agent.Request{Method: "interfaces"})
		if err != nil {
			return nil, err
		}
		if response.Interfaces == nil {
			return nil, errors.New("Agent returned no interfaces")
		}
		return response.Interfaces, nil
	}
	collector := monitor.New(reader, interval)
	_, ch, unsubscribe := collector.Subscribe()
	defer unsubscribe()
	localCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); collector.Run(localCtx) }()
	defer func() { cancel(); <-done }()
	start := time.Now().Add(-time.Since(time.UnixMilli(run.StartedMS)))
	var previous time.Time
	var sequence uint64
	incomplete := false
	for {
		select {
		case <-ctx.Done():
			return scenarioSampleResult{incomplete: incomplete}
		case snap := <-ch:
			if ctx.Err() != nil {
				return scenarioSampleResult{incomplete: incomplete}
			}
			if sequence > 0 && snap.Sequence != sequence+1 {
				return scenarioSampleResult{incomplete: true, err: errors.New("scenario samples were lost")}
			}
			sequence = snap.Sequence
			elapsed := snap.ObservedAt.Sub(start)
			if elapsed < 0 {
				elapsed = 0
				incomplete = true
			}
			// A late poll must not present post-scenario observations as part
			// of the run. Stop collecting at its declared duration even when
			// the Agent's terminal status has not yet reached the watcher.
			if run.Scenario.DurationMS > 0 && elapsed >= time.Duration(run.Scenario.DurationMS)*time.Millisecond {
				if previous.IsZero() || elapsed-time.Duration(run.Scenario.DurationMS)*time.Millisecond > 2*interval || (run.Scenario.DurationMS*int64(time.Millisecond)-previous.Sub(start).Nanoseconds()) > int64(2*interval) {
					incomplete = true
				}
				return scenarioSampleResult{incomplete: incomplete}
			}
			if previous.IsZero() {
				if elapsed > 2*interval {
					incomplete = true
				}
			} else if snap.ObservedAt.Sub(previous) > 2*interval {
				incomplete = true
			}
			previous = snap.ObservedAt
			byID := map[string]monitor.Sample{}
			for _, sample := range snap.Samples {
				byID[sample.Interface.ID] = sample
			}
			selected := make([]monitor.Sample, 0, len(targets))
			available := snap.Available
			for _, target := range targets {
				sample, ok := byID[target]
				if !ok {
					available = false
					continue
				}
				selected = append(selected, sample)
			}
			item := experiment.ScenarioSample{Sequence: snap.Sequence, TimestampMS: snap.Timestamp.UnixMilli(), ElapsedNS: elapsed.Nanoseconds(), Available: available, Samples: selected}
			if err = s.experiments.AddScenarioSample(run.ID, item); err != nil {
				return scenarioSampleResult{incomplete: true, err: fmt.Errorf("scenario sample storage: %w", err)}
			}
			lastElapsed = item.ElapsedNS
			if !available {
				return scenarioSampleResult{incomplete: true, err: errors.New("scenario target observation unavailable")}
			}
		}
	}
}
