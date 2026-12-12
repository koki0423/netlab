package agent

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"netlab/internal/domain"
	"netlab/internal/scenario"
	"netlab/internal/transaction"
)

// ScenarioControl is initialized before the control socket is opened so an
// interrupted run cannot race manual operations on startup.
type ScenarioControl struct {
	Engine  *scenario.Engine
	Gate    *scenario.ControlGate
	manager *transaction.Manager
}

func (c *ScenarioControl) Shutdown(ctx context.Context) error {
	if c == nil || c.Engine == nil {
		return nil
	}
	run := c.Engine.Status()
	if run.ID == "" {
		return nil
	}
	_, err := c.Engine.Stop(ctx, run.ID)
	return err
}
func publicScenarioRun(run scenario.Run) *scenario.Run {
	if run.Error != "" {
		run.Error = "scenario operation or recovery failed"
	}
	for i := range run.Results {
		if run.Results[i].Error != "" {
			run.Results[i].Error = "scenario event failed"
		}
	}
	return &run
}
func NewScenarioControl(ctx context.Context, m *transaction.Manager, dir string, limits domain.Limits) (*ScenarioControl, error) {
	if m == nil {
		return nil, errors.New("transaction manager required")
	}
	journal, err := scenario.NewFileRunJournal(dir)
	if err != nil {
		return nil, err
	}
	saved, err := journal.LoadRun()
	if err != nil {
		return nil, err
	}
	fence := m.ScenarioFence()
	if fence != "" && saved.ID != fence {
		return nil, errors.New("scenario journal and transaction fence differ")
	}
	gate := &scenario.ControlGate{}
	egress, err := scenario.NewEgressBackend(m, gate, dir)
	if err != nil {
		return nil, err
	}
	ingress, err := scenario.NewIngressBackend(m, gate, dir)
	if err != nil {
		return nil, err
	}
	bridge, err := scenario.NewBridgeBackend(m, gate, dir)
	if err != nil {
		return nil, err
	}
	backend, err := scenario.NewEndpointBackend(journal, egress, ingress, bridge)
	if err != nil {
		return nil, err
	}
	if fence == "" && saved.ID != "" && (saved.Status == "running" || saved.Status == "applying" || saved.Status == "restoring" || saved.Status == "committing" || (saved.Status == "degraded" && len(saved.Results) > 0)) {
		engine, err := bridge.OpenReleasedHistory(ctx, saved, journal, backend, limits)
		if err != nil {
			return nil, fmt.Errorf("scenario recovery fence is missing: %w", err)
		}
		return &ScenarioControl{Engine: engine, Gate: gate, manager: m}, nil
	}
	engine, err := scenario.OpenEngine(ctx, journal, backend, limits)
	if err != nil {
		if engine != nil {
			return &ScenarioControl{Engine: engine, Gate: gate, manager: m}, fmt.Errorf("scenario startup recovery: %w", err)
		}
		return nil, fmt.Errorf("scenario startup recovery: %w", err)
	}
	if m.ScenarioFence() != "" {
		return nil, errors.New("scenario recovery fence remains")
	}
	return &ScenarioControl{Engine: engine, Gate: gate, manager: m}, nil
}
func (c *ScenarioControl) Request(ctx context.Context, r Request) Response {
	if c == nil || c.Engine == nil {
		return Response{Code: "CONTROL_DISABLED", Error: "scenario control unavailable"}
	}
	if r.User == "" || len(r.User) > 64 {
		return Response{Code: "INVALID_REQUEST", Error: "invalid request"}
	}
	if r.Target != "" || r.SecondaryTarget != "" || r.Revision != nil || r.Profile != nil || r.SecondaryProfile != nil || r.Disable || r.Preflight || r.PlanID != "" || r.OperationID != "" || r.IdempotencyKey != "" || r.Direction != "" || len(r.RunID) > 64 {
		return Response{Code: "INVALID_REQUEST", Error: "invalid scenario request"}
	}
	if r.Method != "scenario_start" && (r.Scenario != nil || r.Bindings != nil) {
		return Response{Code: "INVALID_REQUEST", Error: "invalid scenario request"}
	}
	switch r.Method {
	case "scenario_start":
		if r.Scenario == nil {
			return Response{Code: "INVALID_REQUEST", Error: "invalid scenario request"}
		}
		bindings := scenario.Bindings{}
		if r.Bindings != nil {
			bindings = *r.Bindings
		}
		var run scenario.Run
		var err error
		if r.RunID == "" {
			run, err = c.Engine.StartAsWithLease(r.User, *r.Scenario, bindings, 10*time.Second)
		} else {
			run, err = c.Engine.StartAsWithID(r.User, *r.Scenario, bindings, 10*time.Second, r.RunID)
		}
		if err != nil {
			return scenarioControlError(err)
		}
		return Response{ScenarioRun: publicScenarioRun(run)}
	case "scenario_status":
		run := c.Engine.Status()
		if run.ID == "" || (r.RunID != "" && r.RunID != run.ID) {
			return Response{Code: "NOT_FOUND", Error: "scenario run not found"}
		}
		return Response{ScenarioRun: publicScenarioRun(run)}
	case "scenario_heartbeat":
		if err := c.Engine.Heartbeat(r.RunID, r.User); err != nil {
			return scenarioControlError(err)
		}
		return Response{}
	case "scenario_stop":
		run := c.Engine.Status()
		if run.User != r.User || r.RunID != run.ID {
			return Response{Code: "NOT_FOUND", Error: "scenario run not found"}
		}
		deadline, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		run, err := c.Engine.Stop(deadline, r.RunID)
		if err != nil {
			return scenarioControlError(err)
		}
		return Response{ScenarioRun: publicScenarioRun(run)}
	case "scenario_recover":
		if r.User != "local-operator" {
			return Response{Code: "TARGET_PROTECTED", Error: "local recovery required"}
		}
		run := c.Engine.Status()
		if run.ID != r.RunID || run.Status != "degraded" {
			return Response{Code: "REVISION_CONFLICT", Error: "scenario recovery unavailable"}
		}
		if _, degraded := c.manager.Summary(); degraded {
			if _, err := c.manager.RecoverLocal(ctx); err != nil {
				return Response{Code: "DEGRADED", Error: "transaction recovery required"}
			}
		}
		run, err := c.Engine.RetryRecovery(ctx, r.RunID)
		if err != nil {
			return Response{Code: "DEGRADED", Error: "scenario recovery required"}
		}
		return Response{ScenarioRun: publicScenarioRun(run)}
	default:
		return Response{Code: "INVALID_REQUEST", Error: "unknown scenario request"}
	}
}
func scenarioControlError(err error) Response {
	switch {
	case errors.Is(err, scenario.ErrRunConflict):
		return Response{Code: "REVISION_CONFLICT", Error: "scenario conflict"}
	case errors.Is(err, scenario.ErrRunNotFound):
		return Response{Code: "NOT_FOUND", Error: "scenario run not found"}
	default:
		log.Printf("scenario request rejected: %v", err)
		return Response{Code: "INVALID_REQUEST", Error: "scenario request rejected"}
	}
}
