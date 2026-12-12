package transaction

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sort"
	"time"

	"github.com/google/uuid"
)

func validateOwnedSteps(tx *StepTransaction) error {
	if err := validateStepRecord(tx); err != nil {
		return fmt.Errorf("invalid owned steps: %w", err)
	}
	if tx.Status != "confirmed" || tx.User == "" || tx.PlanID == "" || tx.IdempotencyKey == "" || tx.Target == "" || tx.Deadline.IsZero() {
		return errors.New("invalid owned step operation")
	}
	return nil
}

func (m *Manager) failOwnedStepsLocked(ctx context.Context, reason string, cause error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	m.state.Degraded = true
	m.state.DegradedReason = reason
	if m.timer != nil {
		m.timer.Stop()
	}
	if m.state.Active != nil {
		m.state.Active.Status = "degraded"
		m.state.Active.Error = reason
		m.state.Operations[m.state.Active.ID] = cloneOperation(*m.state.Active)
	}
	if m.state.StepRecovery != nil {
		m.state.StepRecovery.Status = "degraded"
		m.state.StepRecovery.Error = reason
		if m.state.StepRecovery.PlanID != "" {
			m.state.StepOperations[m.state.StepRecovery.ID] = cloneSteps(*m.state.StepRecovery)
		}
	}
	if saveErr := m.journal.Save(m.state); saveErr != nil {
		return fmt.Errorf("persist degraded state: %w", saveErr)
	}
	return fmt.Errorf("%w: %v", ErrDegraded, cause)
}

func (m *Manager) verifyOwnedStepsLocked(ctx context.Context) error {
	return m.verifyOwnedStepsExceptLocked(ctx, "")
}

func (m *Manager) verifyOwnedStepsExceptLocked(ctx context.Context, exceptID string) error {
	if len(m.state.StepOwners) == 0 {
		return nil
	}
	proofCtx, proofErr := m.withLegacyStepProof(ctx)
	if proofErr != nil {
		return m.failOwnedStepsLocked(ctx, "legacy egress reference verifier unavailable", proofErr)
	}
	ctx = proofCtx
	verifier, ok := m.stepBackend.(StepFinalVerifier)
	if !ok {
		return errors.New("owned step verifier unavailable")
	}
	for id, owner := range m.state.StepOwners {
		if id == exceptID {
			continue
		}
		if err := validateDisabledOwner(m.stepBackend, owner); err != nil {
			return m.failOwnedStepsLocked(ctx, "invalid disabled owner", err)
		}
		if owner.SharedLegacy {
			verifier, ok := m.stepBackend.(StepSharedLegacyBackend)
			if !ok {
				return m.failOwnedStepsLocked(ctx, "shared legacy verifier unavailable", ErrConflict)
			}
			if err := verifier.ValidateSharedLegacy(owner); err != nil {
				return m.failOwnedStepsLocked(ctx, "invalid shared legacy owner", err)
			}
		}
		if err := verifier.VerifyFinalSteps(ctx, cloneSteps(owner).Steps); err != nil {
			return m.failOwnedStepsLocked(ctx, "confirmed step state changed", err)
		}
	}
	return nil
}

// ApplySteps applies a previously constructed internal plan. Only one
// mutation is allowed until it is confirmed or rolled back.
func (m *Manager) ApplySteps(ctx context.Context, user, planID, key string) (StepTransaction, error) {
	return m.applySteps(ctx, user, planID, key, nil)
}

func (m *Manager) ApplyStepsKind(ctx context.Context, user, planID, key, kind string) (StepTransaction, error) {
	return m.applySteps(ctx, user, planID, key, &kind)
}

