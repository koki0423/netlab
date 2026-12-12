package transaction

import (
	"context"
	"fmt"
	"maps"
	"time"

	"github.com/google/uuid"
)

type rebootVerifier interface {
	CurrentBootID() string
	VerifyRebootBaseline(context.Context, string, Owned, string) error
}

func (s State) standaloneEgressDrift() bool {
	if !s.Degraded || len(s.Owned) == 0 || s.Active != nil || s.StepRecovery != nil || len(s.StepOwners) != 0 || s.ScenarioFence != "" {
		return false
	}
	switch s.DegradedReason {
	case "confirmed target changed externally", "confirmed target changed or is unavailable", "confirmed target could not be verified", "confirmed egress state changed":
		return true
	}
	return false
}

// ForgetAfterReboot only reconciles confirmed standalone physical egress.
// The audit, release and remaining drift status are a single journal commit.
func (m *Manager) ForgetAfterReboot(ctx context.Context, target, previousBoot string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return false, ErrClosed
	}
	s := m.state
	if !s.standaloneEgressDrift() {
		return false, ErrConflict
	}
	owner, ok := s.Owned[target]
	if !ok {
		return false, ErrConflict
	}
	if owner.BaselineBootID != "" {
		if previousBoot != "" && previousBoot != owner.BaselineBootID {
			return false, ErrConflict
		}
		previousBoot = owner.BaselineBootID
	}
	id, err := uuid.Parse(previousBoot)
	v, ok := m.backend.(rebootVerifier)
	if !ok || err != nil || id == uuid.Nil || id.String() != previousBoot || previousBoot == v.CurrentBootID() {
		return false, ErrProtected
	}
	var confirmed Operation
	for _, op := range s.Operations {
		if op.Status == "confirmed" && !op.Disable && op.Before.Target == target && op.OwnershipSeed == owner.OwnershipSeed && op.AppliedFingerprint == owner.Fingerprint {
			if confirmed.ID != "" {
				return false, ErrConflict
			}
			confirmed = cloneOperation(op)
		}
	}
	if confirmed.ID == "" {
		return false, ErrConflict
	}
	remainingDrift := false
	for other, o := range s.Owned {
		if other == target {
			continue
		}
		obs, e := m.backend.Inspect(ctx, other)
		if e != nil || obs.Target != other || obs.Protected || obs.Fingerprint != o.Fingerprint {
			remainingDrift = true
			break
		}
		if fp, e := m.backend.Verify(ctx, obs, o.Profile, o.OwnershipSeed, false); e != nil || fp != o.Fingerprint {
			remainingDrift = true
			break
		}
	}
	if err := v.VerifyRebootBaseline(ctx, target, owner, previousBoot); err != nil {
		return false, err
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	s.Owned = maps.Clone(s.Owned)
	s.Verified = maps.Clone(s.Verified)
	s.Operations = maps.Clone(s.Operations)
	delete(s.Owned, target)
	delete(s.Verified, target)
	confirmed.Effects = append(confirmed.Effects, fmt.Sprintf("local-operator reconciled confirmed egress after OS reboot at %s", m.clock().UTC().Format(time.RFC3339Nano)))
	s.Operations[confirmed.ID] = confirmed
	s.Degraded = remainingDrift
	if !remainingDrift {
		s.DegradedReason = ""
	}
	s.Revision++
	if err := m.journal.Save(s); err != nil {
		return false, err
	}
	m.state = s
	return remainingDrift, nil
}
