package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/google/uuid"
	"netlab/internal/agent"
	"netlab/internal/experiment"
	"netlab/internal/scenario"
)

type integratedInput struct {
	Name       string   `json:"name"`
	Mode       string   `json:"mode"`
	Targets    []string `json:"targets"`
	YAML       string   `json:"yaml"`
	StopMode   string   `json:"stop_mode"`
	DurationMS int64    `json:"duration_ms"`
}

func (s *Server) startIntegratedExperiment(w http.ResponseWriter, r *http.Request) {
	u, ok := s.admin(w, r, true)
	if !ok {
		return
	}
	if !s.experimentAvailable(w) {
		return
	}
	if !strings.HasPrefix(strings.ToLower(r.Header.Get("Content-Type")), "application/json") {
		apiError(w, 400, "INVALID_REQUEST", "JSON required")
		return
	}
	var in integratedInput
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 7<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		apiError(w, 400, "INVALID_REQUEST", "Invalid experiment request")
		return
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		apiError(w, 400, "INVALID_REQUEST", "Invalid experiment request")
		return
	}
	if strings.TrimSpace(in.Name) == "" || len(in.Name) > 200 || (in.Mode != "endpoint" && in.Mode != "bridge") || (in.StopMode != "manual" && in.StopMode != "auto") || len(in.YAML) > 1<<20 || (in.Mode == "endpoint" && len(in.Targets) != 1) || (in.Mode == "bridge" && (len(in.Targets) != 2 || in.Targets[0] == in.Targets[1])) || (in.StopMode == "auto" && in.YAML == "" && (in.DurationMS < 1000 || in.DurationMS > 86400000)) || (in.StopMode == "manual" && in.DurationMS != 0) || (in.YAML != "" && in.DurationMS != 0) {
		apiError(w, 400, "INVALID_REQUEST", "Invalid experiment settings")
		return
	}
	snap := s.collector.Current()
	if !snap.Available {
		apiError(w, 503, "AGENT_UNAVAILABLE", "Agent unavailable")
		return
	}
	available := map[string]agent.Interface{}
	for _, sample := range snap.Samples {
		available[sample.Interface.ID] = sample.Interface
	}
	interfaces := make([]agent.Interface, 0, len(in.Targets))
	for _, target := range in.Targets {
		nic, found := available[target]
		if !found {
			apiError(w, 404, "NOT_FOUND", "Interface not found")
			return
		}
		interfaces = append(interfaces, nic)
	}
	var spec scenario.Scenario
	var bindings scenario.Bindings
	if in.YAML != "" {
		var valid bool
		spec, valid = s.parseScenario(w, in.YAML)
		if !valid {
			return
		}
		if in.Mode == "endpoint" {
			if spec.Mode != "endpoint" {
				apiError(w, 400, "INVALID_SCENARIO", "Scenario mode does not match experiment")
				return
			}
			for _, event := range spec.Events {
				if event.Target != in.Targets[0] {
					apiError(w, 400, "INVALID_SCENARIO", "Scenario target does not match experiment")
					return
				}
			}
		} else {
			if spec.Mode != "inline_bridge" {
				apiError(w, 400, "INVALID_SCENARIO", "Scenario mode does not match experiment")
				return
			}
			bindings = scenario.Bindings{PortA: in.Targets[0], PortB: in.Targets[1]}
		}
	}
	if !s.audit(w, u, "experiment_start", in.Name, "requested") {
		return
	}
	var doc experiment.ScenarioDocument
	var err error
	kernel, _ := os.ReadFile("/proc/sys/kernel/osrelease")
	initial := map[string]any{}
	for _, target := range in.Targets {
		states := map[string]any{}
		for _, method := range []string{"tc_status", "ingress_owned", "duplex_owned", "bridge_owned"} {
			ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
			response, callErr := s.invoke(ctx, agent.Request{Method: method, User: u.Name, Target: target})
			cancel()
			if callErr != nil {
				states[method] = map[string]any{"available": false}
				continue
			}
			states[method] = map[string]any{"available": true, "target_state": response.TargetState, "operation": response.StepOperation}
		}
		initial[target] = states
	}
	metadata := map[string]any{"schema_version": 2, "interfaces": interfaces, "user": u.Name, "stop_mode": in.StopMode, "duration_ms": in.DurationMS, "runtime": runtime.Version(), "os": runtime.GOOS, "arch": runtime.GOARCH, "kernel": strings.TrimSpace(string(kernel)), "initial_control": initial, "initial_control_observed_at": time.Now().UTC()}
	if in.YAML != "" {
		metadata["scenario_restore_on_finish"] = *spec.RestoreOnFinish
	}
	e, err := s.recorder.StartTargets(in.Name, in.Targets, in.Mode, metadata)
	if err != nil {
		experimentError(w, err)
		return
	}
	if in.YAML != "" {
		doc, err = s.experiments.CreateUploadedScenario(spec.Name, in.YAML)
		if err != nil {
			if stopErr := s.recorder.Fail(e.ID, "Could not store uploaded scenario"); stopErr != nil {
				log.Printf("experiment failure: %v", stopErr)
			}
			scenarioError(w, err)
			return
		}
	}
	wf := experiment.Workflow{ExperimentID: e.ID, User: u.Name, StopMode: in.StopMode, DurationMS: in.DurationMS, ScenarioID: doc.ID}
	if in.YAML != "" {
		wf.RunID = uuid.NewString()
	}
	if err = s.experiments.CreateWorkflow(wf, in.YAML); err != nil {
		if stopErr := s.recorder.Fail(e.ID, "Could not initialize experiment workflow"); stopErr != nil {
			log.Printf("experiment failure: %v", stopErr)
		}
		experimentError(w, err)
		return
	}
	if in.YAML != "" {
		links := map[string]string{}
		for _, target := range in.Targets {
			links[target] = e.ID
		}
		if !s.beginIntegratedScenario(w, r, u.Name, wf, doc, spec, bindings, in.Targets, links) {
			return
		}
	}
	go s.watchIntegratedExperiment(wf, e.StartedMS)
	jsonReply(w, http.StatusAccepted, e)
}

