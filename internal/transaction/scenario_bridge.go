package transaction

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/google/uuid"
)

type ScenarioBridgeBaselineVerifier interface {
	VerifyBridgePortBaseline(context.Context, Step) error
}

// VerifyScenarioBridgeBaseline proves both ports are detached and unchanged,
// and that each bridge created by the scenario has been removed.
func (m *Manager) VerifyScenarioBridgeBaseline(ctx context.Context, id, user, first, second string, ports []Step, mayHaveMutated bool) error {
	if _, err := uuid.Parse(id); err != nil {
		return errors.New("invalid scenario id")
	}
	if user == "" || first == "" || second == "" || first == second || len(ports) != 2 {
		return errors.New("invalid bridge baseline")
	}
	for i, step := range ports {
		var meta struct {
			Target string `json:"target"`
		}
		expected := first
		if i == 1 {
			expected = second
		}
		if step.Kind != "attach_owned_bridge_port" || json.Unmarshal(step.Data, &meta) != nil || meta.Target != expected {
			return errors.New("bridge baseline target mismatch")
		}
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
	verifier, ok := m.stepBackend.(ScenarioBridgeBaselineVerifier)
	if !ok {
		return errors.New("bridge baseline verifier unavailable")
	}
	if err := m.verifyLegacyOwnedLocked(ctx); err != nil {
		return err
	}
	proof, err := m.stepOwnershipContext(ctx)
	if err != nil {
		return err
	}
	for _, port := range ports {
		if err = verifier.VerifyBridgePortBaseline(proof, port); err != nil {
			return err
		}
	}
	prefix := "scenario:" + id + ":"
	for _, op := range m.state.StepOperations {
		if op.User != user || op.Target != first || op.SecondaryTarget != second || op.Kind != "bridge" || !strings.HasPrefix(op.IdempotencyKey, prefix) || op.UpdateOf != "" {
			continue
		}
		if op.Status != "rolled_back" || len(op.Steps) == 0 || op.Steps[0].Kind != "create_owned_link" {
			return ErrConflict
		}
		var link struct {
			Kind string `json:"kind"`
		}
		if err = json.Unmarshal(op.Steps[0].Data, &link); err != nil || link.Kind != "bridge" {
			return errors.New("invalid scenario bridge record")
		}
		state, err := m.stepBackend.InspectStep(proof, op.Steps[0])
		if err != nil {
			return err
		}
		if state != StepBefore {
			return ErrConflict
		}
	}
	return nil
}
