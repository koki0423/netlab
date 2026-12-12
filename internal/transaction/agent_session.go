package transaction

import (
	"context"
	"errors"
	"fmt"
	"sort"
)

// BeginAgentSession records that a controlling Agent is running before it can
// accept mutations. A retained marker means its previous session did not
// complete a clean shutdown. The file journal serializes Agent instances.
func (m *Manager) BeginAgentSession() (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return false, ErrClosed
	}
	previous := m.state.AgentSessionActive
	m.state.AgentSessionActive = true
	if err := m.journal.Save(m.state); err != nil {
		m.state.AgentSessionActive = previous
		return false, fmt.Errorf("persist agent session start: %w", err)
	}
	return previous, nil
}

// RecoverCrashedBridges runs only after interrupted transactions and scenario
// recovery have completed. Each restore persists its intent before mutation.
func (m *Manager) RecoverCrashedBridges(ctx context.Context) error {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return ErrClosed
	}
	// Confirmed standalone egress drift needs the operator socket. There
	// is no bridge, pending operation or scenario fence to restore here.
	if m.state.AgentSessionActive && m.state.standaloneEgressDrift() {
		m.mu.Unlock()
		return nil
	}
	if !m.state.AgentSessionActive || m.state.ScenarioFence != "" || m.state.StepRecovery != nil || m.state.Active != nil || m.state.Degraded {
		m.mu.Unlock()
		return errors.New("agent crash recovery prerequisites not satisfied")
	}
	ids := make([]string, 0)
	for id, owner := range m.state.StepOwners {
		if owner.Kind == "bridge" {
			ids = append(ids, id)
		}
	}
	m.mu.Unlock()
	sort.Strings(ids)
	for _, id := range ids {
		if _, err := m.RestoreOwnedStepsLocalKind(ctx, id, "bridge"); err != nil {
			return fmt.Errorf("restore bridge after agent crash: %w", err)
		}
	}
	return nil
}

// FinishAgentSession marks a session clean only after all pending and scenario
// recovery is complete and the manager has been shut down successfully.
func (m *Manager) FinishAgentSession() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.closed || !m.state.AgentSessionActive || m.state.Degraded || m.state.ScenarioFence != "" || m.state.StepRecovery != nil || m.state.Active != nil {
		return errors.New("agent session cannot be marked clean")
	}
	m.state.AgentSessionActive = false
	if err := m.journal.Save(m.state); err != nil {
		m.state.AgentSessionActive = true
		return fmt.Errorf("persist clean agent shutdown: %w", err)
	}
	return nil
}
