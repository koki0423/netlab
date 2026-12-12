package scenario

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"

	"github.com/google/uuid"
	"netlab/internal/domain"
	"netlab/internal/transaction"
)

// BridgeBackend supports new or already owned bridges on verified ports.
type BridgeBackend struct {
	manager *transaction.Manager
	gate    *ControlGate
	path    string
}
type bridgeReservation struct {
	SchemaVersion int                          `json:"schema_version"`
	RunID         string                       `json:"run_id"`
	User          string                       `json:"user"`
	Status        string                       `json:"status"`
	Retained      bool                         `json:"retained"`
	Bindings      Bindings                     `json:"bindings"`
	Ports         []transaction.Step           `json:"ports"`
	Initial       *transaction.StepTransaction `json:"initial,omitempty"`
	Events        []Event                      `json:"events"`
}

// OpenReleasedHistory preserves the recorded failure of an old terminal
// finalization. No schedule, reservation or kernel operation is resumed.
func (b *BridgeBackend) OpenReleasedHistory(ctx context.Context, run Run, journal RunJournal, backend ExecutionBackend, limits domain.Limits) (*Engine, error) {
	if b.manager.ScenarioFence() != "" || run.Scenario.Mode != "inline_bridge" || run.Status != "degraded" || run.Error != "finalize: "+transaction.ErrDegraded.Error() || run.FinishedMS <= 0 || run.ActiveIndex != -1 || run.CommitIntent {
		return nil, ErrRunConflict
	}
	if err := validateRunRecord(run); err != nil {
		return nil, err
	}
	if err := run.Scenario.Validate(limits); err != nil {
		return nil, err
	}
	r, err := b.read()
	if err != nil {
		return nil, err
	}
	if r.RunID != run.ID || r.User != run.User || r.Bindings != run.Bindings || r.Status != "released" || r.Retained || r.Initial != nil || !reflect.DeepEqual(r.Events, run.Scenario.Events) {
		return nil, ErrRunConflict
	}
	for _, result := range run.Results {
		if result.FinishedMS <= 0 || result.FinishedMS > run.FinishedMS || result.Outcome == "applying" {
			return nil, ErrRunConflict
		}
	}
	return &Engine{journal: journal, backend: backend, limits: limits, parent: ctx, run: cloneRun(run)}, nil
}

