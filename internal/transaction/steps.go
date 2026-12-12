package transaction

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"netlab/internal/domain"
)

// Step describes one bounded, typed kernel operation. Data must contain the
// identities and original state needed to distinguish its before/after states.
type Step struct {
	Kind string          `json:"kind"`
	Data json.RawMessage `json:"data"`
}

type StepState string

const (
	StepBefore   StepState = "before"
	StepAfter    StepState = "after"
	StepConflict StepState = "conflict"
)

// StepBackend must identify the expected state and ownership afresh for every
// call. Neither Apply nor Undo may overwrite an unrecognized state.
type StepBackend interface {
	InspectStep(context.Context, Step) (StepState, error)
	ApplyStep(context.Context, Step) error
	UndoStep(context.Context, Step) error
}

// StepCaptureBackend records the observed, owned after-state. An interrupted
// operation without this record must be treated as ambiguous by the backend.
type StepCaptureBackend interface {
	CaptureStep(context.Context, Step) (Step, error)
}

// StepBindingBackend passes a verified captured identity to later typed steps.
// It cannot alter already executed steps or change the sequence of kinds.
type StepBindingBackend interface {
	BindCapturedStep(context.Context, int, []Step) ([]Step, error)
}

// StepUndoCaptureBackend may record kernel-created baseline changes caused by
// an undo. Its result is persisted before recovery advances to an earlier step.
type StepUndoCaptureBackend interface {
	CaptureUndoStep(context.Context, int, []Step) ([]Step, error)
}

// StepJournal saves the complete record durably and atomically.
type StepJournal interface {
	SaveSteps(StepTransaction) error
}

type StepTransaction struct {
	ID                string          `json:"id"`
	Status            string          `json:"status"`
	Steps             []Step          `json:"steps"`
	Attempted         int             `json:"attempted"`
	Error             string          `json:"error,omitempty"`
	User              string          `json:"user,omitempty"`
	PlanID            string          `json:"plan_id,omitempty"`
	IdempotencyKey    string          `json:"idempotency_key,omitempty"`
	Target            string          `json:"target,omitempty"`
	Deadline          time.Time       `json:"deadline,omitempty"`
	Desired           *domain.Profile `json:"desired,omitempty"`
	Kind              string          `json:"kind,omitempty"`
	SecondaryTarget   string          `json:"secondary_target,omitempty"`
	SecondaryDesired  *domain.Profile `json:"secondary_desired,omitempty"`
	UpdateOf          string          `json:"update_of,omitempty"`
	LastUpdateID      string          `json:"last_update_id,omitempty"`
	DisabledDirection string          `json:"disabled_direction,omitempty"`
	EnableDirection   string          `json:"enable_direction,omitempty"`
	PromotionDesired  *domain.Profile `json:"promotion_desired,omitempty"`
	SharedLegacy      bool            `json:"shared_legacy,omitempty"`
}

type StepPlan struct {
	ID                string          `json:"id"`
	User              string          `json:"-"`
	Target            string          `json:"target"`
	Revision          uint64          `json:"revision"`
	ExpiresAt         time.Time       `json:"expires_at"`
	Steps             []Step          `json:"-"`
	Desired           *domain.Profile `json:"desired,omitempty"`
	Kind              string          `json:"kind,omitempty"`
	SecondaryTarget   string          `json:"secondary_target,omitempty"`
	SecondaryDesired  *domain.Profile `json:"secondary_desired,omitempty"`
	UpdateOf          string          `json:"update_of,omitempty"`
	DisabledDirection string          `json:"disabled_direction,omitempty"`
	EnableDirection   string          `json:"enable_direction,omitempty"`
	PromotionDesired  *domain.Profile `json:"promotion_desired,omitempty"`
	SharedLegacy      bool            `json:"shared_legacy,omitempty"`
}

// StepFinalVerifier validates the entire dependency graph without changing it.
type StepFinalVerifier interface {
	VerifyFinalSteps(context.Context, []Step) error
}

// StepOwnershipContext supplies confirmed peer records to a backend that can
// prove they do not reference the resource being changed or restored.
type StepOwnershipContext interface {
	WithOwnedSteps(context.Context, []StepTransaction) (context.Context, error)
}

// StepLegacyOwnershipContext supplies the exact journal-backed egress
// candidates that may be present while another NIC's IFB is inspected.
type StepLegacyOwnershipContext interface {
	WithLegacyOwned(context.Context, []LegacyStepProof) (context.Context, error)
}

type StepSharedLegacyBackend interface {
	ValidateSharedLegacy(StepTransaction) error
	VerifySharedLegacyRoot(context.Context, string, Owned) error
	WithSharedEgress(context.Context, StepTransaction) (context.Context, error)
	RebindSharedIngress(context.Context, StepTransaction) (StepTransaction, error)
}

func (m *Manager) sharedLegacyOwner(target string) *StepTransaction {
	for _, owner := range m.state.StepOwners {
		if owner.Target == target && owner.SharedLegacy {
			v := cloneSteps(owner)
			return &v
		}
	}
	if tx := m.state.StepRecovery; tx != nil && tx.Target == target && tx.SharedLegacy {
		v := cloneSteps(*tx)
		return &v
	}
	return nil
}

func (m *Manager) withSharedLegacyEgress(ctx context.Context, target string) (context.Context, error) {
	var owner *StepTransaction
	for _, candidate := range m.state.StepOwners {
		if candidate.Target == target && candidate.SharedLegacy {
			v := cloneSteps(candidate)
			owner = &v
			break
		}
	}
	if owner == nil {
		if tx := m.state.StepRecovery; tx != nil && tx.Target == target && tx.SharedLegacy && tx.Status == "pending" && tx.UpdateOf == "" {
			v := cloneSteps(*tx)
			owner = &v
		}
	}
	if owner == nil {
		return ctx, nil
	}
	backend, ok := m.stepBackend.(StepSharedLegacyBackend)
	if !ok {
		return nil, errors.New("shared legacy verifier unavailable")
	}
	proofCtx, err := m.withLegacyStepProof(ctx)
	if err != nil {
		return nil, err
	}
	return backend.WithSharedEgress(proofCtx, *owner)
}