// The Agent run intent is persisted before it is invoked. An uncertain response
// is reconciled by the existing run watcher instead of being treated as failure.
func (s *Server) beginIntegratedScenario(w http.ResponseWriter, r *http.Request, user string, wf experiment.Workflow, doc experiment.ScenarioDocument, spec scenario.Scenario, bindings scenario.Bindings, targets []string, links map[string]string) bool {
	failed := func(reason string) {
		if err := s.recorder.Fail(wf.ExperimentID, reason); err != nil {
			log.Printf("experiment failure: %v", err)
		}
	}
	if !s.registerRunWatch(wf.RunID) {
		failed("Scenario watcher conflict")
		apiError(w, 409, "REVISION_CONFLICT", "Run conflict")
		return false
	}
	owned := true
	defer func() {
		if owned {
			s.unregisterRunWatch(wf.RunID)
		}
	}()
	record, err := s.experiments.CreateScenarioRunIntent(wf.RunID, doc.ID, user, doc.Revision, doc.YAML, bindings, targets, links)
	if err != nil {
		failed("Scenario could not be reserved")
		scenarioError(w, err)
		return false
	}
	if err = s.experiments.InitScenarioSampling(wf.RunID, spec.SamplingIntervalMS); err != nil {
		if updateErr := s.experiments.UpdateScenarioRun(wf.RunID, "rejected", "Sampling could not be initialized", nil, 0); updateErr != nil {
			log.Printf("scenario rejection: %v", updateErr)
			owned = false
			go s.watchScenario(record, false)
		}
		failed("Scenario sampling could not be initialized")
		scenarioError(w, err)
		return false
	}
	response, err := s.invoke(r.Context(), agent.Request{Method: "scenario_start", User: user, RunID: wf.RunID, Scenario: &spec, Bindings: &bindings})
	if err != nil {
		var ce *agent.ControlError
		if errors.As(err, &ce) {
			if e := s.experiments.SetScenarioSampling(wf.RunID, "not_started", "Agent rejected the scenario"); e != nil {
				log.Printf("scenario sampling: %v", e)
			}
			if e := s.experiments.UpdateScenarioRun(wf.RunID, "rejected", "Agent rejected the scenario", nil, 0); e != nil {
				log.Printf("scenario rejection: %v", e)
				owned = false
				go s.watchScenario(record, false)
			}
			failed("Agent rejected the scenario")
			controlError(w, err)
			return false
		}
		if e := s.experiments.SetScenarioRunUnknown(wf.RunID, "Agent response was not received"); e != nil {
			log.Printf("scenario state: %v", e)
		}
		owned = false
		go s.watchScenario(record, false)
		return true
	}
	if response.ScenarioRun == nil || response.ScenarioRun.ID != wf.RunID {
		if e := s.experiments.SetScenarioRunUnknown(wf.RunID, "Agent returned an invalid response"); e != nil {
			log.Printf("scenario state: %v", e)
		}
		owned = false
		go s.watchScenario(record, false)
		return true
	}
	if err = s.experiments.UpdateScenarioRun(wf.RunID, response.ScenarioRun.Status, "", response.ScenarioRun, 0); err != nil {
		log.Printf("scenario start storage: %v", err)
		owned = false
		go s.watchScenario(record, false)
		return true
	}
	fresh, err := s.experiments.ScenarioRun(wf.RunID)
	if err != nil {
		owned = false
		go s.watchScenario(record, false)
		return true
	}
	owned = false
	go s.watchScenario(fresh, true)
	return true
}

