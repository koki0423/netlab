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

// EgressBackend supports Endpoint egress from a verified unowned or already
// owned baseline. All external mutations must pass through its control gate.
type EgressBackend struct {
	manager *transaction.Manager
	gate    *ControlGate
	path    string
}
type egressTarget struct {
	Target              string                       `json:"target"`
	BaselineFingerprint string                       `json:"baseline_fingerprint"`
	Probe               domain.Profile               `json:"probe"`
	Initial             *transaction.Snapshot        `json:"initial,omitempty"`
	InitialIngress      *transaction.StepTransaction `json:"initial_ingress,omitempty"`
}
type egressReservation struct {
	SchemaVersion int            `json:"schema_version"`
	RunID         string         `json:"run_id"`
	User          string         `json:"user"`
	Status        string         `json:"status"`
	Retained      bool           `json:"retained"`
	Targets       []egressTarget `json:"targets"`
	Events        []Event        `json:"events"`
}

func NewEgressBackend(manager *transaction.Manager, gate *ControlGate, dir string) (*EgressBackend, error) {
	if manager == nil || gate == nil {
		return nil, errors.New("manager and control gate required")
	}
	if _, err := NewFileRunJournal(dir); err != nil {
		return nil, err
	}
	return &EgressBackend{manager: manager, gate: gate, path: filepath.Join(dir, "scenario-egress.json")}, nil
}
func (b *EgressBackend) read() (egressReservation, error) {
	var r egressReservation
	info, err := os.Lstat(b.path)
	if errors.Is(err, os.ErrNotExist) {
		return r, os.ErrNotExist
	}
	if err != nil {
		return r, err
	}
	if !info.Mode().IsRegular() || info.Size() > 4<<20 {
		return r, errors.New("invalid scenario reservation file")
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
		return r, errors.New("invalid reservation record")
	}
	if _, err = uuid.Parse(r.RunID); err != nil {
		return r, errors.New("invalid reservation run id")
	}
	seen := map[string]bool{}
	for _, v := range r.Targets {
		if v.Target == "" || len(v.Target) > 256 || (v.InitialIngress == nil && v.BaselineFingerprint == "") || len(v.BaselineFingerprint) > 256 || seen[v.Target] {
			return r, errors.New("invalid reservation target")
		}
		seen[v.Target] = true
		if owner := v.InitialIngress; owner != nil && (v.Initial != nil || v.BaselineFingerprint != "" || owner.ID == "" || owner.User != r.User || owner.Target != v.Target || owner.Status != "confirmed" || owner.Kind != "" || owner.SharedLegacy || owner.Desired == nil || owner.SecondaryTarget != "" || owner.SecondaryDesired != nil || owner.DisabledDirection != "") {
			return r, errors.New("invalid initial ingress ownership for egress")
		}
		if v.Initial != nil && (v.Initial.Target != v.Target || v.Initial.Profile == nil || v.Initial.Fingerprint == "" || v.Initial.OwnershipSeed == 0 || v.Initial.BaselineFingerprint != v.BaselineFingerprint) {
			return r, errors.New("invalid initial egress ownership")
		}
	}
	for _, event := range r.Events {
		if !seen[event.Target] || event.EndpointDirection() != "egress" {
			return r, errors.New("invalid reservation event")
		}
	}
	return r, nil
}
func (b *EgressBackend) write(r egressReservation) error {
	raw, err := json.Marshal(r)
	if err != nil {
		return err
	}
	if len(raw) > 4<<20 {
		return errors.New("reservation too large")
	}
	return writeScenarioFile(b.path, raw)
}
func (b *EgressBackend) ValidateDefinition(s Scenario, bindings Bindings) error {
	if s.Mode != "endpoint" || bindings.PortA != "" || bindings.PortB != "" {
		return errors.New("egress backend only supports endpoint mode")
	}
	seen := map[string]bool{}
	for _, event := range s.Events {
		if event.EndpointDirection() != "egress" {
			return errors.New("ingress is not supported by this backend")
		}
		seen[event.Target] = true
		if len(seen) > 64 {
			return errors.New("too many scenario targets")
		}
	}
	return nil
}
func (b *EgressBackend) Prepare(ctx context.Context, id, user string, s Scenario, bindings Bindings) error {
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
	reservation := egressReservation{SchemaVersion: 1, RunID: id, User: user, Status: "active", Events: append([]Event(nil), s.Events...)}
	seen := map[string]bool{}
	promoted := map[string]bool{}
	for _, event := range s.Events {
		if event.EndpointDirection() != "egress" {
			return errors.New("ingress is not supported by this backend")
		}
		if seen[event.Target] {
			continue
		}
		seen[event.Target] = true
		if len(seen) > 64 {
			return errors.New("too many scenario targets")
		}
		if owner := b.manager.OwnedStepKind(user, event.Target, ""); owner != nil && !owner.SharedLegacy {
			if _, err := b.manager.ScenarioIngressOwner(ctx, id, user, event.Target, *owner, true); err != nil {
				return err
			}
			plan, err := b.manager.PlanIngressPromotion(ctx, user, event.Target, b.manager.Revision(), event.Profile)
			if err != nil {
				return err
			}
			if plan.UpdateOf != owner.ID {
				return transaction.ErrConflict
			}
			promoted[event.Target] = true
			reservation.Targets = append(reservation.Targets, egressTarget{Target: event.Target, InitialIngress: owner})
			continue
		}
		state, err := b.manager.Target(ctx, event.Target)
		if err != nil {
			return err
		}
		if state.Pending || state.Degraded || (state.Desired != nil && !state.InSync) {
			return errors.New("egress target pending, degraded or out of sync")
		}
		plan, err := b.manager.Plan(ctx, user, event.Target, b.manager.Revision(), event.Profile)
		if err != nil {
			return err
		}
		if plan.Before.Fingerprint == "" {
			return errors.New("unsupported initial egress state")
		}
		target := egressTarget{Target: event.Target, BaselineFingerprint: plan.Before.Fingerprint, Probe: event.Profile}
		if plan.Before.Profile != nil {
			if plan.Before.OwnershipSeed == 0 || plan.Before.BaselineFingerprint == "" || state.Desired == nil || !reflect.DeepEqual(*state.Desired, *plan.Before.Profile) {
				return errors.New("invalid existing egress owner")
			}
			target.BaselineFingerprint = plan.Before.BaselineFingerprint
			initial := plan.Before
			target.Initial = &initial
		}
		reservation.Targets = append(reservation.Targets, target)
	}
	if len(reservation.Targets) == 0 {
		return errors.New("no scenario target")
	}
	// Preserve space for restoration and bounded retries after interruption.
	stepEvents := 0
	for _, event := range s.Events {
		if promoted[event.Target] {
			stepEvents++
		}
	}
	slots, stepSlots := b.manager.OperationSlots()
	if (stepEvents < len(s.Events) && slots < len(s.Events)-stepEvents+2*(len(seen)-len(promoted))+8) || (stepEvents > 0 && stepSlots < stepEvents+2*len(promoted)+8) {
		return errors.New("insufficient transaction journal capacity for scenario and recovery")
	}
	if err := b.write(reservation); err != nil {
		return err
	}
	return b.manager.BeginScenarioFence(id)
}
func (b *EgressBackend) Apply(ctx context.Context, id string, index int, event Event) error {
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
	var baseline string
	for _, target := range r.Targets {
		if target.Target == event.Target {
			if target.InitialIngress != nil {
				return b.applyFromIngress(ctx, r, target, event, fmt.Sprint(index))
			}
			baseline = target.BaselineFingerprint
			break
		}
	}
	if baseline == "" {
		return ErrRunConflict
	}
	slots, _ := b.manager.OperationSlots()
	if slots <= len(r.Targets)+1 {
		return errors.New("transaction journal capacity reserved for recovery")
	}
	plan, err := b.manager.Plan(ctx, r.User, event.Target, b.manager.Revision(), event.Profile)
	if err != nil {
		return err
	}
	if plan.Before.Profile == nil {
		if plan.Before.Fingerprint != baseline {
			return transaction.ErrConflict
		}
	} else if plan.Before.BaselineFingerprint != baseline {
		return transaction.ErrConflict
	}
	op, err := b.manager.Apply(ctx, r.User, plan.ID, fmt.Sprintf("scenario:%s:%d", id, index))
	if err != nil {
		return err
	}
	_, err = b.manager.Confirm(r.User, op.ID)
	return err
}
func (b *EgressBackend) Restore(ctx context.Context, id string, mayHaveMutated bool) error {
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
	if active := b.manager.Active(r.User); active != nil {
		if !strings.HasPrefix(active.IdempotencyKey, "scenario:"+id+":") {
			return transaction.ErrConflict
		}
		if _, err = b.manager.Rollback(ctx, r.User, active.ID); err != nil {
			return err
		}
	}
	if active := b.manager.ActiveStep(r.User); active != nil {
		if !strings.HasPrefix(active.IdempotencyKey, "scenario:"+id+":") {
			return transaction.ErrConflict
		}
		if _, err = b.manager.RollbackStepOperation(ctx, r.User, active.ID); err != nil {
			return err
		}
	}
	for i := len(r.Targets) - 1; i >= 0; i-- {
		target := r.Targets[i]
		if target.InitialIngress != nil {
			if err := b.restoreFromIngress(ctx, r, target, mayHaveMutated); err != nil {
				return err
			}
			continue
		}
		current, err := b.manager.Target(ctx, target.Target)
		if err != nil {
			return err
		}
		if current.Degraded || current.Pending {
			return transaction.ErrDegraded
		}
		if target.Initial != nil {
			if !mayHaveMutated && b.manager.ScenarioFence() == "" {
				// Prepare may have saved the reservation but failed before the
				// fence became durable. With no Apply intent, verify the exact
				// initial owner without making a kernel change.
				plan, e := b.manager.Plan(ctx, r.User, target.Target, b.manager.Revision(), *target.Initial.Profile)
				if e != nil {
					return e
				}
				if plan.Before.Fingerprint != target.Initial.Fingerprint || plan.Before.OwnershipSeed != target.Initial.OwnershipSeed || plan.Before.BaselineFingerprint != target.Initial.BaselineFingerprint || plan.Before.Profile == nil || !reflect.DeepEqual(*plan.Before.Profile, *target.Initial.Profile) {
					return transaction.ErrConflict
				}
				continue
			}
			if err = b.manager.VerifyScenarioEgressInitialOrOwned(ctx, id, target.Target, *target.Initial); err != nil {
				return err
			}
			plan, e := b.manager.Plan(ctx, r.User, target.Target, b.manager.Revision(), *target.Initial.Profile)
			if e != nil {
				return e
			}
			if plan.Before.Profile == nil || plan.Before.BaselineFingerprint != target.BaselineFingerprint {
				return transaction.ErrConflict
			}
			if !reflect.DeepEqual(*plan.Before.Profile, *target.Initial.Profile) {
				op, e := b.manager.Apply(ctx, r.User, plan.ID, fmt.Sprintf("scenario:%s:restore:%s", id, uuid.NewString()))
				if e != nil {
					return e
				}
				if _, e = b.manager.Confirm(r.User, op.ID); e != nil {
					return e
				}
			}
			if err = b.manager.VerifyScenarioEgressInitialOrOwned(ctx, id, target.Target, *target.Initial); err != nil {
				return err
			}
			verified, e := b.manager.Target(ctx, target.Target)
			if e != nil {
				return e
			}
			if !verified.InSync || verified.Desired == nil || !reflect.DeepEqual(*verified.Desired, *target.Initial.Profile) {
				return transaction.ErrConflict
			}
			continue
		}
		if current.Desired != nil {
			plan, err := b.manager.PlanDisable(ctx, r.User, target.Target, b.manager.Revision())
			if err != nil {
				return err
			}
			if plan.Before.BaselineFingerprint != target.BaselineFingerprint {
				return transaction.ErrConflict
			}
			op, err := b.manager.Apply(ctx, r.User, plan.ID, fmt.Sprintf("scenario:%s:restore:%s", id, uuid.NewString()))
			if err != nil {
				return err
			}
			if _, err = b.manager.Confirm(r.User, op.ID); err != nil {
				return err
			}
		}
		plan, err := b.manager.Plan(ctx, r.User, target.Target, b.manager.Revision(), target.Probe)
		if err != nil {
			return err
		}
		if plan.Before.Profile != nil || plan.Before.Fingerprint != target.BaselineFingerprint {
			return transaction.ErrConflict
		}
	}
	return nil
}
func (b *EgressBackend) Release(ctx context.Context, id string, retain bool) error {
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
	if retain {
		last := make(map[string]domain.Profile)
		for _, event := range r.Events {
			last[event.Target] = event.Profile
		}
		for _, target := range r.Targets {
			if target.InitialIngress == nil {
				continue
			}
			owner, err := b.manager.ScenarioIngressOwner(ctx, id, r.User, target.Target, *target.InitialIngress, false)
			if err != nil {
				return err
			}
			if owner.Kind != "duplex" || owner.DisabledDirection != "" || owner.SecondaryDesired == nil || !reflect.DeepEqual(*owner.SecondaryDesired, last[target.Target]) {
				return transaction.ErrConflict
			}
		}
	}
	r.Status = "released"
	r.Retained = retain
	if err = b.write(r); err != nil {
		return err
	}
	return nil
}

// Finalize is called only after the terminal run state was durably saved.
func (b *EgressBackend) Finalize(ctx context.Context, id string) error {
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
	if err == nil && r.RunID != id && r.Status != "released" {
		return ErrRunConflict
	}
	if err = b.manager.EndScenarioFence(id); err != nil {
		return err
	}
	return b.gate.Release(id)
}
