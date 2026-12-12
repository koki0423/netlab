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
	"netlab/internal/transaction"
)

// IngressBackend supports unowned or verified, exclusively owned Endpoint
// ingress targets under the Agent's control gate and recovery fence.
type IngressBackend struct {
	manager *transaction.Manager
	gate    *ControlGate
	path    string
}
type ingressTarget struct {
	Target   string                       `json:"target"`
	Baseline transaction.Step             `json:"baseline"`
	Initial  *transaction.StepTransaction `json:"initial,omitempty"`
}
type ingressReservation struct {
	SchemaVersion int             `json:"schema_version"`
	RunID         string          `json:"run_id"`
	User          string          `json:"user"`
	Status        string          `json:"status"`
	Retained      bool            `json:"retained"`
	Targets       []ingressTarget `json:"targets"`
	Events        []Event         `json:"events"`
}

func NewIngressBackend(manager *transaction.Manager, gate *ControlGate, dir string) (*IngressBackend, error) {
	if manager == nil || gate == nil {
		return nil, errors.New("manager and control gate required")
	}
	if _, err := NewFileRunJournal(dir); err != nil {
		return nil, err
	}
	return &IngressBackend{manager: manager, gate: gate, path: filepath.Join(dir, "scenario-ingress.json")}, nil
}
func (b *IngressBackend) ValidateDefinition(s Scenario, bindings Bindings) error {
	if s.Mode != "endpoint" || bindings.PortA != "" || bindings.PortB != "" {
		return errors.New("ingress backend only supports endpoint mode")
	}
	seen := map[string]bool{}
	for _, event := range s.Events {
		if event.EndpointDirection() != "ingress" {
			return errors.New("egress is not supported by this backend")
		}
		seen[event.Target] = true
		if len(seen) > 64 {
			return errors.New("too many scenario targets")
		}
	}
	return nil
}
func (b *IngressBackend) read() (ingressReservation, error) {
	var r ingressReservation
	info, err := os.Lstat(b.path)
	if errors.Is(err, os.ErrNotExist) {
		return r, os.ErrNotExist
	}
	if err != nil {
		return r, err
	}
	if !info.Mode().IsRegular() || info.Size() > 4<<20 {
		return r, errors.New("invalid ingress reservation file")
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
	if r.SchemaVersion != 1 || r.User == "" || len(r.User) > 64 || (r.Status != "active" && r.Status != "released") || len(r.Targets) == 0 || len(r.Targets) > 64 || len(r.Events) == 0 || len(r.Events) > MaxEvents {
		return r, errors.New("invalid ingress reservation")
	}
	if _, err = uuid.Parse(r.RunID); err != nil {
		return r, errors.New("invalid reservation run id")
	}
	seen := map[string]bool{}
	for _, v := range r.Targets {
		if v.Target == "" || len(v.Target) > 256 || seen[v.Target] {
			return r, errors.New("invalid ingress reservation target")
		}
		if v.Initial != nil {
			if v.Initial.ID == "" || v.Initial.Status != "confirmed" || v.Initial.User != r.User || v.Initial.Target != v.Target || v.Initial.Kind != "" || v.Initial.Desired == nil || v.Initial.SharedLegacy || v.Baseline.Kind != "" {
				return r, errors.New("invalid initial ingress owner")
			}
			seen[v.Target] = true
			continue
		}
		if v.Baseline.Kind != "add_ingress_qdisc" {
			return r, errors.New("invalid ingress baseline")
		}
		var meta struct {
			Target string `json:"target"`
		}
		if err = json.Unmarshal(v.Baseline.Data, &meta); err != nil || meta.Target != v.Target {
			return r, errors.New("ingress baseline mismatch")
		}
		seen[v.Target] = true
	}
	for _, event := range r.Events {
		if !seen[event.Target] || event.EndpointDirection() != "ingress" {
			return r, errors.New("invalid reservation event")
		}
	}
	return r, nil
}
func (b *IngressBackend) write(r ingressReservation) error {
	raw, err := json.Marshal(r)
	if err != nil {
		return err
	}
	if len(raw) > 4<<20 {
		return errors.New("reservation too large")
	}
	return writeScenarioFile(b.path, raw)
}
func (b *IngressBackend) Prepare(ctx context.Context, id, user string, s Scenario, bindings Bindings) error {
	return b.prepare(ctx, id, user, s, bindings, nil)
}
func (b *IngressBackend) prepare(ctx context.Context, id, user string, s Scenario, bindings Bindings, shared map[string]egressTarget) error {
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
	r := ingressReservation{SchemaVersion: 1, RunID: id, User: user, Status: "active", Events: append([]Event(nil), s.Events...)}
	seen := map[string]bool{}
	for _, event := range s.Events {
		if seen[event.Target] {
			continue
		}
		seen[event.Target] = true
		var initial *transaction.StepTransaction
		for _, owner := range b.manager.LocalStepStatuses() {
			if owner.Target == event.Target || owner.SecondaryTarget == event.Target {
				if initial != nil || owner.User != user || owner.Target != event.Target || owner.Kind != "" || owner.Status != "confirmed" || owner.Desired == nil || owner.SharedLegacy {
					return errors.New("unsupported existing ingress owner")
				}
				copy := owner
				initial = &copy
			}
		}
		if initial != nil {
			if err := b.manager.VerifyScenarioIngressInitialOrOwned(ctx, id, user, event.Target, *initial, true); err != nil {
				return err
			}
			if reflect.DeepEqual(*initial.Desired, event.Profile) {
				r.Targets = append(r.Targets, ingressTarget{Target: event.Target, Initial: initial})
				continue
			}
		} else {
			state, err := b.manager.Target(ctx, event.Target)
			if err != nil {
				return err
			}
			if state.Desired != nil {
				initial, ok := shared[event.Target]
				if !ok || initial.Initial == nil {
					return errors.New("target already has an egress owner")
				}
				if err = b.manager.VerifyScenarioEgressInitialOrOwned(ctx, id, event.Target, *initial.Initial); err != nil {
					return err
				}
			}
			if state.Pending || state.Degraded {
				return errors.New("target already owned, pending or degraded")
			}
		}
		plan, err := b.manager.PlanIngress(ctx, user, event.Target, b.manager.Revision(), event.Profile)
		if err != nil {
			return err
		}
		if initial != nil {
			if plan.UpdateOf != initial.ID || plan.SharedLegacy {
				return errors.New("existing ingress ownership changed")
			}
			r.Targets = append(r.Targets, ingressTarget{Target: event.Target, Initial: initial})
			continue
		}
		_, allowShared := shared[event.Target]
		if plan.UpdateOf != "" || (plan.SharedLegacy && !allowShared) || (!plan.SharedLegacy && allowShared) {
			return errors.New("existing ingress ownership is not supported")
		}
		var baseline transaction.Step
		for _, step := range plan.Steps {
			if step.Kind == "add_ingress_qdisc" {
				if baseline.Kind != "" {
					return errors.New("duplicate ingress baseline")
				}
				baseline = step
			}
		}
		if baseline.Kind == "" {
			return errors.New("ingress baseline missing")
		}
		r.Targets = append(r.Targets, ingressTarget{Target: event.Target, Baseline: baseline})
	}
	if len(r.Targets) == 0 {
		return errors.New("no scenario target")
	}
	_, slots := b.manager.OperationSlots()
	if slots < len(s.Events)+2*len(r.Targets)+8 {
		return errors.New("insufficient transaction journal capacity for scenario and recovery")
	}
	if err = b.write(r); err != nil {
		return err
	}
	return b.manager.BeginScenarioFence(id)
}
func (b *IngressBackend) Apply(ctx context.Context, id string, index int, event Event) error {
	return b.apply(ctx, id, index, event, false)
}
func (b *IngressBackend) apply(ctx context.Context, id string, index int, event Event, allowShared bool) error {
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
	owner := b.manager.OwnedStepKind(r.User, event.Target, "")
	if owner != nil {
		var initial *transaction.StepTransaction
		for _, target := range r.Targets {
			if target.Target == event.Target {
				initial = target.Initial
				break
			}
		}
		if initial != nil {
			if err := b.manager.VerifyScenarioIngressInitialOrOwned(ctx, id, r.User, event.Target, *initial, false); err != nil {
				return err
			}
		} else if !strings.HasPrefix(owner.IdempotencyKey, "scenario:"+id+":") {
			return transaction.ErrConflict
		}
		if owner.Desired != nil && reflect.DeepEqual(*owner.Desired, event.Profile) {
			return b.manager.CheckDrift(ctx)
		}
	}
	_, slots := b.manager.OperationSlots()
	if slots <= len(r.Targets)+1 {
		return errors.New("transaction journal capacity reserved for recovery")
	}
	plan, err := b.manager.PlanIngress(ctx, r.User, event.Target, b.manager.Revision(), event.Profile)
	if err != nil {
		return err
	}
	if (owner == nil && (plan.UpdateOf != "" || (plan.SharedLegacy && !allowShared))) || (owner != nil && (plan.UpdateOf != owner.ID || (plan.SharedLegacy && !allowShared))) {
		return transaction.ErrConflict
	}
	op, err := b.manager.ApplyStepsKind(ctx, r.User, plan.ID, fmt.Sprintf("scenario:%s:ingress:%d", id, index), "")
	if err != nil {
		return err
	}
	_, err = b.manager.ConfirmStepsKind(ctx, r.User, op.ID, "")
	return err
}
func (b *IngressBackend) Restore(ctx context.Context, id string, mayHaveMutated bool) error {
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
	if err = b.undo(ctx, id, r, mayHaveMutated); err != nil {
		return err
	}
	return b.verify(ctx, id, r, mayHaveMutated)
}
func (b *IngressBackend) undo(ctx context.Context, id string, r ingressReservation, mayHaveMutated bool) error {
	if active := b.manager.ActiveStep(r.User); active != nil {
		if !strings.HasPrefix(active.IdempotencyKey, "scenario:"+id+":") {
			return transaction.ErrConflict
		}
		if _, err := b.manager.RollbackStepOperation(ctx, r.User, active.ID); err != nil {
			return err
		}
	}
	for i := len(r.Targets) - 1; i >= 0; i-- {
		target := r.Targets[i]
		if target.Initial != nil {
			if err := b.manager.VerifyScenarioIngressInitialOrOwned(ctx, id, r.User, target.Target, *target.Initial, !mayHaveMutated); err != nil {
				return err
			}
			owner := b.manager.OwnedStepKind(r.User, target.Target, "")
			if owner == nil || owner.Desired == nil {
				return transaction.ErrConflict
			}
			if !reflect.DeepEqual(*owner.Desired, *target.Initial.Desired) {
				plan, err := b.manager.PlanIngress(ctx, r.User, target.Target, b.manager.Revision(), *target.Initial.Desired)
				if err != nil {
					return err
				}
				if plan.UpdateOf != target.Initial.ID || plan.SharedLegacy {
					return transaction.ErrConflict
				}
				op, err := b.manager.ApplyStepsKind(ctx, r.User, plan.ID, fmt.Sprintf("scenario:%s:ingress-restore:%s", id, uuid.NewString()), "")
				if err != nil {
					return err
				}
				if _, err = b.manager.ConfirmStepsKind(ctx, r.User, op.ID, ""); err != nil {
					return err
				}
			}
			continue
		}
		owner := b.manager.OwnedStepKind(r.User, target.Target, "")
		kind := ""
		if duplex := b.manager.OwnedStepKind(r.User, target.Target, "duplex"); duplex != nil {
			if owner != nil {
				return transaction.ErrConflict
			}
			owner = duplex
			kind = "duplex"
		}
		if owner != nil {
			if !strings.HasPrefix(owner.IdempotencyKey, "scenario:"+id+":") {
				return transaction.ErrConflict
			}
			if _, err := b.manager.RestoreOwnedStepsKind(ctx, r.User, owner.ID, kind); err != nil {
				return err
			}
		}
	}
	return nil
}
func (b *IngressBackend) verify(ctx context.Context, id string, r ingressReservation, mayHaveMutated bool) error {
	for _, target := range r.Targets {
		if target.Initial != nil {
			if err := b.manager.VerifyScenarioIngressInitialOrOwned(ctx, id, r.User, target.Target, *target.Initial, !mayHaveMutated); err != nil {
				return err
			}
			owner := b.manager.OwnedStepKind(r.User, target.Target, "")
			if owner == nil || owner.Desired == nil || !reflect.DeepEqual(*owner.Desired, *target.Initial.Desired) {
				return transaction.ErrConflict
			}
			continue
		}
		if err := b.manager.VerifyScenarioIngressBaseline(ctx, id, r.User, target.Target, target.Baseline, mayHaveMutated); err != nil {
			return err
		}
	}
	return nil
}
func (b *IngressBackend) Release(_ context.Context, id string, retain bool) error {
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
func (b *IngressBackend) Finalize(ctx context.Context, id string) error {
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