type LegacyStepProof struct {
	Target              string
	Fingerprint         string
	BaselineFingerprint string
	Profile             domain.Profile
	Seed                uint64
}

func (m *Manager) withLegacyStepProof(ctx context.Context) (context.Context, error) {
	if len(m.state.Owned) == 0 && m.state.Active == nil {
		return ctx, nil
	}
	backend, ok := m.stepBackend.(StepLegacyOwnershipContext)
	if !ok {
		return nil, errors.New("legacy egress reference verifier unavailable")
	}
	proofs := make([]LegacyStepProof, 0, len(m.state.Owned)+1)
	for target, owned := range m.state.Owned {
		proofs = append(proofs, LegacyStepProof{Target: target, Fingerprint: owned.Fingerprint, BaselineFingerprint: owned.BaselineFingerprint, Profile: cloneProfile(owned.Profile), Seed: owned.OwnershipSeed})
	}
	if active := m.state.Active; active != nil && !active.Disable {
		proofs = append(proofs, LegacyStepProof{Target: active.Before.Target, Fingerprint: active.AppliedFingerprint, Profile: cloneProfile(active.Desired), Seed: active.OwnershipSeed})
	}
	return backend.WithLegacyOwned(ctx, proofs)
}

type StepUpdateBackend interface {
	BuildOwnedStepUpdate(context.Context, StepTransaction, string, domain.Profile) ([]Step, error)
	ValidateOwnedStepUpdate(StepTransaction, StepTransaction) error
	FinalizeOwnedStepUpdate(context.Context, StepTransaction, StepTransaction) (StepTransaction, error)
}

type StepDisableBackend interface {
	BuildOwnedStepDisable(context.Context, StepTransaction, string) ([]Step, error)
}

type StepEnableBackend interface {
	BuildOwnedStepEnable(context.Context, StepTransaction, string) ([]Step, error)
}

type StepIngressPromotionBackend interface {
	BuildIngressPromotion(context.Context, StepTransaction, domain.Profile) ([]Step, error)
}

type StepDisabledRestoreContext interface {
	WithDisabledRestore(context.Context, StepTransaction) (context.Context, error)
}

type StepDisabledOwnerValidator interface{ ValidateDisabledOwner(StepTransaction) error }

func validateDisabledOwner(backend StepBackend, owner StepTransaction) error {
	if owner.DisabledDirection == "" {
		return nil
	}
	validator, ok := backend.(StepDisabledOwnerValidator)
	if !ok {
		return errors.New("disabled owner verifier unavailable")
	}
	return validator.ValidateDisabledOwner(cloneSteps(owner))
}

func (m *Manager) validateStepUpdate(tx StepTransaction) error {
	if tx.UpdateOf == "" {
		return nil
	}
	owner, found := m.state.StepOwners[tx.UpdateOf]
	updater, ok := m.stepBackend.(StepUpdateBackend)
	if !found || !ok {
		return errors.New("owned update verifier unavailable")
	}
	return updater.ValidateOwnedStepUpdate(cloneSteps(owner), cloneSteps(tx))
}

func compatibleStepTargets(owners map[string]StepTransaction, target, kind string) bool {
	if len(owners) == 0 {
		return true
	}
	if target == "" || (kind != "" && kind != "duplex") {
		return false
	}
	for _, owner := range owners {
		if owner.Desired == nil || (owner.Kind != "" && owner.Kind != "duplex") || owner.Target == target || owner.SecondaryTarget != "" {
			return false
		}
	}
	return true
}

func compatibleStepRecovery(owners map[string]StepTransaction, tx *StepTransaction) bool {
	if tx == nil {
		return false
	}
	if len(owners) == 0 {
		return tx.UpdateOf == ""
	}
	if tx.Desired == nil {
		return false
	}
	if tx.UpdateOf == "" {
		return compatibleStepTargets(owners, tx.Target, tx.Kind)
	}
	owner, ok := owners[tx.UpdateOf]
	if !ok || owner.Target != tx.Target || owner.SecondaryTarget != tx.SecondaryTarget || owner.User != tx.User || owner.Kind != tx.Kind || owner.SharedLegacy != tx.SharedLegacy || tx.PlanID == "" {
		return false
	}
	others := make(map[string]StepTransaction, len(owners)-1)
	for id, peer := range owners {
		if id != tx.UpdateOf {
			others[id] = peer
		}
	}
	return compatibleStepTargets(others, tx.Target, tx.Kind)
}

func validateStepOwners(owners map[string]StepTransaction) error {
	if len(owners) > 1024 {
		return errors.New("too many owned step transactions")
	}
	occupied := make(map[string]bool, len(owners))
	for id, owner := range owners {
		if id != owner.ID {
			return errors.New("invalid owned step key")
		}
		if owner.UpdateOf != "" {
			return errors.New("owned step cannot be an update record")
		}
		if err := validateOwnedSteps(&owner); err != nil {
			return err
		}
		if len(owners) > 1 && (owner.Desired == nil || (owner.Kind != "" && owner.Kind != "duplex")) {
			return errors.New("unsupported simultaneous owned steps")
		}
		if occupied[owner.Target] || (owner.SecondaryTarget != "" && occupied[owner.SecondaryTarget]) {
			return errors.New("overlapping owned step targets")
		}
		occupied[owner.Target] = true
		if owner.SecondaryTarget != "" {
			occupied[owner.SecondaryTarget] = true
		}
	}
	return nil
}

func (m *Manager) stepOwnershipContext(ctx context.Context) (context.Context, error) {
	return m.stepOwnershipContextExcept(ctx, "")
}

