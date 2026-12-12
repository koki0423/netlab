package transaction

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"

	"github.com/google/uuid"
)

// Scope each update to the exact saved ingress graph, including its original
// profile and IFB identity. A reservation for another baseline cannot use it.
func ScenarioIngressKey(run string, initial StepTransaction) (string, error) {
	if _, err := uuid.Parse(run); err != nil {
		return "", err
	}
	data, err := json.Marshal(initial)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return fmt.Sprintf("scenario:%s:%x:", run, sum[:16]), nil
}

// ScenarioIngressOwner verifies either the exact starting state or the last
// confirmed update for that reservation, along with the live kernel graph.
func (m *Manager) ScenarioIngressOwner(ctx context.Context, run, user, target string, initial StepTransaction, allowUnfenced bool) (StepTransaction, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.scenarioIngressOwnerLocked(ctx, run, user, target, initial, allowUnfenced)
}

func (m *Manager) scenarioIngressOwnerLocked(ctx context.Context, run, user, target string, initial StepTransaction, allowUnfenced bool) (StepTransaction, error) {
	var zero StepTransaction
	key, err := ScenarioIngressKey(run, initial)
	if err != nil {
		return zero, err
	}
	if m.closed {
		return zero, ErrClosed
	}
	if m.state.Degraded {
		return zero, ErrDegraded
	}
	if initial.ID == "" || initial.User != user || initial.Target != target || initial.Status != "confirmed" || initial.Kind != "" || initial.SharedLegacy || initial.Desired == nil || initial.SecondaryDesired != nil || initial.SecondaryTarget != "" || initial.DisabledDirection != "" {
		return zero, ErrConflict
	}
	if m.state.Active != nil || m.state.StepRecovery != nil || (m.state.ScenarioFence != run && !(allowUnfenced && m.state.ScenarioFence == "")) {
		return zero, ErrConflict
	}
	owner, ok := m.state.StepOwners[initial.ID]
	if _, shared := m.state.Owned[target]; shared || !ok || owner.ID != initial.ID || owner.PlanID != initial.PlanID || owner.IdempotencyKey != initial.IdempotencyKey || !owner.Deadline.Equal(initial.Deadline) || owner.User != user || owner.Target != target || owner.Status != "confirmed" || owner.SharedLegacy || owner.SecondaryTarget != "" || owner.Desired == nil || (owner.Kind != "" && owner.Kind != "duplex") || (owner.Kind == "duplex" && owner.SecondaryDesired == nil) {
		return zero, ErrConflict
	}
	comparable := owner
	comparable.Deadline = initial.Deadline // JSON omits the monotonic clock.
	if !reflect.DeepEqual(comparable, initial) {
		last, ok := m.state.StepOperations[owner.LastUpdateID]
		if m.state.ScenarioFence != run || !ok || last.ID != owner.LastUpdateID || last.UpdateOf != initial.ID || last.User != user || last.Target != target || last.Status != "confirmed" || !strings.HasPrefix(last.IdempotencyKey, key) {
			return zero, ErrConflict
		}
	}
	if err = m.verifyLegacyOwnedLocked(ctx); err != nil {
		return zero, err
	}
	if err = m.verifyOwnedStepsLocked(ctx); err != nil {
		return zero, err
	}
	return cloneSteps(owner), nil
}

// FinishScenarioIngressRestore drops the dormant egress metadata only after
// the separately journalled kernel disable and the surviving ingress graph
// are verified. A restart between the two writes can repeat this operation.
func (m *Manager) FinishScenarioIngressRestore(ctx context.Context, run, user, target string, initial StepTransaction) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	owner, err := m.scenarioIngressOwnerLocked(ctx, run, user, target, initial, false)
	if err != nil {
		return err
	}
	last := m.state.StepOperations[owner.LastUpdateID]
	if owner.Kind != "duplex" || owner.DisabledDirection != "egress" || last.Kind != "duplex" || last.DisabledDirection != "egress" || !reflect.DeepEqual(owner.Desired, initial.Desired) {
		return ErrConflict
	}
	backend, ok := m.stepBackend.(interface {
		ScenarioRestoredIngress(context.Context, StepTransaction, StepTransaction) ([]Step, error)
	})
	if !ok {
		return fmt.Errorf("standalone ingress verification unavailable")
	}
	ctx, err = m.withLegacyStepProof(ctx)
	if err != nil {
		return err
	}
	steps, err := backend.ScenarioRestoredIngress(ctx, cloneSteps(owner), initial)
	if err != nil {
		return err
	}
	restored := owner
	restored.Steps, restored.Attempted = steps, len(steps)
	restored.Kind, restored.DisabledDirection, restored.SecondaryDesired = "", "", nil
	if err = validateOwnedSteps(&restored); err != nil {
		return err
	}
	m.state.StepOwners[owner.ID], m.state.StepOperations[owner.ID] = restored, restored
	m.state.Revision++
	if err = m.journal.Save(m.state); err != nil {
		m.state.StepOwners[owner.ID], m.state.StepOperations[owner.ID] = owner, owner
		m.state.Revision--
	}
	return err
}
