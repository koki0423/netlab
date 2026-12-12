package transaction

import (
	"context"
	"errors"
	"reflect"
	"strings"

	"github.com/google/uuid"
)

// VerifyScenarioEgressInitialOrOwned proves the currently confirmed egress
// state is either the exact initial owner or an operation from this run.
// A shared baseline alone does not prove that a later owner belongs to it.
func (m *Manager) VerifyScenarioEgressInitialOrOwned(ctx context.Context, id, target string, initial Snapshot) error {
	if initial.Target != target || initial.Profile == nil || initial.Fingerprint == "" || initial.OwnershipSeed == 0 || initial.BaselineFingerprint == "" {
		return errors.New("invalid initial egress ownership")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.verifyScenarioEgressOwnershipLocked(ctx, id, target, initial.BaselineFingerprint); err != nil {
		return err
	}
	owned, ok := m.state.Owned[target]
	if !ok || owned.BaselineFingerprint != initial.BaselineFingerprint {
		return ErrConflict
	}
	if owned.Fingerprint == initial.Fingerprint && owned.OwnershipSeed == initial.OwnershipSeed && reflect.DeepEqual(owned.Profile, *initial.Profile) {
		return nil
	}
	for _, op := range m.state.Operations {
		if op.Status == "confirmed" && !op.Disable && op.Before.Target == target && strings.HasPrefix(op.IdempotencyKey, "scenario:"+id+":") && op.AppliedFingerprint == owned.Fingerprint && op.OwnershipSeed == owned.OwnershipSeed && reflect.DeepEqual(op.Desired, owned.Profile) {
			return nil
		}
	}
	return ErrConflict
}

// VerifyScenarioEgressOwnership proves an existing netem still belongs to the
// manager and retains the scenario's original baseline fingerprint.
func (m *Manager) VerifyScenarioEgressOwnership(ctx context.Context, id, target, baseline string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.verifyScenarioEgressOwnershipLocked(ctx, id, target, baseline)
}

func (m *Manager) verifyScenarioEgressOwnershipLocked(ctx context.Context, id, target, baseline string) error {
	if _, err := uuid.Parse(id); err != nil || target == "" || baseline == "" {
		return errors.New("invalid scenario egress proof")
	}
	if m.closed {
		return ErrClosed
	}
	if m.state.Degraded {
		return ErrDegraded
	}
	if m.state.Active != nil || m.state.StepRecovery != nil || m.state.ScenarioFence != id {
		return ErrConflict
	}
	owned, ok := m.state.Owned[target]
	if !ok || owned.BaselineFingerprint != baseline {
		return ErrConflict
	}
	if err := m.verifyOwnedStepsLocked(ctx); err != nil {
		return err
	}
	proof, err := m.withSharedLegacyEgress(ctx, target)
	if err != nil {
		return err
	}
	observed, err := m.backend.Inspect(proof, target)
	if err != nil {
		return err
	}
	if observed.Target != target || observed.Protected || observed.Fingerprint != owned.Fingerprint {
		return ErrConflict
	}
	fingerprint, err := m.backend.Verify(proof, observed, owned.Profile, owned.OwnershipSeed, false)
	if err != nil {
		return err
	}
	if fingerprint != owned.Fingerprint {
		return ErrConflict
	}
	return nil
}