func (m *Manager) applySteps(ctx context.Context, user, planID, key string, kind *string) (StepTransaction, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return StepTransaction{}, ErrClosed
	}
	if key == "" || len(key) > 128 {
		return StepTransaction{}, errors.New("idempotency key is required")
	}
	for _, op := range m.state.StepOperations {
		if op.User == user && op.IdempotencyKey == key {
			if op.PlanID != planID || !stepKindMatches(kind, op.Kind) {
				return StepTransaction{}, ErrConflict
			}
			return cloneSteps(op), nil
		}
	}
	if m.state.Degraded {
		return StepTransaction{}, ErrDegraded
	}
	if m.state.Active != nil || m.state.StepRecovery != nil {
		return StepTransaction{}, ErrConflict
	}
	p, ok := m.stepPlans[planID]
	if !ok || p.User != user || !stepKindMatches(kind, p.Kind) {
		return StepTransaction{}, ErrConflict
	}
	if !m.clock().Before(p.ExpiresAt) {
		delete(m.stepPlans, planID)
		return StepTransaction{}, ErrExpired
	}
	if p.Revision != m.state.Revision {
		return StepTransaction{}, ErrConflict
	}
	if !stepTargetWithShared(m.state.Owned, p.Target, p.Kind, p.SharedLegacy) {
		return StepTransaction{}, ErrConflict
	}
	if p.SharedLegacy && p.UpdateOf == "" {
		verifier, ok := m.stepBackend.(StepSharedLegacyBackend)
		if !ok {
			return StepTransaction{}, errors.New("shared legacy verifier unavailable")
		}
		if err := verifier.ValidateSharedLegacy(StepTransaction{Target: p.Target, Kind: p.Kind, Steps: p.Steps, SharedLegacy: true}); err != nil {
			return StepTransaction{}, err
		}
	}
	if err := m.verifyLegacyOwnedLocked(ctx); err != nil {
		return StepTransaction{}, err
	}
	check := StepTransaction{User: user, PlanID: p.ID, Target: p.Target, SecondaryTarget: p.SecondaryTarget, Kind: p.Kind, Desired: p.Desired, UpdateOf: p.UpdateOf, SharedLegacy: p.SharedLegacy}
	if !compatibleStepRecovery(m.state.StepOwners, &check) {
		return StepTransaction{}, ErrConflict
	}
	if err := m.verifyOwnedStepsLocked(ctx); err != nil {
		return StepTransaction{}, err
	}
	proofCtx, err := m.stepOwnershipContextExcept(ctx, p.UpdateOf)
	if err != nil {
		return StepTransaction{}, m.failOwnedStepsLocked(ctx, "confirmed step references changed", err)
	}
	ctx = proofCtx
	if len(m.state.StepOperations) >= 1024 {
		return StepTransaction{}, errors.New("step operation capacity reached")
	}
	var trial []Step
	if p.UpdateOf != "" {
		if _, ok := m.stepBackend.(StepUpdateBackend); !ok {
			return StepTransaction{}, errors.New("owned direction update unavailable")
		}
	} else if p.Kind == "" && p.Desired != nil {
		preflighter, ok := m.stepBackend.(PhysicalIngressPreflighter)
		if !ok {
			return StepTransaction{}, errors.New("ingress preflight verifier unavailable")
		}
		var err error
		trial, err = preflighter.PhysicalIngressPreflight(ctx, p.Target, cloneStepPlan(p).Steps)
		if err != nil {
			return StepTransaction{}, err
		}
	} else if p.Kind == "duplex" {
		preflighter, ok := m.stepBackend.(PhysicalDuplexPreflighter)
		if !ok {
			return StepTransaction{}, errors.New("duplex preflight verifier unavailable")
		}
		var err error
		trial, err = preflighter.PhysicalDuplexPreflight(ctx, p.Target, cloneStepPlan(p).Steps)
		if err != nil {
			return StepTransaction{}, err
		}
	} else if p.Kind == "bridge" {
		preflighter, ok := m.stepBackend.(PhysicalBridgePreflighter)
		if !ok {
			return StepTransaction{}, errors.New("bridge preflight verifier unavailable")
		}
		var err error
		trial, err = preflighter.PhysicalBridgePreflight(ctx, p.Target, p.SecondaryTarget, cloneStepPlan(p).Steps)
		if err != nil {
			return StepTransaction{}, err
		}
	}
	if len(trial) != 0 {
		trialTx := StepTransaction{ID: uuid.NewString(), Status: "prepared", Steps: trial, Target: p.Target, Kind: p.Kind, SecondaryTarget: p.SecondaryTarget, Desired: p.Desired, SecondaryDesired: p.SecondaryDesired, SharedLegacy: p.SharedLegacy}
		if err := m.runStepPreflightLocked(ctx, trialTx, true); err != nil {
			return StepTransaction{}, err
		}
		if !m.clock().Before(p.ExpiresAt) {
			delete(m.stepPlans, planID)
			return StepTransaction{}, ErrExpired
		}
	}
	planCopy := cloneStepPlan(p)
	tx := StepTransaction{ID: uuid.NewString(), PlanID: p.ID, User: user, IdempotencyKey: key, Target: p.Target, Status: "prepared", Steps: planCopy.Steps, Desired: planCopy.Desired, Kind: planCopy.Kind, SecondaryTarget: planCopy.SecondaryTarget, SecondaryDesired: planCopy.SecondaryDesired, UpdateOf: p.UpdateOf, DisabledDirection: p.DisabledDirection, EnableDirection: p.EnableDirection, PromotionDesired: planCopy.PromotionDesired, SharedLegacy: p.SharedLegacy, Deadline: m.clock().Add(m.confirmTTL)}
	if err = m.validateStepUpdate(tx); err != nil {
		return StepTransaction{}, err
	}
	delete(m.stepPlans, planID)
	applyCtx, cancel := context.WithDeadline(ctx, tx.Deadline)
	defer cancel()
	err = RunSteps(applyCtx, m.stepBackend, managerStepJournal{m}, &tx)
	if err != nil {
		if m.state.StepRecovery == nil {
			return StepTransaction{}, err
		}
		if m.state.StepRecovery.Status == "rolled_back" {
			op := cloneSteps(*m.state.StepRecovery)
			m.state.StepRecovery = nil
			m.state.Revision++
			if saveErr := m.journal.Save(m.state); saveErr != nil {
				m.state.Revision--
				m.state.StepRecovery = &op
				m.state.Degraded = true
				m.state.DegradedReason = "could not persist step rollback"
				return op, fmt.Errorf("%v; persist rollback: %w", err, saveErr)
			}
			return op, err
		}
		m.state.Degraded = true
		m.state.DegradedReason = "step application recovery failed"
		saved := cloneSteps(*m.state.StepRecovery)
		saved.Status = "degraded"
		saved.Error = "step application recovery failed"
		m.state.StepRecovery = &saved
		m.state.StepOperations[saved.ID] = saved
		if saveErr := m.journal.Save(m.state); saveErr != nil {
			return saved, fmt.Errorf("%v; persist degraded: %w", err, saveErr)
		}
		return cloneSteps(saved), err
	}
	if !m.clock().Before(tx.Deadline) {
		err = m.rollbackStepLocked(context.Background())
		if err != nil {
			return cloneSteps(m.state.StepOperations[tx.ID]), err
		}
		return cloneSteps(m.state.StepOperations[tx.ID]), ErrExpired
	}
	delay := time.Until(tx.Deadline)
	if delay < 0 {
		delay = 0
	}
	m.timer = time.AfterFunc(delay, func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.state.StepRecovery != nil && m.state.StepRecovery.ID == tx.ID {
			if err := m.rollbackStepLocked(context.Background()); err != nil {
				log.Printf("automatic step rollback failed: %v", err)
			}
		}
	})
	return cloneSteps(*m.state.StepRecovery), nil
}