func (m *Manager) stepOwnershipContextExcept(ctx context.Context, exceptID string) (context.Context, error) {
	var err error
	ctx, err = m.withLegacyStepProof(ctx)
	if err != nil {
		return nil, err
	}
	if len(m.state.StepOwners) == 0 || (len(m.state.StepOwners) == 1 && exceptID != "" && m.state.StepOwners[exceptID].ID == exceptID) {
		return ctx, nil
	}
	backend, ok := m.stepBackend.(StepOwnershipContext)
	if !ok {
		return nil, errors.New("owned step reference verifier unavailable")
	}
	owners := make([]StepTransaction, 0, len(m.state.StepOwners))
	for id, owner := range m.state.StepOwners {
		if id == exceptID {
			continue
		}
		owners = append(owners, cloneSteps(owner))
	}
	return backend.WithOwnedSteps(ctx, owners)
}

type IngressStepPlanner interface {
	BuildIngressSteps(context.Context, string, domain.Profile) ([]Step, error)
}

// PhysicalIngressPreflighter prepares an apply-and-restore trial, or nil for
// a non-physical target. The manager runs it under the mutation lock.
type PhysicalIngressPreflighter interface {
	PhysicalIngressPreflight(context.Context, string, []Step) ([]Step, error)
}

type PhysicalDuplexPreflighter interface {
	PhysicalDuplexPreflight(context.Context, string, []Step) ([]Step, error)
}

type PhysicalBridgePreflighter interface {
	PhysicalBridgePreflight(context.Context, string, string, []Step) ([]Step, error)
}

type BridgeStepPlanner interface {
	BuildBridgeSteps(context.Context, string, string, domain.Profile, domain.Profile) ([]Step, error)
}

type DuplexStepPlanner interface {
	BuildDuplexSteps(context.Context, string, domain.Profile, domain.Profile) ([]Step, error)
}

// RunSteps records the initial transaction and each attempt before touching
// the kernel. A caller must serialize it with all other mutations.
func RunSteps(ctx context.Context, backend StepBackend, journal StepJournal, tx *StepTransaction) error {
	if err := validateSteps(backend, journal, tx); err != nil {
		return err
	}
	if tx.Status != "prepared" || tx.Attempted != 0 {
		return errors.New("step transaction is not prepared")
	}
	if err := journal.SaveSteps(*tx); err != nil {
		return fmt.Errorf("persist prepared steps: %w", err)
	}
	for i := range tx.Steps {
		step := tx.Steps[i]
		if err := ctx.Err(); err != nil {
			return failSteps(ctx, backend, journal, tx, err)
		}
		observed, err := backend.InspectStep(ctx, step)
		if err != nil || observed != StepBefore {
			if err == nil {
				err = ErrConflict
			}
			return failSteps(ctx, backend, journal, tx, err)
		}
		tx.Attempted = i + 1
		tx.Status = "applying"
		if err = journal.SaveSteps(*tx); err != nil {
			// This step was not attempted; previously attempted steps still need
			// reconciliation even if the journal is currently unavailable.
			tx.Attempted = i
			return failSteps(ctx, backend, journal, tx, fmt.Errorf("persist step intent: %w", err))
		}
		if err = backend.ApplyStep(ctx, step); err != nil {
			return failSteps(ctx, backend, journal, tx, fmt.Errorf("apply step %d: %w", i, err))
		}
		if capture, ok := backend.(StepCaptureBackend); ok {
			captured, captureErr := capture.CaptureStep(ctx, step)
			if captureErr != nil {
				return failSteps(ctx, backend, journal, tx, fmt.Errorf("capture step %d: %w", i, captureErr))
			}
			if captured.Kind != step.Kind {
				return failSteps(ctx, backend, journal, tx, errors.New("captured step kind changed"))
			}
			tx.Steps[i] = captured
			if binder, ok := backend.(StepBindingBackend); ok {
				bound, bindErr := binder.BindCapturedStep(ctx, i, cloneSteps(*tx).Steps)
				if bindErr != nil {
					return failSteps(ctx, backend, journal, tx, fmt.Errorf("bind step %d: %w", i, bindErr))
				}
				if len(bound) != len(tx.Steps) {
					return failSteps(ctx, backend, journal, tx, errors.New("bound step count changed"))
				}
				for j := range bound {
					if bound[j].Kind != tx.Steps[j].Kind || (j <= i && !bytes.Equal(bound[j].Data, tx.Steps[j].Data)) {
						return failSteps(ctx, backend, journal, tx, errors.New("bound steps changed an executed operation"))
					}
				}
				tx.Steps = bound
			}
			if err = validateStepRecord(tx); err != nil {
				return failSteps(ctx, backend, journal, tx, fmt.Errorf("invalid captured step: %w", err))
			}
			if err = journal.SaveSteps(*tx); err != nil {
				return failSteps(ctx, backend, journal, tx, fmt.Errorf("persist captured step: %w", err))
			}
			step = captured
		}
		observed, err = backend.InspectStep(ctx, step)
		if err != nil || observed != StepAfter {
			if err == nil {
				err = ErrConflict
			}
			return failSteps(ctx, backend, journal, tx, fmt.Errorf("verify step %d: %w", i, err))
		}
	}
	tx.Status = "pending"
	if err := journal.SaveSteps(*tx); err != nil {
		return failSteps(ctx, backend, journal, tx, fmt.Errorf("persist pending steps: %w", err))
	}
	return nil
}

type rollbackContextKey struct{}

// InRollback distinguishes recovery of a partially restored tree from live verification.
func InRollback(ctx context.Context) bool { return ctx.Value(rollbackContextKey{}) == true }

