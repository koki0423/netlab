package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"netlab/internal/agent"
	"netlab/internal/experiment"
	"netlab/internal/scenario"
)

type startScenarioInput struct {
	Revision        *int64            `json:"revision"`
	Bindings        scenario.Bindings `json:"bindings"`
	ExperimentLinks map[string]string `json:"experiment_links"`
}

func decodeScenarioRun(w http.ResponseWriter, r *http.Request) (startScenarioInput, bool) {
	var in startScenarioInput
	if !strings.HasPrefix(strings.ToLower(r.Header.Get("Content-Type")), "application/json") {
		apiError(w, 400, "INVALID_REQUEST", "JSON required")
		return in, false
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 128<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		apiError(w, 400, "INVALID_REQUEST", "Invalid request")
		return in, false
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		apiError(w, 400, "INVALID_REQUEST", "Invalid request")
		return in, false
	}
	if in.Revision == nil || *in.Revision < 1 {
		apiError(w, 400, "INVALID_REQUEST", "Revision required")
		return in, false
	}
	return in, true
}
func scenarioTargets(spec scenario.Scenario, bindings scenario.Bindings) ([]string, error) {
	if spec.Mode == "inline_bridge" {
		if bindings.PortA == "" || bindings.PortB == "" || bindings.PortA == bindings.PortB || len(bindings.PortA) > 256 || len(bindings.PortB) > 256 {
			return nil, errors.New("two distinct bridge ports required")
		}
		return []string{bindings.PortA, bindings.PortB}, nil
	}
	if bindings.PortA != "" || bindings.PortB != "" {
		return nil, errors.New("endpoint does not use bridge bindings")
	}
	seen := map[string]bool{}
	targets := make([]string, 0)
	for _, event := range spec.Events {
		if !seen[event.Target] {
			seen[event.Target] = true
			targets = append(targets, event.Target)
		}
	}
	if len(targets) == 0 || len(targets) > 128 {
		return nil, errors.New("invalid target count")
	}
	return targets, nil
}
func (s *Server) registerRunWatch(id string) bool {
	s.watchMu.Lock()
	defer s.watchMu.Unlock()
	if s.runWatch[id] {
		return false
	}
	s.runWatch[id] = true
	return true
}
func (s *Server) unregisterRunWatch(id string) {
	s.watchMu.Lock()
	delete(s.runWatch, id)
	s.watchMu.Unlock()
}
func (s *Server) startScenarioRun(w http.ResponseWriter, r *http.Request) {
	u, ok := s.admin(w, r, true)
	if !ok {
		return
	}
	if !s.scenarioStorage(w) {
		return
	}
	id := r.PathValue("id")
	if !validID(id) {
		apiError(w, 400, "INVALID_REQUEST", "Invalid ID")
		return
	}
	in, ok := decodeScenarioRun(w, r)
	if !ok {
		return
	}
	if len(in.ExperimentLinks) > 128 || (len(in.ExperimentLinks) > 0 && s.recorder == nil) {
		apiError(w, 400, "INVALID_REQUEST", "Invalid experiment links")
		return
	}
	doc, err := s.experiments.Scenario(id)
	if err != nil {
		scenarioError(w, err)
		return
	}
	if doc.Revision != *in.Revision {
		apiError(w, 409, "REVISION_CONFLICT", "Scenario has changed")
		return
	}
	spec, ok := s.parseScenario(w, doc.YAML)
	if !ok {
		return
	}
	targets, err := scenarioTargets(spec, in.Bindings)
	if err != nil {
		apiError(w, 400, "INVALID_REQUEST", err.Error())
		return
	}
	snap := s.collector.Current()
	if !snap.Available {
		apiError(w, 503, "AGENT_UNAVAILABLE", "Agent unavailable")
		return
	}
	available := map[string]bool{}
	for _, sample := range snap.Samples {
		available[sample.Interface.ID] = true
	}
	for _, target := range targets {
		if !available[target] {
			apiError(w, 404, "NOT_FOUND", "Interface not found")
			return
		}
	}
	if !s.audit(w, u, "scenario_start", id, "requested") {
		return
	}
	runID := uuid.NewString()
	if !s.registerRunWatch(runID) {
		apiError(w, 409, "REVISION_CONFLICT", "Run conflict")
		return
	}
	watchOwned := true
	defer func() {
		if watchOwned {
			s.unregisterRunWatch(runID)
		}
	}()
	record, err := s.experiments.CreateScenarioRunIntent(runID, id, u.Name, doc.Revision, doc.YAML, in.Bindings, targets, in.ExperimentLinks)
	if err != nil {
		if errors.Is(err, experiment.ErrConflict) {
			apiError(w, 409, "TARGET_IN_USE", "A target or experiment is already in use")
		} else {
			scenarioError(w, err)
		}
		return
	}
	if err = s.experiments.InitScenarioSampling(runID, spec.SamplingIntervalMS); err != nil {
		if e := s.experiments.UpdateScenarioRun(runID, "rejected", "Sampling could not be initialized", nil, 0); e != nil {
			log.Printf("scenario sampling initialization recovery: %v", e)
			watchOwned = false
			go s.watchScenario(record, false)
		}
		scenarioError(w, err)
		return
	}
	response, err := s.invoke(r.Context(), agent.Request{Method: "scenario_start", User: u.Name, RunID: runID, Scenario: &spec, Bindings: &in.Bindings})
	if err != nil {
		var ce *agent.ControlError
		if errors.As(err, &ce) {
			if e := s.experiments.SetScenarioSampling(runID, "not_started", "Agent rejected the scenario"); e != nil {
				log.Printf("scenario sampling rejection: %v", e)
			}
			if saveErr := s.experiments.UpdateScenarioRun(runID, "rejected", "Agent rejected the scenario", nil, 0); saveErr != nil {
				log.Printf("scenario rejection storage: %v", saveErr)
				watchOwned = false
				go s.watchScenario(record, false)
			}
			controlError(w, err)
			return
		}
		_ = s.experiments.SetScenarioRunUnknown(runID, "Agent response was not received")
		watchOwned = false
		go s.watchScenario(record, false)
		apiError(w, 503, "AGENT_UNAVAILABLE", "Run outcome is being reconciled")
		return
	}
	if response.ScenarioRun == nil || response.ScenarioRun.ID != runID {
		_ = s.experiments.SetScenarioRunUnknown(runID, "Agent returned an invalid response")
		watchOwned = false
		go s.watchScenario(record, false)
		apiError(w, 503, "AGENT_UNAVAILABLE", "Run outcome is being reconciled")
		return
	}
	if err = s.experiments.UpdateScenarioRun(runID, response.ScenarioRun.Status, "", response.ScenarioRun, 0); err != nil {
		log.Printf("scenario start storage: %v", err)
		watchOwned = false
		go s.watchScenario(record, false)
		apiError(w, 503, "SCENARIO_STORAGE_UNAVAILABLE", "Run is being stopped and reconciled")
		return
	}
	fresh, err := s.experiments.ScenarioRun(runID)
	if err != nil {
		watchOwned = false
		go s.watchScenario(record, false)
		scenarioError(w, err)
		return
	}
	watchOwned = false
	go s.watchScenario(fresh, true)
	jsonReply(w, http.StatusAccepted, fresh)
}
func (s *Server) listScenarioRuns(w http.ResponseWriter, r *http.Request) {
	if _, _, ok := s.require(w, r); !ok {
		return
	}
	if !s.scenarioStorage(w) {
		return
	}
	id := r.PathValue("id")
	if !validID(id) {
		apiError(w, 400, "INVALID_REQUEST", "Invalid ID")
		return
	}
	offset, err := pageOffset(r)
	if err != nil {
		apiError(w, 400, "INVALID_REQUEST", "Invalid offset")
		return
	}
	items, err := s.experiments.ListScenarioRuns(id, offset)
	if err != nil {
		scenarioError(w, err)
		return
	}
	jsonReply(w, 200, items)
}
func (s *Server) getScenarioRun(w http.ResponseWriter, r *http.Request) {
	if _, _, ok := s.require(w, r); !ok {
		return
	}
	if !s.scenarioStorage(w) {
		return
	}
	id := r.PathValue("id")
	if !validID(id) {
		apiError(w, 400, "INVALID_REQUEST", "Invalid ID")
		return
	}
	item, err := s.experiments.ScenarioRun(id)
	if err != nil {
		scenarioError(w, err)
		return
	}
	jsonReply(w, 200, item)
}
func (s *Server) getScenarioRunEvents(w http.ResponseWriter, r *http.Request) {
	if _, _, ok := s.require(w, r); !ok {
		return
	}
	if !s.scenarioStorage(w) {
		return
	}
	id := r.PathValue("id")
	if !validID(id) {
		apiError(w, 400, "INVALID_REQUEST", "Invalid ID")
		return
	}
	if _, err := s.experiments.ScenarioRun(id); err != nil {
		scenarioError(w, err)
		return
	}
	offset, err := pageOffset(r)
	if err != nil {
		apiError(w, 400, "INVALID_REQUEST", "Invalid offset")
		return
	}
	events, err := s.experiments.ScenarioRunEvents(id, offset)
	if err != nil {
		scenarioError(w, err)
		return
	}
	jsonReply(w, 200, events)
}
func (s *Server) getScenarioRunSamples(w http.ResponseWriter, r *http.Request) {
	if _, _, ok := s.require(w, r); !ok {
		return
	}
	if !s.scenarioStorage(w) {
		return
	}
	id := r.PathValue("id")
	if !validID(id) {
		apiError(w, 400, "INVALID_REQUEST", "Invalid ID")
		return
	}
	if _, err := s.experiments.ScenarioRun(id); err != nil {
		scenarioError(w, err)
		return
	}
	offset, err := pageOffset(r)
	if err != nil {
		apiError(w, 400, "INVALID_REQUEST", "Invalid offset")
		return
	}
	sampling, err := s.experiments.ScenarioSampling(id)
	if errors.Is(err, experiment.ErrNotFound) {
		sampling = experiment.ScenarioSampling{Status: "unavailable", Error: "Sampling is not available for this older run"}
	} else if err != nil {
		scenarioError(w, err)
		return
	}
	samples, err := s.experiments.ScenarioSamples(id, offset)
	if err != nil {
		scenarioError(w, err)
		return
	}
	jsonReply(w, 200, map[string]any{"sampling": sampling, "samples": samples})
}
func (s *Server) stopScenarioRun(w http.ResponseWriter, r *http.Request) {
	u, ok := s.admin(w, r, true)
	if !ok {
		return
	}
	if !s.scenarioStorage(w) {
		return
	}
	id := r.PathValue("id")
	if !validID(id) {
		apiError(w, 400, "INVALID_REQUEST", "Invalid ID")
		return
	}
	item, err := s.experiments.ScenarioRun(id)
	if err != nil {
		scenarioError(w, err)
		return
	}
	if item.User != u.Name {
		apiError(w, 403, "FORBIDDEN", "Run owner required")
		return
	}
	if !s.audit(w, u, "scenario_stop", id, "requested") {
		return
	}
	response, err := s.invoke(r.Context(), agent.Request{Method: "scenario_stop", User: u.Name, RunID: id})
	if err != nil {
		controlError(w, err)
		return
	}
	if response.ScenarioRun == nil || response.ScenarioRun.ID != id {
		apiError(w, 503, "AGENT_UNAVAILABLE", "Invalid agent response")
		return
	}
	jsonReply(w, 200, response.ScenarioRun)
}