func (m *Manager) ConfirmSteps(ctx context.Context, user, id string) (StepTransaction, error) {
	return m.confirmSteps(ctx, user, id, nil)
}

func (m *Manager) ConfirmStepsKind(ctx context.Context, user, id, kind string) (StepTransaction, error) {
	return m.confirmSteps(ctx, user, id, &kind)
}

func (m *Manager) confirmSteps(ctx context.Context, user, id string, kind *string) (StepTransaction, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return StepTransaction{}, ErrClosed
	}
	tx := m.state.StepRecovery
	if tx == nil || tx.ID != id || tx.User != user || tx.Status != "pending" || !stepKindMatches(kind, tx.Kind) {
		return StepTransaction{}, ErrConflict
	}
	if !m.clock().Before(tx.Deadline) {
		if err := m.rollbackStepLocked(context.Background()); err != nil {
			return cloneSteps(m.state.StepOperations[id]), err
		}
		return cloneSteps(m.state.StepOperations[id]), ErrExpired
	}
	if err := m.verifyLegacyOwnedLocked(ctx); err != nil {
		return StepTransaction{}, err
	}
	proofCtx, proofErr := m.withLegacyStepProof(ctx)
	if proofErr != nil {
		return StepTransaction{}, m.failOwnedStepsLocked(ctx, "legacy egress reference verifier unavailable", proofErr)
	}
	ctx = proofCtx
	if err := m.verifyOwnedStepsExceptLocked(ctx, tx.UpdateOf); err != nil {
		return StepTransaction{}, err
	}
	verifier, ok := m.stepBackend.(StepFinalVerifier)
	if !ok {
		return StepTransaction{}, errors.New("final step verification unavailable")
	}
	if err := verifier.VerifyFinalSteps(ctx, cloneSteps(*tx).Steps); err != nil {
		if m.timer != nil {
			m.timer.Stop()
		}
		m.state.Degraded = true
		m.state.DegradedReason = "pending step state changed"
		tx.Status = "degraded"
		tx.Error = "pending step state changed"
		m.state.StepOperations[id] = cloneSteps(*tx)
		if saveErr := m.journal.Save(m.state); saveErr != nil {
			return cloneSteps(*tx), fmt.Errorf("persist degraded steps: %w", saveErr)
		}
		return cloneSteps(*tx), ErrDegraded
	}
	old := cloneSteps(*tx)
	confirmed := cloneSteps(*tx)
	confirmed.Status = "confirmed"
	var oldOwner StepTransaction
	if tx.UpdateOf != "" {
		owner, found := m.state.StepOwners[tx.UpdateOf]
		updater, ok := m.stepBackend.(StepUpdateBackend)
		if !found || !ok {
			return StepTransaction{}, ErrConflict
		}
		updated, err := updater.FinalizeOwnedStepUpdate(ctx, cloneSteps(owner), cloneSteps(*tx))
		if err != nil {
			return StepTransaction{}, err
		}
		if err = validateDisabledOwner(m.stepBackend, updated); err != nil {
			return StepTransaction{}, err
		}
		expectedKind := owner.Kind
		if tx.PromotionDesired != nil {
			expectedKind = "duplex"
		}
		if err = validateOwnedSteps(&updated); err != nil || updated.ID != owner.ID || updated.User != owner.User || updated.PlanID != owner.PlanID || updated.IdempotencyKey != owner.IdempotencyKey || updated.Target != owner.Target || updated.Kind != expectedKind || updated.SecondaryTarget != owner.SecondaryTarget || updated.DisabledDirection != tx.DisabledDirection || updated.SharedLegacy != owner.SharedLegacy || !updated.Deadline.Equal(owner.Deadline) || !matchesDesired(updated.Desired, *tx.Desired) || (tx.SecondaryDesired != nil && !matchesDesired(updated.SecondaryDesired, *tx.SecondaryDesired)) || (tx.PromotionDesired != nil && !matchesDesired(updated.SecondaryDesired, *tx.PromotionDesired)) {
			return StepTransaction{}, ErrConflict
		}
		oldOwner = cloneSteps(owner)
		updated.LastUpdateID = tx.ID
		m.state.StepOwners[owner.ID] = cloneSteps(updated)
		m.state.StepOperations[owner.ID] = cloneSteps(updated)
	} else {
		m.state.StepOwners[id] = confirmed
	}
	m.state.StepRecovery = nil
	m.state.StepOperations[id] = cloneSteps(confirmed)
	m.state.Revision++
	if err := m.journal.Save(m.state); err != nil {
		m.state.Revision--
		if tx.UpdateOf != "" {
			m.state.StepOwners[oldOwner.ID] = oldOwner
			m.state.StepOperations[oldOwner.ID] = cloneSteps(oldOwner)
		} else {
			delete(m.state.StepOwners, id)
		}
		m.state.StepRecovery = &old
		m.state.StepOperations[id] = old
		return StepTransaction{}, err
	}
	if m.timer != nil {
		m.timer.Stop()
	}
	return cloneSteps(confirmed), nil
}