// RollbackSteps also recovers interrupted calls. It never undoes an operation
// unless the backend can prove that its current after-state is ours.
func RollbackSteps(ctx context.Context, backend StepBackend, journal StepJournal, tx *StepTransaction) error {
	if err := validateSteps(backend, journal, tx); err != nil {
		return err
	}
	if tx.DisabledDirection != "" && tx.UpdateOf == "" {
		provider, ok := backend.(StepDisabledRestoreContext)
		if !ok {
			return errors.New("disabled direction restore verifier unavailable")
		}
		var err error
		ctx, err = provider.WithDisabledRestore(ctx, cloneSteps(*tx))
		if err != nil {
			return err
		}
	}
	switch tx.Status {
	case "prepared", "applying", "pending", "rolling_back", "degraded":
	default:
		return errors.New("step transaction cannot be rolled back")
	}
	ctx = context.WithValue(ctx, rollbackContextKey{}, true)
	tx.Status = "rolling_back"
	if err := journal.SaveSteps(*tx); err != nil {
		return fmt.Errorf("persist rollback: %w", err)
	}
	for tx.Attempted > 0 {
		i := tx.Attempted - 1
		step := tx.Steps[i]
		state, err := backend.InspectStep(ctx, step)
		if err == nil && state == StepAfter {
			err = backend.UndoStep(ctx, step)
			if err == nil {
				if capture, ok := backend.(StepUndoCaptureBackend); ok {
					var updated []Step
					updated, err = capture.CaptureUndoStep(ctx, i, cloneSteps(*tx).Steps)
					if err == nil {
						if len(updated) != len(tx.Steps) {
							err = errors.New("undo capture changed step count")
						} else {
							for j := range updated {
								if updated[j].Kind != tx.Steps[j].Kind || (j > i && !bytes.Equal(updated[j].Data, tx.Steps[j].Data)) {
									err = errors.New("undo capture changed a restored operation")
									break
								}
							}
						}
					}
					if err == nil {
						tx.Steps = updated
						err = validateStepRecord(tx)
					}
					if err == nil {
						err = journal.SaveSteps(*tx)
					}
					if err == nil {
						step = tx.Steps[i]
					}
				}
			}
			if err == nil {
				state, err = backend.InspectStep(ctx, step)
			}
		}
		if err != nil || state != StepBefore {
			if err == nil {
				err = ErrConflict
			}
			tx.Status = "degraded"
			tx.Error = fmt.Sprintf("restore step %d: %v", i, err)
			if saveErr := journal.SaveSteps(*tx); saveErr != nil {
				return fmt.Errorf("%s; persist degraded: %w", tx.Error, saveErr)
			}
			return fmt.Errorf("%w: %s", ErrDegraded, tx.Error)
		}
		tx.Attempted = i
		if err = journal.SaveSteps(*tx); err != nil {
			return fmt.Errorf("persist restored step: %w", err)
		}
	}
	tx.Status = "rolled_back"
	tx.Error = ""
	if err := journal.SaveSteps(*tx); err != nil {
		return fmt.Errorf("persist rollback result: %w", err)
	}
	return nil
}

func failSteps(ctx context.Context, backend StepBackend, journal StepJournal, tx *StepTransaction, cause error) error {
	// Recovery must survive cancellation while retaining ownership evidence.
	if err := RollbackSteps(context.WithoutCancel(ctx), backend, journal, tx); err != nil {
		return fmt.Errorf("%v; rollback: %w", cause, err)
	}
	return cause
}

func validateSteps(backend StepBackend, journal StepJournal, tx *StepTransaction) error {
	if backend == nil || journal == nil {
		return errors.New("invalid step transaction")
	}
	return validateStepRecord(tx)
}

func validateStepRecord(tx *StepTransaction) error {
	if tx == nil || tx.ID == "" || len(tx.ID) > 128 || len(tx.Steps) == 0 || len(tx.Steps) > 32 || tx.Attempted < 0 || tx.Attempted > len(tx.Steps) || len(tx.Error) > 4096 {
		return errors.New("invalid step transaction")
	}
	if len(tx.UpdateOf) > 128 || (tx.UpdateOf != "" && (tx.Target == "" || tx.PlanID == "" || tx.User == "" || tx.Desired == nil)) {
		return errors.New("invalid owned update identity")
	}
	if tx.LastUpdateID != "" {
		if _, err := uuid.Parse(tx.LastUpdateID); err != nil || tx.UpdateOf != "" {
			return errors.New("invalid last owned update")
		}
	}
	switch tx.Status {
	case "prepared", "applying", "pending", "rolling_back", "degraded", "rolled_back", "confirmed":
	default:
		return errors.New("invalid step transaction status")
	}
	if tx.Status == "prepared" && tx.Attempted != 0 || (tx.Status == "pending" || tx.Status == "confirmed") && tx.Attempted != len(tx.Steps) || tx.Status == "rolled_back" && tx.Attempted != 0 {
		return errors.New("inconsistent step transaction progress")
	}
	if tx.Kind != "" && tx.Kind != "bridge" && tx.Kind != "duplex" {
		return errors.New("unsupported step operation kind")
	}
	if tx.DisabledDirection != "" && (tx.Kind != "duplex" || (tx.DisabledDirection != "ingress" && tx.DisabledDirection != "egress")) {
		return errors.New("invalid disabled direction")
	}
	if tx.EnableDirection != "" && (tx.Kind != "duplex" || tx.UpdateOf == "" || tx.DisabledDirection != "" || (tx.EnableDirection != "ingress" && tx.EnableDirection != "egress")) {
		return errors.New("invalid enabled direction")
	}
	if tx.PromotionDesired != nil && (tx.Kind != "" || tx.UpdateOf == "" || tx.EnableDirection != "" || tx.DisabledDirection != "" || tx.SecondaryDesired != nil) {
		return errors.New("invalid ingress promotion")
	}
	if tx.SharedLegacy && (tx.Kind != "" || tx.Target == "" || tx.SecondaryTarget != "" || tx.PromotionDesired != nil) {
		return errors.New("invalid shared legacy ingress")
	}
	if tx.Kind == "bridge" && (tx.Target == "" || tx.SecondaryTarget == "" || tx.Target == tx.SecondaryTarget || len(tx.SecondaryTarget) > 256 || tx.Desired == nil || tx.SecondaryDesired == nil) {
		return errors.New("invalid bridge operation metadata")
	}
	if tx.Kind == "duplex" && (tx.Target == "" || tx.SecondaryTarget != "" || tx.Desired == nil || tx.SecondaryDesired == nil) {
		return errors.New("invalid duplex operation metadata")
	}
	if tx.Kind == "" && (tx.SecondaryTarget != "" || tx.SecondaryDesired != nil) {
		return errors.New("unexpected secondary operation metadata")
	}
	for _, step := range tx.Steps {
		if step.Kind == "" || len(step.Kind) > 64 || len(step.Data) == 0 || len(step.Data) > 16384 || !json.Valid(step.Data) {
			return errors.New("invalid step")
		}
	}
	return nil
}

