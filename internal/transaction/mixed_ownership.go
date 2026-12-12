package transaction

import "context"

func (m *Manager) verifyLegacyOwnedLocked(ctx context.Context) error {
	for target, owner := range m.state.Owned {
		if m.sharedLegacyOwner(target) != nil {
			verifier, ok := m.stepBackend.(StepSharedLegacyBackend)
			if !ok {
				return m.failOwnedStepsLocked(ctx, "shared legacy verifier unavailable", ErrConflict)
			}
			if err := verifier.VerifySharedLegacyRoot(ctx, target, owner); err != nil {
				return m.failOwnedStepsLocked(ctx, "confirmed egress state changed", err)
			}
			continue
		}
		observed, err := m.backend.Inspect(ctx, target)
		if err != nil || observed.Target != target || observed.Protected || observed.Fingerprint != owner.Fingerprint {
			if err == nil {
				err = ErrConflict
			}
			return m.failOwnedStepsLocked(ctx, "confirmed egress state changed", err)
		}
	}
	return nil
}

// compatibleMixedOwnership permits legacy egress and IFB ownership only on
// different targets. A bridge remains exclusive because it spans two ports.
func compatibleMixedOwnership(legacy map[string]Owned, active *Operation, owners map[string]StepTransaction, recovery *StepTransaction) bool {
	if active != nil && recovery != nil {
		return false
	}
	sharedValid := func(tx StepTransaction) bool {
		if !tx.SharedLegacy {
			return true
		}
		_, ok := legacy[tx.Target]
		return ok && tx.Kind == "" && tx.SecondaryTarget == ""
	}
	for _, owner := range owners {
		if !sharedValid(owner) {
			return false
		}
	}
	if recovery != nil && !sharedValid(*recovery) {
		return false
	}
	if (len(legacy) == 0 && active == nil) || (len(owners) == 0 && recovery == nil) {
		return true
	}
	conflicts := func(tx StepTransaction) bool {
		target, kind := tx.Target, tx.Kind
		if len(legacy) == 0 && active == nil {
			return false
		}
		if target == "" || (kind != "" && kind != "duplex") {
			return true
		}
		if _, ok := legacy[target]; ok {
			if !tx.SharedLegacy {
				return true
			}
		}
		return active != nil && active.Before.Target == target && !tx.SharedLegacy
	}
	for _, owner := range owners {
		if conflicts(owner) || owner.SecondaryTarget != "" {
			return false
		}
	}
	if recovery != nil && (conflicts(*recovery) || recovery.SecondaryTarget != "") {
		return false
	}
	return true
}

func hasMixedOwnership(s State) bool {
	return (len(s.Owned) > 0 || s.Active != nil) && (len(s.StepOwners) > 0 || s.StepRecovery != nil)
}

func requiresMixedJournal(s State) bool {
	if hasMixedOwnership(s) || (s.StepRecovery != nil && s.StepRecovery.SharedLegacy) {
		return true
	}
	for _, owner := range s.StepOwners {
		if owner.SharedLegacy {
			return true
		}
	}
	for _, op := range s.StepOperations {
		if op.SharedLegacy {
			return true
		}
	}
	return false
}

func legacyTargetCompatible(owners map[string]StepTransaction, target string) bool {
	for _, owner := range owners {
		if owner.Kind == "bridge" || (owner.Target == target && !owner.SharedLegacy) || owner.SecondaryTarget != "" {
			return false
		}
	}
	return true
}

func stepTargetCompatible(legacy map[string]Owned, target, kind string) bool {
	if len(legacy) == 0 {
		return true
	}
	if kind != "" && kind != "duplex" {
		return false
	}
	_, exists := legacy[target]
	return target != "" && !exists
}

func stepTargetWithShared(legacy map[string]Owned, target, kind string, shared bool) bool {
	if shared {
		_, ok := legacy[target]
		return ok && kind == ""
	}
	return stepTargetCompatible(legacy, target, kind)
}