func (m *Manager) RollbackStepOperation(ctx context.Context, user, id string) (StepTransaction, error) {
	return m.rollbackStepOperation(ctx, user, id, nil)
}

func (m *Manager) RollbackStepOperationKind(ctx context.Context, user, id, kind string) (StepTransaction, error) {
	return m.rollbackStepOperation(ctx, user, id, &kind)
}

func (m *Manager) rollbackStepOperation(ctx context.Context, user, id string, kind *string) (StepTransaction, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return StepTransaction{}, ErrClosed
	}
	if m.state.StepRecovery == nil || m.state.StepRecovery.ID != id || m.state.StepRecovery.User != user || !stepKindMatches(kind, m.state.StepRecovery.Kind) {
		return StepTransaction{}, ErrConflict
	}
	err := m.rollbackStepLocked(ctx)
	return cloneSteps(m.state.StepOperations[id]), err
}

func (m *Manager) rollbackStepLocked(ctx context.Context) error {
	if m.state.StepRecovery == nil {
		return nil
	}
	if m.timer != nil {
		m.timer.Stop()
	}
	tx := cloneSteps(*m.state.StepRecovery)
	if err := m.verifyLegacyOwnedLocked(ctx); err != nil {
		return err
	}
	if err := m.validateStepUpdate(tx); err != nil {
		return m.failOwnedStepsLocked(ctx, "owned update recovery is invalid", err)
	}
	recoveryCtx, contextErr := m.stepOwnershipContextExcept(ctx, tx.UpdateOf)
	if contextErr != nil {
		m.state.Degraded = true
		m.state.DegradedReason = "owned step reference verifier unavailable"
		if saveErr := m.journal.Save(m.state); saveErr != nil {
			return fmt.Errorf("recovery: %v; persist degraded: %w", contextErr, saveErr)
		}
		return contextErr
	}
	if err := RollbackSteps(recoveryCtx, m.stepBackend, managerStepJournal{m}, &tx); err != nil {
		m.state.Degraded = true
		m.state.DegradedReason = "step rollback failed"
		if saveErr := m.journal.Save(m.state); saveErr != nil {
			return fmt.Errorf("rollback: %v; persist degraded: %w", err, saveErr)
		}
		return err
	}
	old := cloneSteps(*m.state.StepRecovery)
	m.state.StepRecovery = nil
	m.state.Revision++
	if err := m.journal.Save(m.state); err != nil {
		m.state.Revision--
		m.state.StepRecovery = &old
		m.state.Degraded = true
		m.state.DegradedReason = "could not persist step rollback"
		return err
	}
	return nil
}