// PlanSteps is internal: callers must construct typed steps after checking the
// requested targets. User-supplied raw steps must never be passed to it.
func (m *Manager) PlanSteps(user, target string, revision uint64, steps []Step) (StepPlan, error) {
	return m.planSteps(user, target, revision, steps, false, "", false)
}

func (m *Manager) planSteps(user, target string, revision uint64, steps []Step, allowOwners bool, kind string, shared bool) (StepPlan, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return StepPlan{}, ErrClosed
	}
	if m.state.Degraded {
		return StepPlan{}, ErrDegraded
	}
	if m.stepBackend == nil {
		return StepPlan{}, errors.New("step backend unavailable")
	}
	if _, ok := m.stepBackend.(StepFinalVerifier); !ok {
		return StepPlan{}, errors.New("final step verification unavailable")
	}
	if m.state.Active != nil || m.state.StepRecovery != nil || !stepTargetWithShared(m.state.Owned, target, kind, shared) || revision != m.state.Revision || (len(m.state.StepOwners) != 0 && (!allowOwners || !compatibleStepTargets(m.state.StepOwners, target, kind))) {
		return StepPlan{}, ErrConflict
	}
	if len(m.state.StepOwners) != 0 {
		if _, ok := m.stepBackend.(StepOwnershipContext); !ok {
			return StepPlan{}, errors.New("owned step reference verifier unavailable")
		}
	}
	if user == "" || target == "" || len(user) > 64 || len(target) > 256 {
		return StepPlan{}, errors.New("invalid step plan owner or target")
	}
	tx := StepTransaction{ID: "validation", Status: "prepared", Steps: steps}
	if err := validateStepRecord(&tx); err != nil {
		return StepPlan{}, err
	}
	now := m.clock()
	for id, p := range m.stepPlans {
		if !now.Before(p.ExpiresAt) {
			delete(m.stepPlans, id)
		}
	}
	if len(m.stepPlans) >= 256 {
		return StepPlan{}, errors.New("step plan capacity reached")
	}
	p := StepPlan{ID: uuid.NewString(), User: user, Target: target, Revision: revision, ExpiresAt: now.Add(m.planTTL), Steps: cloneSteps(tx).Steps, SharedLegacy: shared}
	m.stepPlans[p.ID] = p
	return cloneStepPlan(p), nil
}

func cloneStepPlan(p StepPlan) StepPlan {
	if p.Desired != nil {
		v := cloneProfile(*p.Desired)
		p.Desired = &v
	}
	if p.SecondaryDesired != nil {
		v := cloneProfile(*p.SecondaryDesired)
		p.SecondaryDesired = &v
	}
	if p.PromotionDesired != nil {
		v := cloneProfile(*p.PromotionDesired)
		p.PromotionDesired = &v
	}
	p.Steps = cloneSteps(StepTransaction{Steps: p.Steps}).Steps
	return p
}

func cloneSteps(tx StepTransaction) StepTransaction {
	if tx.Desired != nil {
		v := cloneProfile(*tx.Desired)
		tx.Desired = &v
	}
	if tx.SecondaryDesired != nil {
		v := cloneProfile(*tx.SecondaryDesired)
		tx.SecondaryDesired = &v
	}
	if tx.PromotionDesired != nil {
		v := cloneProfile(*tx.PromotionDesired)
		tx.PromotionDesired = &v
	}
	tx.Steps = append([]Step(nil), tx.Steps...)
	for i := range tx.Steps {
		tx.Steps[i].Data = append(json.RawMessage(nil), tx.Steps[i].Data...)
	}
	return tx
}

