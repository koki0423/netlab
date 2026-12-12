package transaction

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/google/uuid"
)

// VerifyScenarioIngressBaseline verifies the original source qdisc and the
// absence of every IFB created by this scenario. It never changes the kernel.
func (m *Manager) VerifyScenarioIngressBaseline(ctx context.Context, id, user, target string, baseline Step, mayHaveMutated bool) error {
	if _, err := uuid.Parse(id); err != nil {
		return errors.New("invalid scenario id")
	}
	if user == "" || target == "" || baseline.Kind != "add_ingress_qdisc" {
		return errors.New("invalid ingress baseline")
	}
	var identity struct {
		Target string `json:"target"`
	}
	if err := json.Unmarshal(baseline.Data, &identity); err != nil || identity.Target != target {
		return errors.New("ingress baseline target mismatch")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return ErrClosed
	}
	if m.state.Degraded {
		return ErrDegraded
	}
	if m.state.Active != nil || m.state.StepRecovery != nil {
		return ErrConflict
	}
	if m.state.ScenarioFence != "" && m.state.ScenarioFence != id {
		return ErrConflict
	}
	if mayHaveMutated && m.state.ScenarioFence != id {
		return ErrConflict
	}
	if m.stepBackend == nil {
		return errors.New("step backend unavailable")
	}
	if err := m.verifyLegacyOwnedLocked(ctx); err != nil {
		return err
	}
	proof, err := m.withLegacyStepProof(ctx)
	if err != nil {
		return err
	}
	proof, err = m.stepOwnershipContext(proof)
	if err != nil {
		return err
	}
	state, err := m.stepBackend.InspectStep(proof, baseline)
	if err != nil {
		return err
	}
	if state != StepBefore {
		return ErrConflict
	}
	prefix := "scenario:" + id + ":"
	for _, op := range m.state.StepOperations {
		if op.User != user || op.Target != target || !strings.HasPrefix(op.IdempotencyKey, prefix) || op.UpdateOf != "" {
			continue
		}
		if op.Status != "rolled_back" || len(op.Steps) == 0 || op.Steps[0].Kind != "create_owned_link" {
			return ErrConflict
		}
		var link struct {
			Kind string `json:"kind"`
		}
		if err = json.Unmarshal(op.Steps[0].Data, &link); err != nil || link.Kind != "ifb" {
			return errors.New("invalid scenario IFB record")
		}
		state, err = m.stepBackend.InspectStep(proof, op.Steps[0])
		if err != nil {
			return err
		}
		if state != StepBefore {
			return ErrConflict
		}
	}
	return nil
}
