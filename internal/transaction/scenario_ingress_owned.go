package transaction

import (
	"context"
	"errors"
	"reflect"
	"strings"

	"github.com/google/uuid"
)

// VerifyScenarioIngressInitialOrOwned checks the original owner identity,
// kernel state and the journal provenance of its current profile under one lock.
func (m *Manager) VerifyScenarioIngressInitialOrOwned(ctx context.Context, id, user, target string, initial StepTransaction, allowUnfenced bool) error {
	return m.VerifyScenarioStepInitialOrOwned(ctx, id, user, target, "", "", initial, allowUnfenced)
}

// VerifyScenarioStepInitialOrOwned validates an initial ingress or bridge
// graph and accepts only updates journalled by the same scenario.
func (m *Manager) VerifyScenarioStepInitialOrOwned(ctx context.Context, id, user, target, secondary, kind string, initial StepTransaction, allowUnfenced bool) error {
	if _, err := uuid.Parse(id); err != nil || initial.ID == "" || initial.User != user || initial.Target != target || initial.SecondaryTarget != secondary || initial.Status != "confirmed" || initial.Kind != kind || (kind != "" && kind != "bridge" && kind != "duplex") || initial.Desired == nil || initial.SharedLegacy || (kind == "bridge" && (secondary == "" || initial.SecondaryDesired == nil)) || (kind == "duplex" && (secondary != "" || initial.SecondaryDesired == nil)) || (kind == "" && (secondary != "" || initial.SecondaryDesired != nil)) {
		return errors.New("invalid initial step ownership")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return ErrClosed
	}
	if m.state.Degraded {
		return ErrDegraded
	}
	if m.state.Active != nil || m.state.StepRecovery != nil || (m.state.ScenarioFence != id && !(allowUnfenced && m.state.ScenarioFence == "")) {
		return ErrConflict
	}
	if _, owned := m.state.Owned[target]; owned {
		return ErrConflict
	}
	if secondary != "" {
		if _, owned := m.state.Owned[secondary]; owned {
			return ErrConflict
		}
	}
	if err := m.verifyLegacyOwnedLocked(ctx); err != nil {
		return err
	}
	if err := m.verifyOwnedStepsLocked(ctx); err != nil {
		return err
	}
	owner, ok := m.state.StepOwners[initial.ID]
	if !ok || owner.ID != initial.ID || owner.User != initial.User || owner.PlanID != initial.PlanID || owner.IdempotencyKey != initial.IdempotencyKey || owner.Target != target || owner.Kind != kind || owner.SecondaryTarget != secondary || owner.SharedLegacy || owner.Desired == nil || owner.Status != "confirmed" || owner.DisabledDirection != "" || (kind != "" && owner.SecondaryDesired == nil) {
		return ErrConflict
	}
	if owner.Deadline.Equal(initial.Deadline) {
		// JSON persistence removes time.Time's in-process monotonic component.
		comparable := owner
		comparable.Deadline = initial.Deadline
		if reflect.DeepEqual(comparable, initial) {
			return nil
		}
	}
	if allowUnfenced && m.state.ScenarioFence == "" {
		return ErrConflict
	}
	for _, op := range m.state.StepOperations {
		if op.Status == "confirmed" && op.UpdateOf == initial.ID && op.User == user && op.Target == target && op.SecondaryTarget == secondary && op.Kind == kind && op.Desired != nil && strings.HasPrefix(op.IdempotencyKey, "scenario:"+id+":") && reflect.DeepEqual(*op.Desired, *owner.Desired) && reflect.DeepEqual(op.SecondaryDesired, owner.SecondaryDesired) {
			return nil
		}
	}
	return ErrConflict
}