func (m *Manager) PlanIngressPromotion(ctx context.Context, user, target string, revision uint64, egress domain.Profile) (StepPlan, error) {
	if err := egress.Validate(m.limits); err != nil {
		return StepPlan{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return StepPlan{}, ErrClosed
	}
	if m.state.Degraded {
		return StepPlan{}, ErrDegraded
	}
	if m.state.Active != nil || m.state.StepRecovery != nil || !stepTargetCompatible(m.state.Owned, target, "") || revision != m.state.Revision {
		return StepPlan{}, ErrConflict
	}
	var owner *StepTransaction
	for _, candidate := range m.state.StepOwners {
		if candidate.Target == target && candidate.User == user && candidate.Kind == "" {
			v := cloneSteps(candidate)
			owner = &v
			break
		}
	}
	if owner == nil || owner.Desired == nil {
		return StepPlan{}, ErrConflict
	}
	builder, ok := m.stepBackend.(StepIngressPromotionBackend)
	if !ok {
		return StepPlan{}, errors.New("ingress promotion unavailable")
	}
	if err := m.verifyOwnedStepsLocked(ctx); err != nil {
		return StepPlan{}, err
	}
	proofCtx, err := m.withLegacyStepProof(ctx)
	if err != nil {
		return StepPlan{}, err
	}
	ctx = proofCtx
	steps, err := builder.BuildIngressPromotion(ctx, *owner, egress)
	if err != nil {
		return StepPlan{}, err
	}
	now := m.clock()
	for id, p := range m.stepPlans {
		if !now.Before(p.ExpiresAt) {
			delete(m.stepPlans, id)
		}
	}
	if len(m.stepPlans) >= 256 {
		return StepPlan{}, errors.New("step plan capacity reached")
	}
	a, z := cloneProfile(*owner.Desired), cloneProfile(egress)
	p := StepPlan{ID: uuid.NewString(), User: user, Target: target, Revision: revision, ExpiresAt: now.Add(m.planTTL), Steps: steps, Desired: &a, PromotionDesired: &z, UpdateOf: owner.ID}
	m.stepPlans[p.ID] = p
	return cloneStepPlan(p), nil
}

func (m *Manager) planOwnedStepUpdate(ctx context.Context, user, target, kind, direction string, revision uint64, desired domain.Profile, secondary *domain.Profile) (StepPlan, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return StepPlan{}, ErrClosed
	}
	if m.state.Degraded {
		return StepPlan{}, ErrDegraded
	}
	if m.state.Active != nil || m.state.StepRecovery != nil || revision != m.state.Revision {
		return StepPlan{}, ErrConflict
	}
	var owner *StepTransaction
	for _, candidate := range m.state.StepOwners {
		if candidate.Target == target && candidate.User == user && candidate.Kind == kind {
			copy := cloneSteps(candidate)
			owner = &copy
			break
		}
	}
	if owner == nil || owner.Desired == nil || owner.DisabledDirection == direction {
		return StepPlan{}, ErrConflict
	}
	if !stepTargetWithShared(m.state.Owned, target, kind, owner.SharedLegacy) {
		return StepPlan{}, ErrConflict
	}
	if (direction == "ingress" || direction == "a_to_b") && matchesDesired(owner.Desired, desired) || (direction == "egress" || direction == "b_to_a") && (secondary == nil || matchesDesired(owner.SecondaryDesired, *secondary)) {
		return StepPlan{}, errors.New("direction already has the requested profile")
	}
	builder, ok := m.stepBackend.(StepUpdateBackend)
	if !ok {
		return StepPlan{}, errors.New("owned direction update unavailable")
	}
	if err := m.verifyOwnedStepsLocked(ctx); err != nil {
		return StepPlan{}, err
	}
	proofCtx, err := m.withLegacyStepProof(ctx)
	if err != nil {
		return StepPlan{}, err
	}
	ctx = proofCtx
	profile := desired
	if direction == "egress" || direction == "b_to_a" {
		profile = *secondary
	}
	steps, err := builder.BuildOwnedStepUpdate(ctx, *owner, direction, profile)
	if err != nil {
		return StepPlan{}, err
	}
	tx := StepTransaction{ID: "validation", Status: "prepared", Steps: steps}
	if err = validateStepRecord(&tx); err != nil {
		return StepPlan{}, err
	}
	now := m.clock()
	for id, plan := range m.stepPlans {
		if !now.Before(plan.ExpiresAt) {
			delete(m.stepPlans, id)
		}
	}
	if len(m.stepPlans) >= 256 {
		return StepPlan{}, errors.New("step plan capacity reached")
	}
	copyDesired := cloneProfile(desired)
	p := StepPlan{ID: uuid.NewString(), User: user, Target: target, SecondaryTarget: owner.SecondaryTarget, Revision: revision, ExpiresAt: now.Add(m.planTTL), Steps: cloneSteps(tx).Steps, Desired: &copyDesired, Kind: kind, UpdateOf: owner.ID, DisabledDirection: owner.DisabledDirection, SharedLegacy: owner.SharedLegacy}
	if secondary != nil {
		value := cloneProfile(*secondary)
		p.SecondaryDesired = &value
	}
	m.stepPlans[p.ID] = p
	return cloneStepPlan(p), nil
}

// PlanDuplexDisable retains the other direction and journals the reversible
// removal of exactly one owned filter or qdisc before touching the kernel.
func (m *Manager) PlanDuplexDisable(ctx context.Context, user, target, direction string, revision uint64) (StepPlan, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return StepPlan{}, ErrClosed
	}
	if m.state.Degraded {
		return StepPlan{}, ErrDegraded
	}
	if (direction != "ingress" && direction != "egress") || m.state.Active != nil || m.state.StepRecovery != nil || !stepTargetCompatible(m.state.Owned, target, "duplex") || revision != m.state.Revision {
		return StepPlan{}, ErrConflict
	}
	var owner *StepTransaction
	for _, item := range m.state.StepOwners {
		if item.Target == target && item.User == user && item.Kind == "duplex" {
			v := cloneSteps(item)
			owner = &v
			break
		}
	}
	if owner == nil || owner.Desired == nil || owner.SecondaryDesired == nil || owner.DisabledDirection != "" {
		return StepPlan{}, ErrConflict
	}
	builder, ok := m.stepBackend.(StepDisableBackend)
	if !ok {
		return StepPlan{}, errors.New("direction disable unavailable")
	}
	if err := m.verifyOwnedStepsLocked(ctx); err != nil {
		return StepPlan{}, err
	}
	proofCtx, err := m.withLegacyStepProof(ctx)
	if err != nil {
		return StepPlan{}, err
	}
	ctx = proofCtx
	steps, err := builder.BuildOwnedStepDisable(ctx, *owner, direction)
	if err != nil {
		return StepPlan{}, err
	}
	now := m.clock()
	for id, plan := range m.stepPlans {
		if !now.Before(plan.ExpiresAt) {
			delete(m.stepPlans, id)
		}
	}
	if len(m.stepPlans) >= 256 {
		return StepPlan{}, errors.New("step plan capacity reached")
	}
	a, z := cloneProfile(*owner.Desired), cloneProfile(*owner.SecondaryDesired)
	p := StepPlan{ID: uuid.NewString(), User: user, Target: target, Revision: revision, ExpiresAt: now.Add(m.planTTL), Steps: steps, Desired: &a, Kind: "duplex", SecondaryDesired: &z, UpdateOf: owner.ID, DisabledDirection: direction}
	m.stepPlans[p.ID] = p
	return cloneStepPlan(p), nil
}