func NewBridgeBackend(manager *transaction.Manager, gate *ControlGate, dir string) (*BridgeBackend, error) {
	if manager == nil || gate == nil {
		return nil, errors.New("manager and control gate required")
	}
	if _, err := NewFileRunJournal(dir); err != nil {
		return nil, err
	}
	return &BridgeBackend{manager: manager, gate: gate, path: filepath.Join(dir, "scenario-bridge.json")}, nil
}
func (b *BridgeBackend) ValidateDefinition(s Scenario, bindings Bindings) error {
	if s.Mode != "inline_bridge" || bindings.PortA == "" || bindings.PortB == "" || bindings.PortA == bindings.PortB || len(bindings.PortA) > 256 || len(bindings.PortB) > 256 {
		return errors.New("two distinct inline bridge ports are required")
	}
	return nil
}
func (b *BridgeBackend) read() (bridgeReservation, error) {
	var r bridgeReservation
	info, err := os.Lstat(b.path)
	if errors.Is(err, os.ErrNotExist) {
		return r, os.ErrNotExist
	}
	if err != nil {
		return r, err
	}
	if !info.Mode().IsRegular() || info.Size() > 4<<20 {
		return r, errors.New("invalid bridge reservation file")
	}
	raw, err := os.ReadFile(b.path)
	if err != nil {
		return r, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err = dec.Decode(&r); err != nil {
		return r, err
	}
	var extra any
	if err = dec.Decode(&extra); err != io.EOF {
		return r, errors.New("invalid reservation trailing data")
	}
	if r.SchemaVersion != 1 || r.User == "" || len(r.User) > 64 || (r.Status != "active" && r.Status != "released") || r.Bindings.PortA == "" || r.Bindings.PortB == "" || r.Bindings.PortA == r.Bindings.PortB || (r.Initial == nil && len(r.Ports) != 2) || (r.Initial != nil && len(r.Ports) != 0) || len(r.Events) == 0 || len(r.Events) > MaxEvents {
		return r, errors.New("invalid bridge reservation")
	}
	if _, err = uuid.Parse(r.RunID); err != nil {
		return r, errors.New("invalid reservation run id")
	}
	if r.Initial != nil && (r.Initial.ID == "" || r.Initial.User != r.User || r.Initial.Kind != "bridge" || r.Initial.Status != "confirmed" || r.Initial.Target != r.Bindings.PortA || r.Initial.SecondaryTarget != r.Bindings.PortB || r.Initial.Desired == nil || r.Initial.SecondaryDesired == nil) {
		return r, errors.New("invalid initial bridge ownership")
	}
	for i, step := range r.Ports {
		expected := r.Bindings.PortA
		if i == 1 {
			expected = r.Bindings.PortB
		}
		var meta struct {
			Target string `json:"target"`
		}
		if step.Kind != "attach_owned_bridge_port" || json.Unmarshal(step.Data, &meta) != nil || meta.Target != expected {
			return r, errors.New("bridge port baseline mismatch")
		}
	}
	for _, event := range r.Events {
		if (event.Target != "a_to_b" && event.Target != "b_to_a") || event.Direction != "" {
			return r, errors.New("invalid bridge event")
		}
	}
	return r, nil
}
func (b *BridgeBackend) write(r bridgeReservation) error {
	raw, err := json.Marshal(r)
	if err != nil {
		return err
	}
	if len(raw) > 4<<20 {
		return errors.New("reservation too large")
	}
	return writeScenarioFile(b.path, raw)
}
func (b *BridgeBackend) Prepare(ctx context.Context, id, user string, s Scenario, bindings Bindings) error {
	if err := b.ValidateDefinition(s, bindings); err != nil {
		return err
	}
	if err := b.gate.ReserveContext(ctx, id); err != nil {
		return err
	}
	previous, err := b.read()
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err == nil && previous.Status == "active" && previous.RunID != id {
		return ErrRunConflict
	}
	if err == nil && previous.RunID == id {
		return errors.New("run already prepared")
	}
	var initial *transaction.StepTransaction
	for _, owner := range b.manager.LocalStepStatuses() {
		if owner.Target == bindings.PortA || owner.Target == bindings.PortB || owner.SecondaryTarget == bindings.PortA || owner.SecondaryTarget == bindings.PortB {
			if initial != nil || owner.User != user || owner.Kind != "bridge" || owner.Status != "confirmed" || owner.Target != bindings.PortA || owner.SecondaryTarget != bindings.PortB || owner.Desired == nil || owner.SecondaryDesired == nil {
				return errors.New("unsupported existing bridge owner or port ordering")
			}
			copy := owner
			initial = &copy
		}
	}
	if initial != nil {
		if err = b.manager.VerifyScenarioStepInitialOrOwned(ctx, id, user, bindings.PortA, bindings.PortB, "bridge", *initial, true); err != nil {
			return err
		}
		_, slots := b.manager.OperationSlots()
		if slots < len(s.Events)+10 {
			return errors.New("insufficient transaction journal capacity for scenario and recovery")
		}
		r := bridgeReservation{SchemaVersion: 1, RunID: id, User: user, Status: "active", Bindings: bindings, Initial: initial, Events: append([]Event(nil), s.Events...)}
		if err = b.write(r); err != nil {
			return err
		}
		return b.manager.BeginScenarioFence(id)
	}
	for _, target := range []string{bindings.PortA, bindings.PortB} {
		state, err := b.manager.Target(ctx, target)
		if err != nil {
			return err
		}
		if state.Desired != nil || state.Pending || state.Degraded {
			return errors.New("bridge port already owned, pending or degraded")
		}
	}
	first := s.Events[0]
	zero := domain.Profile{LimitPackets: first.Profile.LimitPackets}
	ab, ba := zero, zero
	if first.Target == "a_to_b" {
		ab = first.Profile
	} else {
		ba = first.Profile
	}
	plan, err := b.manager.PlanBridge(ctx, user, bindings.PortA, bindings.PortB, b.manager.Revision(), ab, ba)
	if err != nil {
		return err
	}
	if plan.UpdateOf != "" || len(plan.Steps) < 3 || plan.Steps[1].Kind != "attach_owned_bridge_port" || plan.Steps[2].Kind != "attach_owned_bridge_port" {
		return errors.New("invalid bridge baseline")
	}
	_, slots := b.manager.OperationSlots()
	if slots < len(s.Events)+10 {
		return errors.New("insufficient transaction journal capacity for scenario and recovery")
	}
	r := bridgeReservation{SchemaVersion: 1, RunID: id, User: user, Status: "active", Bindings: bindings, Ports: []transaction.Step{plan.Steps[1], plan.Steps[2]}, Events: append([]Event(nil), s.Events...)}
	if err = b.write(r); err != nil {
		return err
	}
	return b.manager.BeginScenarioFence(id)
}
func (b *BridgeBackend) Apply(ctx context.Context, id string, index int, event Event) error {
	if b.gate.Owner() != id {
		return ErrRunConflict
	}
	r, err := b.read()
	if err != nil {
		return err
	}
	if r.RunID != id || r.Status != "active" || index < 0 || index >= len(r.Events) || !reflect.DeepEqual(r.Events[index], event) {
		return ErrRunConflict
	}
	_, slots := b.manager.OperationSlots()
	if slots <= 2 {
		return errors.New("transaction journal capacity reserved for recovery")
	}
	owner := b.manager.OwnedStepKind(r.User, r.Bindings.PortA, "bridge")
	zero := domain.Profile{LimitPackets: event.Profile.LimitPackets}
	ab, ba := zero, zero
	if owner != nil {
		if owner.SecondaryTarget != r.Bindings.PortB || owner.Desired == nil || owner.SecondaryDesired == nil {
			return transaction.ErrConflict
		}
		if r.Initial != nil {
			if err = b.manager.VerifyScenarioStepInitialOrOwned(ctx, id, r.User, r.Bindings.PortA, r.Bindings.PortB, "bridge", *r.Initial, false); err != nil {
				return err
			}
		} else if !strings.HasPrefix(owner.IdempotencyKey, "scenario:"+id+":") {
			return transaction.ErrConflict
		}
		ab, ba = *owner.Desired, *owner.SecondaryDesired
	}
	if event.Target == "a_to_b" {
		if owner != nil && reflect.DeepEqual(ab, event.Profile) {
			return b.manager.CheckDrift(ctx)
		}
		ab = event.Profile
	} else {
		if owner != nil && reflect.DeepEqual(ba, event.Profile) {
			return b.manager.CheckDrift(ctx)
		}
		ba = event.Profile
	}
	plan, err := b.manager.PlanBridge(ctx, r.User, r.Bindings.PortA, r.Bindings.PortB, b.manager.Revision(), ab, ba)
	if err != nil {
		return err
	}
	if (owner == nil && plan.UpdateOf != "") || (owner != nil && plan.UpdateOf != owner.ID) {
		return transaction.ErrConflict
	}
	op, err := b.manager.ApplyStepsKind(ctx, r.User, plan.ID, fmt.Sprintf("scenario:%s:%d", id, index), "bridge")
	if err != nil {
		return err
	}
	_, err = b.manager.ConfirmStepsKind(ctx, r.User, op.ID, "bridge")
	return err
}
func (b *BridgeBackend) Restore(ctx context.Context, id string, mayHaveMutated bool) error {
	if err := b.gate.ReserveContext(ctx, id); err != nil {
		return err
	}
	r, err := b.read()
	if errors.Is(err, os.ErrNotExist) {
		if mayHaveMutated {
			return errors.New("missing scenario recovery reservation")
		}
		return nil
	}
	if err != nil {
		return err
	}
	if r.RunID != id {
		if !mayHaveMutated && r.Status == "released" {
			return nil
		}
		return ErrRunConflict
	}
	if r.Status == "released" {
		if r.Retained {
			return errors.New("scenario state was retained")
		}
		return nil
	}
	if active := b.manager.ActiveStep(r.User); active != nil {
		if !strings.HasPrefix(active.IdempotencyKey, "scenario:"+id+":") {
			return transaction.ErrConflict
		}
		if _, err = b.manager.RollbackStepOperation(ctx, r.User, active.ID); err != nil {
			return err
		}
	}
	if r.Initial != nil {
		if err = b.manager.VerifyScenarioStepInitialOrOwned(ctx, id, r.User, r.Bindings.PortA, r.Bindings.PortB, "bridge", *r.Initial, !mayHaveMutated); err != nil {
			return err
		}
		for _, direction := range []string{"a_to_b", "b_to_a"} {
			owner := b.manager.OwnedStepKind(r.User, r.Bindings.PortA, "bridge")
			if owner == nil || owner.Desired == nil || owner.SecondaryDesired == nil {
				return transaction.ErrConflict
			}
			ab, ba := *owner.Desired, *owner.SecondaryDesired
			if direction == "a_to_b" {
				if reflect.DeepEqual(ab, *r.Initial.Desired) {
					continue
				}
				ab = *r.Initial.Desired
			} else {
				if reflect.DeepEqual(ba, *r.Initial.SecondaryDesired) {
					continue
				}
				ba = *r.Initial.SecondaryDesired
			}
			plan, e := b.manager.PlanBridge(ctx, r.User, r.Bindings.PortA, r.Bindings.PortB, b.manager.Revision(), ab, ba)
			if e != nil {
				return e
			}
			if plan.UpdateOf != r.Initial.ID {
				return transaction.ErrConflict
			}
			op, e := b.manager.ApplyStepsKind(ctx, r.User, plan.ID, fmt.Sprintf("scenario:%s:bridge-restore:%s", id, uuid.NewString()), "bridge")
			if e != nil {
				return e
			}
			if _, e = b.manager.ConfirmStepsKind(ctx, r.User, op.ID, "bridge"); e != nil {
				return e
			}
		}
		if err = b.manager.VerifyScenarioStepInitialOrOwned(ctx, id, r.User, r.Bindings.PortA, r.Bindings.PortB, "bridge", *r.Initial, !mayHaveMutated); err != nil {
			return err
		}
		owner := b.manager.OwnedStepKind(r.User, r.Bindings.PortA, "bridge")
		if owner == nil || owner.Desired == nil || owner.SecondaryDesired == nil || !reflect.DeepEqual(*owner.Desired, *r.Initial.Desired) || !reflect.DeepEqual(*owner.SecondaryDesired, *r.Initial.SecondaryDesired) {
			return transaction.ErrConflict
		}
		return nil
	}
	if owner := b.manager.OwnedStepKind(r.User, r.Bindings.PortA, "bridge"); owner != nil {
		if !strings.HasPrefix(owner.IdempotencyKey, "scenario:"+id+":") || owner.SecondaryTarget != r.Bindings.PortB {
			return transaction.ErrConflict
		}
		if _, err = b.manager.RestoreOwnedStepsKind(ctx, r.User, owner.ID, "bridge"); err != nil {
			return err
		}
	}
	return b.manager.VerifyScenarioBridgeBaseline(ctx, id, r.User, r.Bindings.PortA, r.Bindings.PortB, r.Ports, mayHaveMutated)
}
func (b *BridgeBackend) Release(_ context.Context, id string, retain bool) error {
	r, err := b.read()
	if errors.Is(err, os.ErrNotExist) {
		if retain {
			return errors.New("missing scenario commit reservation")
		}
		return nil
	}
	if err != nil {
		return err
	}
	if r.RunID != id {
		if !retain && r.Status == "released" {
			return nil
		}
		return ErrRunConflict
	}
	if r.Status == "released" {
		if r.Retained != retain {
			return ErrRunConflict
		}
		return nil
	}
	r.Status = "released"
	r.Retained = retain
	return b.write(r)
}
func (b *BridgeBackend) Finalize(ctx context.Context, id string) error {
	if err := b.gate.ReserveContext(ctx, id); err != nil {
		return err
	}
	r, err := b.read()
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err == nil && r.Status != "released" {
		return errors.New("scenario reservation has not been released")
	}
	if err = b.manager.EndScenarioFence(id); err != nil {
		return err
	}
	return b.gate.Release(id)
}