func (s *Server) stopIntegratedExperiment(w http.ResponseWriter, r *http.Request) {
	u, ok := s.admin(w, r, true)
	if !ok {
		return
	}
	if !s.experimentAvailable(w) {
		return
	}
	id := r.PathValue("id")
	if !validID(id) {
		apiError(w, 400, "INVALID_REQUEST", "Invalid ID")
		return
	}
	wf, err := s.experiments.Workflow(id)
	if err != nil {
		experimentError(w, err)
		return
	}
	if wf.User != u.Name {
		apiError(w, 403, "FORBIDDEN", "Experiment owner required")
		return
	}
	if !s.audit(w, u, "experiment_stop", id, "requested") {
		return
	}
	if err = s.experiments.RequestWorkflowStop(id); err != nil {
		experimentError(w, err)
		return
	}
	jsonReply(w, http.StatusAccepted, map[string]string{"status": "stopping"})
}

func (s *Server) watchIntegratedExperiment(wf experiment.Workflow, startedMS int64) {
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	var lastStop time.Time
	for {
		e, err := s.experiments.Get(wf.ExperimentID)
		if err != nil {
			log.Printf("experiment watcher: %v", err)
			return
		}
		current, err := s.experiments.Workflow(wf.ExperimentID)
		if err != nil {
			log.Printf("experiment workflow: %v", err)
			return
		}
		stop := current.StopRequested || (wf.RunID == "" && wf.StopMode == "auto" && time.Now().UnixMilli() >= startedMS+wf.DurationMS) || e.Status != "running"
		if wf.RunID != "" {
			status, runError, err := s.experiments.ScenarioRunState(wf.RunID)
			if err != nil {
				log.Printf("experiment scenario status: %v", err)
			} else {
				terminal := status == "completed" || status == "cancelled" || status == "failed" || status == "rejected" || status == "interrupted"
				if terminal {
					if e.Status != "running" {
						return
					}
					sampling, sampleErr := s.experiments.ScenarioSampling(wf.RunID)
					if sampleErr != nil {
						log.Printf("experiment scenario sampling: %v", sampleErr)
						select {
						case <-s.lifecycle.Done():
							return
						case <-ticker.C:
						}
						continue
					}
					if sampling.Status == "failed" || sampling.Status == "incomplete" || (status == "cancelled" && !current.StopRequested) {
						reason := fmt.Sprintf("Scenario observation %s: %s", sampling.Status, sampling.Error)
						if status == "cancelled" && !current.StopRequested {
							reason = "Scenario was cancelled unexpectedly"
						}
						if err = s.recorder.Fail(wf.ExperimentID, reason); err != nil && !errors.Is(err, experiment.ErrConflict) {
							log.Printf("experiment failure: %v", err)
						}
						return
					}
					if status == "failed" || status == "rejected" || status == "interrupted" {
						if err = s.recorder.Fail(wf.ExperimentID, fmt.Sprintf("Scenario %s: %s", status, runError)); err != nil && !errors.Is(err, experiment.ErrConflict) {
							log.Printf("experiment failure: %v", err)
						}
						return
					}
					if stop || wf.StopMode == "auto" {
						if err = s.recorder.Stop(wf.ExperimentID); err != nil && !errors.Is(err, experiment.ErrConflict) {
							log.Printf("experiment stop: %v", err)
						}
						return
					}
				} else if stop && status != "degraded" && time.Since(lastStop) >= time.Second {
					if _, err = s.callScenario("scenario_stop", wf.User, wf.RunID); err != nil {
						log.Printf("scenario stop: %v", err)
					}
					lastStop = time.Now()
				}
			}
		} else if stop {
			if e.Status == "running" {
				if err = s.recorder.Stop(wf.ExperimentID); err != nil && !errors.Is(err, experiment.ErrConflict) {
					log.Printf("experiment stop: %v", err)
				}
			}
			return
		}
		select {
		case <-s.lifecycle.Done():
			return
		case <-ticker.C:
		}
	}
}