// PlanDuplexEnable restores the last confirmed profile for an inactive
// direction, preserving the independently managed opposite direction.
func (m *Manager) PlanDuplexEnable(ctx context.Context, user, target, direction string, revision uint64) (StepPlan, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return StepPlan{}, ErrClosed
	}
	if m.state.Degraded {
		return StepPlan{}, ErrDegraded
	}
	if (direction != "ingress" && direction != "egress") || m.state.Active != nil || m.state.StepRecovery != nil || !stepTargetCompatible(m.state.Owned, target, "duplex") || revision != m.state.Revision {
		return StepPlan{}, ErrConflict
	}
	var owner *StepTransaction
	for _, item := range m.state.StepOwners {
		if item.Target == target && item.User == user && item.Kind == "duplex" {
			v := cloneSteps(item)
			owner = &v
			break
		}
	}
	if owner == nil || owner.Desired == nil || owner.SecondaryDesired == nil || owner.DisabledDirection != direction {
		return StepPlan{}, ErrConflict
	}
	builder, ok := m.stepBackend.(StepEnableBackend)
	if !ok {
		return StepPlan{}, errors.New("direction enable unavailable")
	}
	if err := m.verifyOwnedStepsLocked(ctx); err != nil {
		return StepPlan{}, err
	}
	proofCtx, err := m.withLegacyStepProof(ctx)
	if err != nil {
		return StepPlan{}, err
	}
	ctx = proofCtx
	steps, err := builder.BuildOwnedStepEnable(ctx, *owner, direction)
	if err != nil {
		return StepPlan{}, err
	}
	now := m.clock()
	for id, plan := range m.stepPlans {
		if !now.Before(plan.ExpiresAt) {
			delete(m.stepPlans, id)
		}
	}
	if len(m.stepPlans) >= 256 {
		return StepPlan{}, errors.New("step plan capacity reached")
	}
	a, z := cloneProfile(*owner.Desired), cloneProfile(*owner.SecondaryDesired)
	p := StepPlan{ID: uuid.NewString(), User: user, Target: target, Revision: revision, ExpiresAt: now.Add(m.planTTL), Steps: steps, Desired: &a, Kind: "duplex", SecondaryDesired: &z, UpdateOf: owner.ID, EnableDirection: direction}
	m.stepPlans[p.ID] = p
	return cloneStepPlan(p), nil
}