func (s *Server) reconcileScenarioRuns() {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		runs, err := s.experiments.OpenScenarioRuns()
		if err != nil {
			log.Printf("scenario reconciliation: %v", err)
		} else {
			for _, r := range runs {
				if s.registerRunWatch(r.ID) {
					go s.watchScenario(r, false)
				}
			}
		}
		select {
		case <-s.lifecycle.Done():
			return
		case <-ticker.C:
		}
	}
}
func (s *Server) callScenario(method, user, id string) (agent.Response, error) {
	ctx, cancel := context.WithTimeout(s.lifecycle, 3*time.Second)
	defer cancel()
	return s.invoke(ctx, agent.Request{Method: method, User: user, RunID: id})
}
func (s *Server) watchScenario(record experiment.ScenarioRunRecord, keepAlive bool) {
	defer s.unregisterRunWatch(record.ID)
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	written := 0
	stopSent := false
	reported := false
	reconciling := !keepAlive
	var samplerCancel context.CancelFunc
	var samplerDone <-chan scenarioSampleResult
	var samplerResult scenarioSampleResult
	var samplingDuration, samplingInterval time.Duration
	samplerFinished, samplerStarted, samplerFinalized := false, false, false
	finalSamplingStatus, finalSamplingMessage := "", ""
	finishSampling := func(terminal string, started bool) error {
		if samplerFinalized {
			return nil
		}
		if samplerCancel != nil {
			samplerCancel()
			if !samplerFinished {
				samplerResult = <-samplerDone
				samplerFinished = true
			}
		}
		state, message := "complete", ""
		if samplerResult.err != nil {
			state = "failed"
			message = "Scenario sampling failed"
		} else if !samplerStarted {
			if reconciling {
				state = "interrupted"
				message = "Web process restarted or run outcome was uncertain"
			} else if started {
				state = "incomplete"
				message = "Scenario ended before sampling began"
			} else {
				state = "not_started"
			}
		} else if terminal != "completed" {
			state = "interrupted"
			message = "Scenario stopped before sampling completed"
		} else if samplerResult.incomplete || (samplingDuration > 0 && samplingInterval > 0 && samplingDuration-time.Duration(samplerResult.lastElapsedNS) > 2*samplingInterval) {
			state = "incomplete"
			message = "One or more sample intervals may have been missed"
		} else if observed, e := s.experiments.ScenarioSampling(record.ID); errors.Is(e, experiment.ErrNotFound) {
			samplerFinalized = true
			return nil
		} else if e != nil {
			return e
		} else if observed.SampleCount == 0 {
			state = "incomplete"
			message = "No scenario samples were recorded"
		}
		if finalSamplingStatus == "" {
			finalSamplingStatus, finalSamplingMessage = state, message
		}
		if e := s.experiments.SetScenarioSampling(record.ID, finalSamplingStatus, finalSamplingMessage); e != nil && !errors.Is(e, experiment.ErrNotFound) {
			return e
		}
		samplerFinalized = true
		return nil
	}
	defer func() {
		if err := finishSampling("interrupted", samplerStarted); err != nil {
			log.Printf("scenario sampling status: %v", err)
		}
	}()
	if !keepAlive {
		if state, e := s.experiments.ScenarioSampling(record.ID); e == nil && (state.Status == "pending" || state.Status == "running") {
			if e = s.experiments.SetScenarioSampling(record.ID, "interrupted", "Web process restarted or run outcome was uncertain"); e != nil {
				log.Printf("scenario sampling interruption: %v", e)
			}
		}
	}
	for {
		select {
		case <-s.lifecycle.Done():
			return
		case result := <-samplerDone:
			samplerResult = result
			samplerFinished = true
			samplerDone = nil
			if result.err != nil {
				log.Printf("scenario sampling: %v", result.err)
				keepAlive = false
			}
		default:
		}
		response, err := s.callScenario("scenario_status", record.User, record.ID)
		if err != nil {
			var ce *agent.ControlError
			if errors.As(err, &ce) && ce.Code == "NOT_FOUND" {
				if e := finishSampling("interrupted", samplerStarted); e != nil {
					log.Printf("scenario sampling status: %v", e)
				} else if e := s.experiments.UpdateScenarioRun(record.ID, "interrupted", "Agent no longer retains this run", nil, 0); e == nil {
					return
				} else {
					log.Printf("scenario interrupted status: %v", e)
				}
			}
			keepAlive = false
			if !reported {
				log.Printf("scenario observation unavailable: %v", err)
				reported = true
			}
			_ = s.experiments.SetScenarioRunUnknown(record.ID, "Agent observation unavailable")
		} else if response.ScenarioRun == nil || response.ScenarioRun.ID != record.ID {
			keepAlive = false
			_ = s.experiments.SetScenarioRunUnknown(record.ID, "Agent returned an invalid run")
		} else {
			reported = false
			run := response.ScenarioRun
			samplingDuration = time.Duration(run.Scenario.DurationMS) * time.Millisecond
			samplingInterval = time.Duration(run.Scenario.SamplingIntervalMS) * time.Millisecond
			terminal := run.Status == "completed" || run.Status == "cancelled" || run.Status == "failed"
			if !terminal && run.StartedMS > 0 && keepAlive && !samplerStarted {
				if e := s.experiments.SetScenarioSampling(record.ID, "running", ""); e != nil {
					log.Printf("scenario sampling start: %v", e)
					samplerResult.err = e
					keepAlive = false
				} else {
					ctx, cancel := context.WithCancel(s.lifecycle)
					samplerCancel = cancel
					samplerStarted = true
					done := make(chan scenarioSampleResult, 1)
					samplerDone = done
					snapshot := *run
					go func() { done <- s.sampleScenario(ctx, snapshot) }()
				}
			}
			if terminal {
				if e := finishSampling(run.Status, run.StartedMS > 0); e != nil {
					log.Printf("scenario sampling status: %v", e)
					keepAlive = false
					select {
					case <-s.lifecycle.Done():
						return
					case <-ticker.C:
					}
					continue
				}
			}
			from := written
			if from > len(run.Results) {
				from = 0
			}
			if e := s.experiments.UpdateScenarioRun(record.ID, run.Status, run.Error, run, from); e != nil {
				if !reported {
					log.Printf("scenario run storage: %v", e)
					reported = true
				}
				keepAlive = false
			} else {
				for written < len(run.Results) && run.Results[written].Outcome != "applying" {
					written++
				}
				if terminal {
					return
				}
			}
			if run.Status == "degraded" {
				keepAlive = false
			}
			if keepAlive {
				if _, e := s.callScenario("scenario_heartbeat", record.User, record.ID); e != nil {
					keepAlive = false
				}
			} else if !stopSent && run.Status != "degraded" {
				_, _ = s.callScenario("scenario_stop", record.User, record.ID)
				stopSent = true
			}
		}
		select {
		case <-s.lifecycle.Done():
			return
		case <-ticker.C:
		}
	}
}