func (m *Manager) StepOperation(user, id string) (StepTransaction, error) {
	return m.stepOperation(user, id, nil)
}

func (m *Manager) StepOperationKind(user, id, kind string) (StepTransaction, error) {
	return m.stepOperation(user, id, &kind)
}

func (m *Manager) stepOperation(user, id string, kind *string) (StepTransaction, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	tx, ok := m.state.StepOperations[id]
	if !ok || tx.User != user || !stepKindMatches(kind, tx.Kind) {
		return StepTransaction{}, ErrConflict
	}
	return cloneSteps(tx), nil
}

func (m *Manager) ActiveStep(user string) *StepTransaction {
	return m.activeStep(user, nil)
}

func (m *Manager) ActiveStepKind(user, kind string) *StepTransaction {
	return m.activeStep(user, &kind)
}

func (m *Manager) activeStep(user string, kind *string) *StepTransaction {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.state.StepRecovery == nil || m.state.StepRecovery.User != user || m.state.StepRecovery.PlanID == "" || !stepKindMatches(kind, m.state.StepRecovery.Kind) {
		return nil
	}
	v := cloneSteps(*m.state.StepRecovery)
	return &v
}

func (m *Manager) OwnedStep(user, target string) *StepTransaction {
	return m.ownedStep(user, target, nil)
}

func (m *Manager) OwnedStepKind(user, target, kind string) *StepTransaction {
	return m.ownedStep(user, target, &kind)
}

func (m *Manager) ownedStep(user, target string, kind *string) *StepTransaction {
	m.mu.Lock()
	defer m.mu.Unlock()
	if target == "" {
		return nil
	}
	for _, owned := range m.state.StepOwners {
		if owned.User == user && (owned.Target == target || owned.SecondaryTarget == target) && stepKindMatches(kind, owned.Kind) {
			v := cloneSteps(owned)
			return &v
		}
	}
	return nil
}

func (m *Manager) LocalStepStatus() *StepTransaction {
	return m.localStepStatus(nil)
}

func (m *Manager) LocalStepStatusKind(kind string) *StepTransaction {
	return m.localStepStatus(&kind)
}

// LocalStepStatuses lists all recoverable operations without exposing kernel
// details beyond the local Agent boundary.
func (m *Manager) LocalStepStatuses() []StepTransaction {
	m.mu.Lock()
	defer m.mu.Unlock()
	items := make([]StepTransaction, 0, len(m.state.StepOwners)+1)
	if m.state.StepRecovery != nil && m.state.StepRecovery.PlanID != "" {
		items = append(items, cloneSteps(*m.state.StepRecovery))
	}
	ids := make([]string, 0, len(m.state.StepOwners))
	for id := range m.state.StepOwners {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		items = append(items, cloneSteps(m.state.StepOwners[id]))
	}
	return items
}

func (m *Manager) localStepStatus(kind *string) *StepTransaction {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.state.StepRecovery != nil && m.state.StepRecovery.PlanID != "" && stepKindMatches(kind, m.state.StepRecovery.Kind) {
		v := cloneSteps(*m.state.StepRecovery)
		return &v
	}
	ids := make([]string, 0, len(m.state.StepOwners))
	for id := range m.state.StepOwners {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		owned := m.state.StepOwners[id]
		if stepKindMatches(kind, owned.Kind) {
			v := cloneSteps(owned)
			return &v
		}
	}
	return nil
}