// PlanBridge constructs typed operations for both directions. The backend
// alone chooses kernel operations; clients supply only ports and profiles.
func (m *Manager) PlanBridge(ctx context.Context, user, first, second string, revision uint64, firstToSecond, secondToFirst domain.Profile) (StepPlan, error) {
	if err := firstToSecond.Validate(m.limits); err != nil {
		return StepPlan{}, err
	}
	if err := secondToFirst.Validate(m.limits); err != nil {
		return StepPlan{}, err
	}
	if owner := m.OwnedStepKind(user, first, "bridge"); owner != nil {
		if owner.Target != first || owner.SecondaryTarget != second {
			return StepPlan{}, ErrConflict
		}
		firstChanged := !matchesDesired(owner.Desired, firstToSecond)
		secondChanged := !matchesDesired(owner.SecondaryDesired, secondToFirst)
		if firstChanged == secondChanged {
			return StepPlan{}, errors.New("change exactly one direction at a time")
		}
		direction := "a_to_b"
		if secondChanged {
			direction = "b_to_a"
		}
		return m.planOwnedStepUpdate(ctx, user, first, "bridge", direction, revision, firstToSecond, &secondToFirst)
	}
	builder, ok := m.stepBackend.(BridgeStepPlanner)
	if !ok {
		return StepPlan{}, errors.New("bridge planner unavailable")
	}
	steps, err := builder.BuildBridgeSteps(ctx, first, second, firstToSecond, secondToFirst)
	if err != nil {
		return StepPlan{}, err
	}
	plan, err := m.planSteps(user, first, revision, steps, false, "bridge", false)
	if err != nil {
		return StepPlan{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	saved, ok := m.stepPlans[plan.ID]
	if !ok {
		return StepPlan{}, ErrConflict
	}
	a, b := cloneProfile(firstToSecond), cloneProfile(secondToFirst)
	saved.Kind, saved.SecondaryTarget = "bridge", second
	saved.Desired, saved.SecondaryDesired = &a, &b
	m.stepPlans[plan.ID] = saved
	return cloneStepPlan(saved), nil
}

// PlanDuplex controls ingress and egress together on one validated target.
func (m *Manager) PlanDuplex(ctx context.Context, user, target string, revision uint64, ingress, egress domain.Profile) (StepPlan, error) {
	if err := ingress.Validate(m.limits); err != nil {
		return StepPlan{}, err
	}
	if err := egress.Validate(m.limits); err != nil {
		return StepPlan{}, err
	}
	if owner := m.OwnedStepKind(user, target, "duplex"); owner != nil {
		ingressChanged := !matchesDesired(owner.Desired, ingress)
		egressChanged := !matchesDesired(owner.SecondaryDesired, egress)
		if ingressChanged == egressChanged {
			return StepPlan{}, errors.New("change exactly one direction at a time")
		}
		direction := "ingress"
		if egressChanged {
			direction = "egress"
		}
		return m.planOwnedStepUpdate(ctx, user, target, "duplex", direction, revision, ingress, &egress)
	}
	builder, ok := m.stepBackend.(DuplexStepPlanner)
	if !ok {
		return StepPlan{}, errors.New("duplex planner unavailable")
	}
	m.mu.Lock()
	proofCtx, err := m.stepOwnershipContext(ctx)
	m.mu.Unlock()
	if err != nil {
		return StepPlan{}, err
	}
	steps, err := builder.BuildDuplexSteps(proofCtx, target, ingress, egress)
	if err != nil {
		return StepPlan{}, err
	}
	plan, err := m.planSteps(user, target, revision, steps, true, "duplex", false)
	if err != nil {
		return StepPlan{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	saved, ok := m.stepPlans[plan.ID]
	if !ok {
		return StepPlan{}, ErrConflict
	}
	a, b := cloneProfile(ingress), cloneProfile(egress)
	saved.Kind, saved.Desired, saved.SecondaryDesired = "duplex", &a, &b
	m.stepPlans[plan.ID] = saved
	return cloneStepPlan(saved), nil
}

// PlanIngress accepts a profile and asks the backend to construct typed
// steps; clients cannot supply arbitrary steps over IPC.
func (m *Manager) PlanIngress(ctx context.Context, user, target string, revision uint64, p domain.Profile) (StepPlan, error) {
	if err := p.Validate(m.limits); err != nil {
		return StepPlan{}, err
	}
	if m.OwnedStepKind(user, target, "") != nil {
		return m.planOwnedStepUpdate(ctx, user, target, "", "ingress", revision, p, nil)
	}
	builder, ok := m.stepBackend.(IngressStepPlanner)
	if !ok {
		return StepPlan{}, errors.New("ingress planner unavailable")
	}
	m.mu.Lock()
	_, shared := m.state.Owned[target]
	if shared {
		if _, ok := m.stepBackend.(StepSharedLegacyBackend); !ok {
			m.mu.Unlock()
			return StepPlan{}, ErrConflict
		}
		if m.state.Active != nil || m.state.StepRecovery != nil || m.state.Degraded || m.state.Revision != revision {
			m.mu.Unlock()
			return StepPlan{}, ErrConflict
		}
		if err := m.verifyLegacyOwnedLocked(ctx); err != nil {
			m.mu.Unlock()
			return StepPlan{}, err
		}
	}
	proofCtx, err := m.stepOwnershipContext(ctx)
	m.mu.Unlock()
	if err != nil {
		return StepPlan{}, err
	}
	steps, err := builder.BuildIngressSteps(proofCtx, target, p)
	if err != nil {
		return StepPlan{}, err
	}
	plan, err := m.planSteps(user, target, revision, steps, true, "", shared)
	if err != nil {
		return StepPlan{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	saved, ok := m.stepPlans[plan.ID]
	if !ok {
		return StepPlan{}, ErrConflict
	}
	v := cloneProfile(p)
	saved.Desired = &v
	m.stepPlans[plan.ID] = saved
	return cloneStepPlan(saved), nil
}

// managerStepJournal persists step intent in the same locked journal as TC.
type managerStepJournal struct{ m *Manager }

func (j managerStepJournal) SaveSteps(tx StepTransaction) error {
	if err := validateStepRecord(&tx); err != nil {
		return err
	}
	old := j.m.state.StepRecovery
	var oldOperation StepTransaction
	var hadOperation bool
	saved := cloneSteps(tx)
	j.m.state.StepRecovery = &saved
	if tx.PlanID != "" {
		oldOperation, hadOperation = j.m.state.StepOperations[tx.ID]
		j.m.state.StepOperations[tx.ID] = cloneSteps(tx)
	}
	if err := j.m.journal.Save(j.m.state); err != nil {
		j.m.state.StepRecovery = old
		if tx.PlanID != "" {
			if hadOperation {
				j.m.state.StepOperations[tx.ID] = oldOperation
			} else {
				delete(j.m.state.StepOperations, tx.ID)
			}
		}
		return err
	}
	return nil
}

// RunStepPreflight is an internal, serialized apply-and-restore trial. It is
// not an API for committing topology: topology ownership and drift handling
// must be implemented before a caller can retain a multi-step change.
func (m *Manager) RunStepPreflight(ctx context.Context, tx StepTransaction) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.runStepPreflightLocked(ctx, tx, false)
}

func (m *Manager) runStepPreflightLocked(ctx context.Context, tx StepTransaction, allowOwners bool) error {
	if m.closed {
		return ErrClosed
	}
	if m.state.Degraded {
		return ErrDegraded
	}
	if m.stepBackend == nil {
		return errors.New("step backend unavailable")
	}
	if m.state.Active != nil || m.state.StepRecovery != nil || !stepTargetWithShared(m.state.Owned, tx.Target, tx.Kind, tx.SharedLegacy) || (len(m.state.StepOwners) != 0 && (!allowOwners || tx.Desired == nil || !compatibleStepTargets(m.state.StepOwners, tx.Target, tx.Kind))) {
		return ErrConflict
	}
	if err := m.verifyLegacyOwnedLocked(ctx); err != nil {
		return err
	}
	journal := managerStepJournal{m}
	err := RunSteps(ctx, m.stepBackend, journal, &tx)
	if err == nil {
		err = RollbackSteps(context.WithoutCancel(ctx), m.stepBackend, journal, &tx)
	}
	if err != nil && (m.state.StepRecovery == nil || m.state.StepRecovery.Status != "rolled_back") {
		if m.state.StepRecovery != nil {
			m.state.Degraded = true
			m.state.DegradedReason = "step recovery failed"
			if saveErr := m.journal.Save(m.state); saveErr != nil {
				return fmt.Errorf("%v; persist degraded: %w", err, saveErr)
			}
			return fmt.Errorf("%w: step preflight recovery failed: %v", ErrDegraded, err)
		}
		return err
	}
	if m.state.StepRecovery != nil {
		previous := m.state.StepRecovery
		m.state.StepRecovery = nil
		m.state.Revision++
		if saveErr := m.journal.Save(m.state); saveErr != nil {
			m.state.Revision--
			m.state.StepRecovery = previous
			m.state.Degraded = true
			m.state.DegradedReason = "could not persist step recovery"
			return fmt.Errorf("persist step recovery: %w", saveErr)
		}
	}
	return err
}
