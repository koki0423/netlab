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

// ownedDuplexBackend retains one pre-existing duplex graph while applying
// complete profiles one direction at a time.
type ownedDuplexBackend struct {
	manager *transaction.Manager
	gate    *ControlGate
	path    string
}
type ownedDuplexReservation struct {
	SchemaVersion int                         `json:"schema_version"`
	RunID         string                      `json:"run_id"`
	User          string                      `json:"user"`
	Status        string                      `json:"status"`
	Retained      bool                        `json:"retained"`
	Initial       transaction.StepTransaction `json:"initial"`
	Events        []Event                     `json:"events"`
}

func newOwnedDuplexBackend(manager *transaction.Manager, gate *ControlGate, dir string) *ownedDuplexBackend {
	return &ownedDuplexBackend{manager: manager, gate: gate, path: filepath.Join(dir, "scenario-owned-duplex.json")}
}
func (b *ownedDuplexBackend) read() (ownedDuplexReservation, error) {
	var r ownedDuplexReservation
	info, err := os.Lstat(b.path)
	if err != nil {
		return r, err
	}
	if !info.Mode().IsRegular() || info.Size() > 4<<20 {
		return r, errors.New("invalid duplex reservation file")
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
		return r, errors.New("invalid duplex reservation trailing data")
	}
	if _, err = uuid.Parse(r.RunID); err != nil {
		return r, err
	}
	if r.SchemaVersion != 1 || r.User == "" || len(r.User) > 64 || (r.Status != "active" && r.Status != "released") || r.Initial.ID == "" || r.Initial.User != r.User || r.Initial.Status != "confirmed" || r.Initial.Kind != "duplex" || r.Initial.Target == "" || r.Initial.SecondaryTarget != "" || r.Initial.Desired == nil || r.Initial.SecondaryDesired == nil || r.Initial.DisabledDirection != "" || r.Initial.SharedLegacy || len(r.Events) == 0 || len(r.Events) > MaxEvents {
		return r, errors.New("invalid duplex reservation")
	}
	for _, event := range r.Events {
		if event.Target != r.Initial.Target || (event.EndpointDirection() != "ingress" && event.EndpointDirection() != "egress") {
			return r, errors.New("invalid duplex event")
		}
	}
	return r, nil
}
func (b *ownedDuplexBackend) write(r ownedDuplexReservation) error {
	raw, err := json.Marshal(r)
	if err != nil {
		return err
	}
	if len(raw) > 4<<20 {
		return errors.New("duplex reservation too large")
	}
	return writeScenarioFile(b.path, raw)
}
func (b *ownedDuplexBackend) Prepare(ctx context.Context, id, user string, s Scenario, bindings Bindings) error {
	if s.Mode != "endpoint" || bindings.PortA != "" || bindings.PortB != "" || len(s.Events) == 0 {
		return errors.New("invalid owned duplex scenario")
	}
	target := s.Events[0].Target
	for _, event := range s.Events {
		if event.Target != target {
			return errors.New("existing duplex scenarios require a single target")
		}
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
	owner := b.manager.OwnedStepKind(user, target, "duplex")
	if owner == nil || owner.Desired == nil || owner.SecondaryDesired == nil || owner.DisabledDirection != "" || owner.SharedLegacy {
		return errors.New("unsupported existing duplex owner")
	}
	if err = b.manager.VerifyScenarioStepInitialOrOwned(ctx, id, user, target, "", "duplex", *owner, true); err != nil {
		return err
	}
	_, slots := b.manager.OperationSlots()
	if slots < len(s.Events)+10 {
		return errors.New("insufficient transaction journal capacity for scenario and recovery")
	}
	r := ownedDuplexReservation{SchemaVersion: 1, RunID: id, User: user, Status: "active", Initial: *owner, Events: append([]Event(nil), s.Events...)}
	if err = b.write(r); err != nil {
		return err
	}
	return b.manager.BeginScenarioFence(id)
}
func (b *ownedDuplexBackend) Apply(ctx context.Context, id string, index int, event Event) error {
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
	if err = b.manager.VerifyScenarioStepInitialOrOwned(ctx, id, r.User, r.Initial.Target, "", "duplex", r.Initial, false); err != nil {
		return err
	}
	owner := b.manager.OwnedStepKind(r.User, r.Initial.Target, "duplex")
	if owner == nil || owner.Desired == nil || owner.SecondaryDesired == nil {
		return transaction.ErrConflict
	}
	ingress, egress := *owner.Desired, *owner.SecondaryDesired
	if event.EndpointDirection() == "ingress" {
		if reflect.DeepEqual(ingress, event.Profile) {
			return nil
		}
		ingress = event.Profile
	} else {
		if reflect.DeepEqual(egress, event.Profile) {
			return nil
		}
		egress = event.Profile
	}
	_, slots := b.manager.OperationSlots()
	if slots <= 3 {
		return errors.New("transaction journal capacity reserved for recovery")
	}
	plan, err := b.manager.PlanDuplex(ctx, r.User, r.Initial.Target, b.manager.Revision(), ingress, egress)
	if err != nil {
		return err
	}
	if plan.UpdateOf != r.Initial.ID {
		return transaction.ErrConflict
	}
	op, err := b.manager.ApplyStepsKind(ctx, r.User, plan.ID, fmt.Sprintf("scenario:%s:duplex:%d", id, index), "duplex")
	if err != nil {
		return err
	}
	_, err = b.manager.ConfirmStepsKind(ctx, r.User, op.ID, "duplex")
	return err
}
func (b *ownedDuplexBackend) Restore(ctx context.Context, id string, mayHaveMutated bool) error {
	if err := b.gate.ReserveContext(ctx, id); err != nil {
		return err
	}
	r, err := b.read()
	if errors.Is(err, os.ErrNotExist) {
		if mayHaveMutated {
			return errors.New("missing duplex recovery reservation")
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
	if err = b.manager.VerifyScenarioStepInitialOrOwned(ctx, id, r.User, r.Initial.Target, "", "duplex", r.Initial, !mayHaveMutated); err != nil {
		return err
	}
	for _, direction := range []string{"ingress", "egress"} {
		owner := b.manager.OwnedStepKind(r.User, r.Initial.Target, "duplex")
		if owner == nil || owner.Desired == nil || owner.SecondaryDesired == nil {
			return transaction.ErrConflict
		}
		ingress, egress := *owner.Desired, *owner.SecondaryDesired
		if direction == "ingress" {
			if reflect.DeepEqual(ingress, *r.Initial.Desired) {
				continue
			}
			ingress = *r.Initial.Desired
		} else {
			if reflect.DeepEqual(egress, *r.Initial.SecondaryDesired) {
				continue
			}
			egress = *r.Initial.SecondaryDesired
		}
		plan, e := b.manager.PlanDuplex(ctx, r.User, r.Initial.Target, b.manager.Revision(), ingress, egress)
		if e != nil {
			return e
		}
		if plan.UpdateOf != r.Initial.ID {
			return transaction.ErrConflict
		}
		op, e := b.manager.ApplyStepsKind(ctx, r.User, plan.ID, fmt.Sprintf("scenario:%s:duplex-restore:%s", id, uuid.NewString()), "duplex")
		if e != nil {
			return e
		}
		if _, e = b.manager.ConfirmStepsKind(ctx, r.User, op.ID, "duplex"); e != nil {
			return e
		}
	}
	if err = b.manager.VerifyScenarioStepInitialOrOwned(ctx, id, r.User, r.Initial.Target, "", "duplex", r.Initial, !mayHaveMutated); err != nil {
		return err
	}
	owner := b.manager.OwnedStepKind(r.User, r.Initial.Target, "duplex")
	if owner == nil || owner.Desired == nil || owner.SecondaryDesired == nil || !reflect.DeepEqual(*owner.Desired, *r.Initial.Desired) || !reflect.DeepEqual(*owner.SecondaryDesired, *r.Initial.SecondaryDesired) {
		return transaction.ErrConflict
	}
	return nil
}
func (b *ownedDuplexBackend) Release(_ context.Context, id string, retain bool) error {
	r, err := b.read()
	if errors.Is(err, os.ErrNotExist) {
		if retain {
			return errors.New("missing duplex commit reservation")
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
func (b *ownedDuplexBackend) Finalize(ctx context.Context, id string) error {
	if err := b.gate.ReserveContext(ctx, id); err != nil {
		return err
	}
	r, err := b.read()
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err == nil && r.Status != "released" {
		return errors.New("duplex reservation has not been released")
	}
	if err = b.manager.EndScenarioFence(id); err != nil {
		return err
	}
	return b.gate.Release(id)
}