func (m *Manager) RestoreOwnedStepsLocal(ctx context.Context, id string) (StepTransaction, error) {
	return m.restoreOwnedStepsLocal(ctx, id, nil)
}

func (m *Manager) RestoreOwnedStepsLocalKind(ctx context.Context, id, kind string) (StepTransaction, error) {
	return m.restoreOwnedStepsLocal(ctx, id, &kind)
}

func (m *Manager) restoreOwnedStepsLocal(ctx context.Context, id string, kind *string) (StepTransaction, error) {
	m.mu.Lock()
	user := ""
	if owned, ok := m.state.StepOwners[id]; ok && stepKindMatches(kind, owned.Kind) {
		user = owned.User
	}
	m.mu.Unlock()
	if user == "" {
		return StepTransaction{}, ErrConflict
	}
	return m.restoreOwnedSteps(ctx, user, id, kind)
}

// RestoreOwnedSteps restores a previously confirmed operation after an
// explicit internal request. Callers must perform authorization and any
// confirmation UI before invoking it.
func (m *Manager) RestoreOwnedSteps(ctx context.Context, user, id string) (StepTransaction, error) {
	return m.restoreOwnedSteps(ctx, user, id, nil)
}

func (m *Manager) RestoreOwnedStepsKind(ctx context.Context, user, id, kind string) (StepTransaction, error) {
	return m.restoreOwnedSteps(ctx, user, id, &kind)
}

func (m *Manager) restoreOwnedSteps(ctx context.Context, user, id string, kind *string) (StepTransaction, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return StepTransaction{}, ErrClosed
	}
	if m.state.Degraded {
		return StepTransaction{}, ErrDegraded
	}
	if m.state.StepRecovery != nil || m.state.Active != nil {
		return StepTransaction{}, ErrConflict
	}
	owned, found := m.state.StepOwners[id]
	if !found {
		if op, ok := m.state.StepOperations[id]; ok && op.User == user && op.Status == "rolled_back" && stepKindMatches(kind, op.Kind) {
			return cloneSteps(op), nil
		}
		return StepTransaction{}, ErrConflict
	}
	if owned.ID != id || owned.User != user || !stepKindMatches(kind, owned.Kind) {
		return StepTransaction{}, ErrConflict
	}
	if err := validateDisabledOwner(m.stepBackend, owned); err != nil {
		return StepTransaction{}, err
	}
	if err := m.verifyLegacyOwnedLocked(ctx); err != nil {
		return StepTransaction{}, err
	}
	proofCtx, proofErr := m.withLegacyStepProof(ctx)
	if proofErr != nil {
		return StepTransaction{}, m.failOwnedStepsLocked(ctx, "legacy egress reference verifier unavailable", proofErr)
	}
	ctx = proofCtx
	if len(m.state.StepOwners) > 1 {
		if _, err := m.stepOwnershipContext(ctx); err != nil {
			return StepTransaction{}, m.failOwnedStepsLocked(ctx, "confirmed step references changed", err)
		}
	}
	verifier, ok := m.stepBackend.(StepFinalVerifier)
	if !ok {
		return StepTransaction{}, errors.New("final step verification unavailable")
	}
	if err := verifier.VerifyFinalSteps(ctx, cloneSteps(owned).Steps); err != nil {
		m.state.Degraded = true
		m.state.DegradedReason = "confirmed step state changed"
		if saveErr := m.journal.Save(m.state); saveErr != nil {
			return StepTransaction{}, fmt.Errorf("persist degraded state: %w", saveErr)
		}
		return cloneSteps(owned), ErrDegraded
	}
	tx := cloneSteps(owned)
	tx.Status = "rolling_back"
	delete(m.state.StepOwners, id)
	m.state.StepRecovery = &tx
	m.state.StepOperations[id] = cloneSteps(tx)
	if err := m.journal.Save(m.state); err != nil {
		m.state.Degraded = true
		m.state.DegradedReason = "could not persist step restore intent"
		return cloneSteps(tx), fmt.Errorf("persist step restore intent: %w", err)
	}
	err := m.rollbackStepLocked(ctx)
	return cloneSteps(m.state.StepOperations[id]), err
}

func stepKindMatches(expected *string, actual string) bool {
	return expected == nil || *expected == actual
}
