// Package transaction coordinates recoverable changes without assuming netlink is atomic.
package transaction

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"log"
	"reflect"
	"sort"
	"sync"
	"time"

	"github.com/google/uuid"
	"netlab/internal/domain"
)

var (
	ErrConflict  = errors.New("state conflict")
	ErrProtected = errors.New("target is protected or its management path is unknown")
	ErrExpired   = errors.New("plan expired")
	ErrDegraded  = errors.New("recovery required")
	ErrClosed    = errors.New("transaction manager stopped")
	ErrPreflight = errors.New("physical interface requires a successful restore test")
)

// Snapshot is a backend-verified description; Fingerprint excludes counters.
// RootTree records the standard physical queue layout before netem replaces it.
// The snapshot fingerprint independently binds this layout to the device.
type RootTree struct {
	Kind    string `json:"kind"`
	Queues  int    `json:"queues"`
	Default string `json:"default"`
}
type Snapshot struct {
	Tree                RootTree        `json:"root_tree,omitzero"`
	Target              string          `json:"target"`
	Fingerprint         string          `json:"fingerprint"`
	Profile             *domain.Profile `json:"profile"`
	OwnershipSeed       uint64          `json:"ownership_seed,omitempty"`
	QdiscKind           string          `json:"qdisc_kind"`
	QdiscHandle         uint32          `json:"qdisc_handle"`
	BaselineFingerprint string          `json:"baseline_fingerprint,omitempty"`
	CanForget           bool            `json:"can_forget,omitempty"`
	Physical            bool            `json:"physical"`
	Protected           bool            `json:"protected"`
	Reasons             []string        `json:"reasons"`
}
type Plan struct {
	ID        string         `json:"id"`
	User      string         `json:"-"`
	Revision  uint64         `json:"revision"`
	Before    Snapshot       `json:"before"`
	Desired   domain.Profile `json:"desired"`
	Disable   bool           `json:"disable"`
	Preflight bool           `json:"preflight"`
	ExpiresAt time.Time      `json:"expires_at"`
}
type Operation struct {
	ID                 string         `json:"id"`
	PlanID             string         `json:"plan_id"`
	User               string         `json:"user"`
	IdempotencyKey     string         `json:"idempotency_key"`
	OwnershipSeed      uint64         `json:"ownership_seed"`
	Before             Snapshot       `json:"before"`
	Desired            domain.Profile `json:"desired"`
	Disable            bool           `json:"disable"`
	Preflight          bool           `json:"preflight"`
	Status             string         `json:"status"`
	Deadline           time.Time      `json:"deadline"`
	AppliedFingerprint string         `json:"applied_fingerprint,omitempty"`
	Error              string         `json:"error,omitempty"`
	Effects            []string       `json:"effects"`
}
type State struct {
	SchemaVersion      int                        `json:"schema_version"`
	AgentSessionActive bool                       `json:"agent_session_active,omitempty"`
	ScenarioFence      string                     `json:"scenario_fence,omitempty"`
	Revision           uint64                     `json:"revision"`
	Degraded           bool                       `json:"degraded"`
	DegradedReason     string                     `json:"degraded_reason,omitempty"`
	Active             *Operation                 `json:"active,omitempty"`
	StepRecovery       *StepTransaction           `json:"step_recovery,omitempty"`
	StepOwned          *StepTransaction           `json:"step_owned,omitempty"`
	StepOwners         map[string]StepTransaction `json:"step_owners,omitempty"`
	StepOperations     map[string]StepTransaction `json:"step_operations,omitempty"`
	Operations         map[string]Operation       `json:"operations"`
	Owned              map[string]Owned           `json:"owned"`
	Verified           map[string]string          `json:"verified"`
}
type Owned struct {
	BaselineBootID      string         `json:"baseline_boot_id,omitempty"`
	Tree                RootTree       `json:"root_tree,omitzero"`
	Fingerprint         string         `json:"fingerprint"`
	Profile             domain.Profile `json:"profile"`
	OwnershipSeed       uint64         `json:"ownership_seed"`
	BaselineFingerprint string         `json:"baseline_fingerprint"`
}
type TargetState struct {
	Target            string          `json:"target"`
	Revision          uint64          `json:"revision"`
	Desired           *domain.Profile `json:"desired"`
	ObservedQdisc     string          `json:"observed_qdisc"`
	InSync            bool            `json:"in_sync"`
	Pending           bool            `json:"pending"`
	Degraded          bool            `json:"degraded"`
	PreflightRequired bool            `json:"preflight_required"`
}

// Backend must compare the expected state immediately before changing it, and
// Rollback must refuse to overwrite externally changed or unrecognized state.
type Backend interface {
	Inspect(context.Context, string) (Snapshot, error)
	Validate(context.Context, Snapshot, domain.Profile, bool) error
	Apply(context.Context, Snapshot, domain.Profile, uint64, bool) error
	Verify(context.Context, Snapshot, domain.Profile, uint64, bool) (string, error)
	Rollback(context.Context, Snapshot, domain.Profile, uint64, bool, bool) error
}
type Journal interface {
	Load() (State, error)
	Save(State) error
}

// compatibleJournal keeps existing single-owner records readable by older
// agents until a state genuinely requires the newer representation.
type compatibleJournal struct{ Journal }

func (j compatibleJournal) Save(state State) error {
	if requiresMixedJournal(state) && state.SchemaVersion < 3 {
		state.SchemaVersion = 3
	}
	hasUpdates := false
	for _, op := range state.StepOperations {
		if op.UpdateOf != "" {
			hasUpdates = true
			break
		}
	}
	if state.SchemaVersion == 2 && !hasUpdates && state.StepOwned == nil && len(state.StepOwners) <= 1 && (len(state.StepOwners) == 0 || state.StepRecovery == nil) {
		state.SchemaVersion = 1
		for _, owned := range state.StepOwners {
			copy := cloneSteps(owned)
			state.StepOwned = &copy
		}
		state.StepOwners = nil
	}
	return j.Journal.Save(state)
}

type Manager struct {
	mu                  sync.Mutex
	backend             Backend
	journal             Journal
	limits              domain.Limits
	state               State
	plans               map[string]Plan
	stepPlans           map[string]StepPlan
	planTTL, confirmTTL time.Duration
	clock               func() time.Time
	timer               *time.Timer
	closed              bool
	stepBackend         StepBackend
}

// Open reconciles any interrupted operation before allowing further changes.
func Open(ctx context.Context, b Backend, j Journal, limits domain.Limits, planTTL, confirmTTL time.Duration) (*Manager, error) {
	return OpenWithStepBackend(ctx, b, nil, j, limits, planTTL, confirmTTL)
}

// OpenWithStepBackend reconciles interrupted multi-step work before serving.
func OpenWithStepBackend(ctx context.Context, b Backend, steps StepBackend, j Journal, limits domain.Limits, planTTL, confirmTTL time.Duration) (*Manager, error) {
	if b == nil || j == nil || planTTL <= 0 || confirmTTL <= 0 {
		return nil, errors.New("invalid transaction configuration")
	}
	state, err := j.Load()
	if err != nil {
		return nil, err
	}
	if state.SchemaVersion == 0 && state.Operations == nil && state.Owned == nil && state.Verified == nil && state.Active == nil && state.StepRecovery == nil && state.StepOwned == nil && state.StepOwners == nil && state.StepOperations == nil && !state.Degraded && state.DegradedReason == "" && state.Revision == 0 {
		state.SchemaVersion = 1
	}
	if state.SchemaVersion != 1 && state.SchemaVersion != 2 && state.SchemaVersion != 3 && state.SchemaVersion != 4 {
		return nil, errors.New("unsupported journal schema")
	}
	if state.ScenarioFence != "" {
		if state.SchemaVersion < 4 {
			return nil, errors.New("scenario fence requires journal version 4")
		}
		if _, err = uuid.Parse(state.ScenarioFence); err != nil {
			return nil, errors.New("invalid scenario fence")
		}
	}
	if state.SchemaVersion < 3 && requiresMixedJournal(state) {
		return nil, errors.New("mixed ownership requires journal version 3")
	}
	if state.StepOwned != nil && (len(state.Owned) > 0 || state.Active != nil) {
		return nil, errors.New("legacy step ownership conflicts with egress")
	}
	if state.SchemaVersion == 1 {
		if len(state.StepOwners) != 0 {
			return nil, errors.New("unexpected version 1 step owners")
		}
		state.StepOwners = make(map[string]StepTransaction)
		if state.StepOwned != nil {
			state.StepOwners[state.StepOwned.ID] = cloneSteps(*state.StepOwned)
			state.StepOwned = nil
		}
		state.SchemaVersion = 2
	} else if state.StepOwned != nil {
		return nil, errors.New("legacy step ownership in version 2 journal")
	}
	if state.StepOwners == nil {
		state.StepOwners = make(map[string]StepTransaction)
	}
	if len(state.StepOwners) > 1 {
		if _, ok := steps.(StepOwnershipContext); !ok {
			return nil, errors.New("owned step reference verifier required")
		}
	}
	if state.Operations == nil {
		state.Operations = map[string]Operation{}
	}
	if state.Owned == nil {
		state.Owned = map[string]Owned{}
	}
	if state.StepOperations == nil {
		state.StepOperations = map[string]StepTransaction{}
	}
	if err := validateStepOwners(state.StepOwners); err != nil {
		return nil, err
	}
	for id, owned := range state.StepOwners {
		if history, ok := state.StepOperations[id]; !ok || !reflect.DeepEqual(history, owned) {
			return nil, errors.New("inconsistent owned step record")
		}
	}
	if state.Verified == nil {
		state.Verified = map[string]string{}
	}
	if len(state.Verified) > 1024 {
		return nil, errors.New("too many preflight records")
	}
	for target, fingerprint := range state.Verified {
		if target == "" || len(target) > 256 || fingerprint == "" || len(fingerprint) > 256 {
			return nil, errors.New("invalid preflight record")
		}
	}
	for target, owned := range state.Owned {
		if target == "" || owned.Fingerprint == "" || owned.OwnershipSeed == 0 || owned.BaselineFingerprint == "" {
			return nil, errors.New("invalid ownership record")
		}
		if err := owned.Profile.Validate(limits); err != nil {
			return nil, fmt.Errorf("invalid ownership profile: %w", err)
		}
	}
	if state.Active != nil {
		if state.Active.OwnershipSeed == 0 {
			return nil, errors.New("invalid recovery ownership seed")
		}
		if !state.Active.Disable {
			if err := state.Active.Desired.Validate(limits); err != nil {
				return nil, fmt.Errorf("invalid recovery profile: %w", err)
			}
		}
	}
	if state.StepRecovery != nil {
		if err := validateStepRecord(state.StepRecovery); err != nil {
			return nil, fmt.Errorf("invalid step recovery: %w", err)
		}
		if state.Active != nil {
			return nil, errors.New("concurrent recovery records")
		}
		if !compatibleStepRecovery(state.StepOwners, state.StepRecovery) {
			return nil, errors.New("concurrent owned and pending step transactions")
		}
		if len(state.StepOwners) != 0 {
			if _, ok := steps.(StepOwnershipContext); !ok {
				return nil, errors.New("owned step reference verifier required")
			}
		}
		if steps == nil && state.StepRecovery.Status != "rolled_back" {
			return nil, errors.New("step recovery backend required")
		}
		if state.StepRecovery.SharedLegacy && state.StepRecovery.UpdateOf == "" {
			verifier, ok := steps.(StepSharedLegacyBackend)
			if !ok {
				return nil, errors.New("shared legacy verifier required")
			}
			if err := verifier.ValidateSharedLegacy(*state.StepRecovery); err != nil {
				return nil, err
			}
		}
	}
	for id, owned := range state.StepOwners {
		if id != owned.ID {
			return nil, errors.New("invalid owned step key")
		}
		if err := validateOwnedSteps(&owned); err != nil {
			return nil, err
		}
		if steps == nil {
			return nil, errors.New("owned step backend required")
		}
		if err := validateDisabledOwner(steps, owned); err != nil {
			return nil, fmt.Errorf("invalid disabled owner: %w", err)
		}
		if owned.SharedLegacy {
			verifier, ok := steps.(StepSharedLegacyBackend)
			if !ok {
				return nil, errors.New("shared legacy verifier required")
			}
			if err := verifier.ValidateSharedLegacy(owned); err != nil {
				return nil, err
			}
		}
		if _, ok := steps.(StepFinalVerifier); !ok {
			return nil, errors.New("owned step verifier required")
		}
	}
	if !compatibleMixedOwnership(state.Owned, state.Active, state.StepOwners, state.StepRecovery) {
		return nil, errors.New("incompatible mixed ownership")
	}
	m := &Manager{backend: b, stepBackend: steps, journal: compatibleJournal{j}, limits: limits, state: state, plans: map[string]Plan{}, stepPlans: map[string]StepPlan{}, planTTL: planTTL, confirmTTL: confirmTTL, clock: time.Now}
	// A failed link operation may now be absent (operator cleanup) or
	// provably ours. Retry only this bounded recovery before scenario startup,
	// using the same ownership checks as local recovery. Never clear unrelated drift.
	retry, canRetry := steps.(interface{ RetryLinkRecovery(Step) bool })
	if tx := state.StepRecovery; canRetry && tx != nil && state.Degraded && state.DegradedReason == "step recovery failed" && state.Active == nil && tx.Attempted > 0 && len(tx.Steps) > 0 && retry.RetryLinkRecovery(tx.Steps[0]) {
		if _, err = m.RecoverLocal(ctx); err != nil {
			return m, fmt.Errorf("retry interrupted link operation: %w", err)
		}
		return m, nil
	}
	if state.StepRecovery != nil && !state.Degraded {
		if state.StepRecovery.Status != "rolled_back" {
			tx := cloneSteps(*state.StepRecovery)
			if err = m.verifyLegacyOwnedLocked(ctx); err != nil {
				return m, fmt.Errorf("verify confirmed egress before step recovery: %w", err)
			}
			if err = m.validateStepUpdate(tx); err != nil {
				return nil, fmt.Errorf("invalid owned update recovery: %w", err)
			}
			recoveryCtx, contextErr := m.stepOwnershipContextExcept(ctx, tx.UpdateOf)
			if contextErr != nil {
				return nil, contextErr
			}
			if err = RollbackSteps(recoveryCtx, steps, managerStepJournal{m}, &tx); err != nil {
				m.state.Degraded = true
				m.state.DegradedReason = "step recovery failed"
				if saveErr := m.journal.Save(m.state); saveErr != nil {
					return m, fmt.Errorf("step recovery: %v; persist degraded: %w", err, saveErr)
				}
				return m, fmt.Errorf("step recovery: %w", err)
			}
		}
		m.state.StepRecovery = nil
		m.state.Revision++
		if err = m.journal.Save(m.state); err != nil {
			return nil, fmt.Errorf("persist step recovery: %w", err)
		}
	}
	if state.Active != nil && !state.Degraded {
		m.mu.Lock()
		err = m.rollbackLocked(ctx, "restart")
		m.mu.Unlock()
		if err != nil {
			return m, fmt.Errorf("startup recovery: %w", err)
		}
	}
	return m, nil
}
func (m *Manager) Revision() uint64 { m.mu.Lock(); defer m.mu.Unlock(); return m.state.Revision }

// OperationSlots reports bounded journal capacity without exposing its contents.
func (m *Manager) OperationSlots() (int, int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return 1024 - len(m.state.Operations), 1024 - len(m.state.StepOperations)
}

// BeginScenarioFence makes older agents refuse the journal before a scenario
// can mutate the kernel. The caller must also hold its control-plane gate.
func (m *Manager) BeginScenarioFence(id string) error {
	if _, err := uuid.Parse(id); err != nil {
		return errors.New("invalid scenario id")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return ErrClosed
	}
	if m.state.Degraded {
		return ErrDegraded
	}
	if m.state.Active != nil || m.state.StepRecovery != nil || (m.state.ScenarioFence != "" && m.state.ScenarioFence != id) {
		return ErrConflict
	}
	before := m.state.ScenarioFence
	version := m.state.SchemaVersion
	m.state.ScenarioFence = id
	m.state.SchemaVersion = 4
	if err := m.journal.Save(m.state); err != nil {
		m.state.ScenarioFence = before
		m.state.SchemaVersion = version
		return err
	}
	return nil
}

// EndScenarioFence is idempotent and persists version 4 even when the fence
// was already empty, resolving a prior write whose sync outcome was unknown.
func (m *Manager) EndScenarioFence(id string) error {
	if _, err := uuid.Parse(id); err != nil {
		return errors.New("invalid scenario id")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return ErrClosed
	}
	if m.state.ScenarioFence != "" && m.state.ScenarioFence != id {
		return ErrConflict
	}
	if m.state.Active != nil || m.state.StepRecovery != nil || (m.state.Degraded && !m.state.standaloneEgressDrift()) {
		return ErrDegraded
	}
	before := m.state.ScenarioFence
	version := m.state.SchemaVersion
	m.state.ScenarioFence = ""
	m.state.SchemaVersion = 4
	if err := m.journal.Save(m.state); err != nil {
		m.state.ScenarioFence = before
		m.state.SchemaVersion = version
		return err
	}
	return nil
}
func (m *Manager) ScenarioFence() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.state.ScenarioFence
}
func (m *Manager) Summary() (uint64, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.state.Revision, m.state.Degraded
}
func (m *Manager) Target(ctx context.Context, target string) (TargetState, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return TargetState{}, ErrClosed
	}
	proofCtx, err := m.withSharedLegacyEgress(ctx, target)
	if err != nil {
		return TargetState{}, err
	}
	ctx = proofCtx
	s, err := m.backend.Inspect(ctx, target)
	if err != nil {
		return TargetState{}, err
	}
	out := TargetState{Target: target, Revision: m.state.Revision, ObservedQdisc: s.QdiscKind, Degraded: m.state.Degraded}
	baseline := s.Fingerprint
	if owned, ok := m.state.Owned[target]; ok {
		baseline = owned.BaselineFingerprint
	}
	out.PreflightRequired = s.Physical && m.state.Verified[target] != baseline
	if owned, ok := m.state.Owned[target]; ok {
		v := cloneProfile(owned.Profile)
		out.Desired = &v
		out.InSync = s.Fingerprint == owned.Fingerprint
	} else {
		out.InSync = s.CanForget
	}
	if m.state.Active != nil && m.state.Active.Before.Target == target && m.state.Active.Status == "pending" {
		out.Pending = true
		out.InSync = s.Fingerprint == m.state.Active.AppliedFingerprint
	}
	return out, nil
}
func (m *Manager) Plan(ctx context.Context, user, target string, revision uint64, p domain.Profile) (Plan, error) {
	return m.plan(ctx, user, target, revision, p, false, false)
}
func (m *Manager) PlanDisable(ctx context.Context, user, target string, revision uint64) (Plan, error) {
	return m.plan(ctx, user, target, revision, domain.Profile{}, true, false)
}
func (m *Manager) PlanPreflight(ctx context.Context, user, target string, revision uint64) (Plan, error) {
	limit := 1000
	if m.limits.MaxLimitPackets < limit {
		limit = m.limits.MaxLimitPackets
	}
	return m.plan(ctx, user, target, revision, domain.Profile{LimitPackets: limit}, false, true)
}
func (m *Manager) plan(ctx context.Context, user, target string, revision uint64, p domain.Profile, disable, preflight bool) (Plan, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return Plan{}, ErrClosed
	}
	if m.state.Degraded {
		return Plan{}, ErrDegraded
	}
	if m.state.Active != nil || m.state.StepRecovery != nil || !legacyTargetCompatible(m.state.StepOwners, target) || revision != m.state.Revision {
		return Plan{}, ErrConflict
	}
	if err := m.verifyOwnedStepsLocked(ctx); err != nil {
		return Plan{}, err
	}
	proofCtx, proofErr := m.withSharedLegacyEgress(ctx, target)
	if proofErr != nil {
		return Plan{}, proofErr
	}
	ctx = proofCtx
	if user == "" || target == "" {
		return Plan{}, errors.New("user and target are required")
	}
	if !disable {
		if err := p.Validate(m.limits); err != nil {
			return Plan{}, err
		}
	}
	s, err := m.backend.Inspect(ctx, target)
	if err != nil {
		return Plan{}, err
	}
	if s.Target != target || s.Fingerprint == "" {
		return Plan{}, errors.New("invalid observed state")
	}
	if s.Protected {
		return Plan{}, fmt.Errorf("%w: %v", ErrProtected, s.Reasons)
	}
	if owned, ok := m.state.Owned[target]; ok {
		if s.Fingerprint != owned.Fingerprint {
			m.state.Degraded = true
			m.state.DegradedReason = "confirmed target changed externally"
			if err = m.journal.Save(m.state); err != nil {
				return Plan{}, fmt.Errorf("persist external conflict: %w", err)
			}
			return Plan{}, ErrDegraded
		}
		v := cloneProfile(owned.Profile)
		s.Profile = &v
		s.OwnershipSeed = owned.OwnershipSeed
		s.BaselineFingerprint = owned.BaselineFingerprint
		s.Tree = owned.Tree
	}
	if disable && s.Profile == nil {
		return Plan{}, errors.New("no owned profile to disable")
	}
	if preflight && (!s.Physical || s.Profile != nil) {
		return Plan{}, errors.New("preflight requires an unmodified physical interface")
	}
	baseline := s.Fingerprint
	if s.Profile != nil {
		baseline = s.BaselineFingerprint
	}
	if s.Physical && !disable && !preflight && m.state.Verified[target] != baseline {
		return Plan{}, ErrPreflight
	}
	if err = m.backend.Validate(ctx, s, p, disable); err != nil {
		return Plan{}, err
	}
	now := m.clock()
	for id, plan := range m.plans {
		if !now.Before(plan.ExpiresAt) {
			delete(m.plans, id)
		}
	}
	if len(m.plans) >= 256 {
		return Plan{}, errors.New("plan capacity reached")
	}
	plan := Plan{ID: uuid.NewString(), User: user, Revision: revision, Before: cloneSnapshot(s), Desired: cloneProfile(p), Disable: disable, Preflight: preflight, ExpiresAt: now.Add(m.planTTL)}
	m.plans[plan.ID] = plan
	return clonePlan(plan), nil
}

func (m *Manager) Apply(ctx context.Context, user, planID, key string) (Operation, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return Operation{}, ErrClosed
	}
	if key == "" || len(key) > 128 {
		return Operation{}, errors.New("idempotency key is required")
	}
	for _, op := range m.state.Operations {
		if op.User == user && op.IdempotencyKey == key {
			if op.PlanID != planID {
				return Operation{}, ErrConflict
			}
			return cloneOperation(op), nil
		}
	}
	if m.state.Degraded {
		return Operation{}, ErrDegraded
	}
	if m.state.Active != nil || m.state.StepRecovery != nil {
		return Operation{}, ErrConflict
	}
	p, ok := m.plans[planID]
	if !ok || p.User != user {
		return Operation{}, ErrConflict
	}
	if !legacyTargetCompatible(m.state.StepOwners, p.Before.Target) {
		return Operation{}, ErrConflict
	}
	if err := m.verifyOwnedStepsLocked(ctx); err != nil {
		return Operation{}, err
	}
	proofCtx, proofErr := m.withSharedLegacyEgress(ctx, p.Before.Target)
	if proofErr != nil {
		return Operation{}, proofErr
	}
	ctx = proofCtx
	if !m.clock().Before(p.ExpiresAt) {
		delete(m.plans, planID)
		return Operation{}, ErrExpired
	}
	if p.Revision != m.state.Revision {
		return Operation{}, ErrConflict
	}
	current, err := m.backend.Inspect(ctx, p.Before.Target)
	if err != nil {
		return Operation{}, err
	}
	if current.Protected {
		return Operation{}, ErrProtected
	}
	if current.Target != p.Before.Target || current.Fingerprint != p.Before.Fingerprint || current.Physical != p.Before.Physical {
		return Operation{}, ErrConflict
	}
	// Ownership is journal-backed, not inferred from an observed qdisc handle.
	// Reuse the plan's owned profile only after the fresh fingerprint matched.
	checked := cloneSnapshot(p.Before)
	if err = m.backend.Validate(ctx, checked, p.Desired, p.Disable); err != nil {
		return Operation{}, err
	}
	if len(m.state.Operations) >= 1024 {
		return Operation{}, errors.New("operation journal capacity reached")
	}
	var tokenBytes [8]byte
	if _, err = rand.Read(tokenBytes[:]); err != nil {
		return Operation{}, fmt.Errorf("generate ownership seed: %w", err)
	}
	seed := binary.BigEndian.Uint64(tokenBytes[:])
	if seed == 0 {
		return Operation{}, errors.New("invalid ownership seed")
	}
	op := Operation{ID: uuid.NewString(), PlanID: p.ID, User: user, IdempotencyKey: key, OwnershipSeed: seed, Before: cloneSnapshot(p.Before), Desired: cloneProfile(p.Desired), Disable: p.Disable, Preflight: p.Preflight, Status: "prepared", Deadline: m.clock().Add(m.confirmTTL), Effects: []string{"queue_may_be_dropped", "counters_may_reset"}}
	m.state.Active = &op
	m.state.Operations[op.ID] = op
	if err = m.journal.Save(m.state); err != nil {
		m.state.Active = nil
		delete(m.state.Operations, op.ID)
		return Operation{}, fmt.Errorf("persist recovery record: %w", err)
	}
	delete(m.plans, planID)
	applyCtx, cancel := context.WithDeadline(ctx, op.Deadline)
	defer cancel()
	if err = m.backend.Apply(applyCtx, p.Before, p.Desired, op.OwnershipSeed, p.Disable); err != nil {
		rollbackErr := m.rollbackLocked(context.Background(), "apply_failed")
		if rollbackErr != nil {
			return m.state.Operations[op.ID], fmt.Errorf("apply failed: %v; rollback failed: %w", err, rollbackErr)
		}
		return m.state.Operations[op.ID], fmt.Errorf("apply failed: %w", err)
	}
	op.AppliedFingerprint, err = m.backend.Verify(applyCtx, p.Before, p.Desired, op.OwnershipSeed, p.Disable)
	if err != nil || op.AppliedFingerprint == "" {
		if err == nil {
			err = errors.New("verified fingerprint missing")
		}
		rollbackErr := m.rollbackLocked(context.Background(), "verification_failed")
		if rollbackErr != nil {
			return cloneOperation(m.state.Operations[op.ID]), fmt.Errorf("verify failed: %v; rollback failed: %w", err, rollbackErr)
		}
		return cloneOperation(m.state.Operations[op.ID]), fmt.Errorf("verify failed: %w", err)
	}
	if !m.clock().Before(op.Deadline) {
		if err = m.rollbackLocked(context.Background(), "expired"); err != nil {
			return cloneOperation(m.state.Operations[op.ID]), err
		}
		return cloneOperation(m.state.Operations[op.ID]), ErrExpired
	}
	if err := m.verifyOwnedStepsLocked(context.Background()); err != nil {
		return cloneOperation(op), err
	}
	op.Status = "pending"
	m.state.Active = &op
	m.state.Operations[op.ID] = op
	if err = m.journal.Save(m.state); err != nil {
		rollbackErr := m.rollbackLocked(context.Background(), "journal_failed")
		if rollbackErr != nil {
			return m.state.Operations[op.ID], fmt.Errorf("persist pending: %v; rollback failed: %w", err, rollbackErr)
		}
		return m.state.Operations[op.ID], fmt.Errorf("persist pending: %w", err)
	}
	if op.Preflight {
		if err = m.rollbackLocked(context.Background(), "preflight"); err != nil {
			return cloneOperation(m.state.Operations[op.ID]), err
		}
		m.state.Verified[op.Before.Target] = op.Before.Fingerprint
		rolledBack := m.state.Operations[op.ID]
		verified := rolledBack
		verified.Status = "verified"
		m.state.Operations[op.ID] = verified
		if err = m.journal.Save(m.state); err != nil {
			delete(m.state.Verified, op.Before.Target)
			m.state.Operations[op.ID] = rolledBack
			return cloneOperation(rolledBack), fmt.Errorf("persist preflight result: %w", err)
		}
		return cloneOperation(verified), nil
	}
	delay := time.Until(op.Deadline)
	if delay < 0 {
		delay = 0
	}
	m.timer = time.AfterFunc(delay, func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.state.Active != nil && m.state.Active.ID == op.ID {
			if err := m.rollbackLocked(context.Background(), "expired"); err != nil {
				log.Printf("automatic rollback failed: %v", err)
			}
		}
	})
	return cloneOperation(op), nil
}
func (m *Manager) Confirm(user, id string) (Operation, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return Operation{}, ErrClosed
	}
	op := m.state.Active
	if op == nil || op.ID != id || op.User != user || op.Status != "pending" {
		return Operation{}, ErrConflict
	}
	if !m.clock().Before(op.Deadline) {
		err := m.rollbackLocked(context.Background(), "expired")
		if err != nil {
			return m.state.Operations[id], err
		}
		return m.state.Operations[id], ErrExpired
	}
	if err := m.verifyOwnedStepsLocked(context.Background()); err != nil {
		return cloneOperation(*op), err
	}
	proofCtx, proofErr := m.withSharedLegacyEgress(context.Background(), op.Before.Target)
	if proofErr != nil {
		return Operation{}, proofErr
	}
	current, err := m.backend.Inspect(proofCtx, op.Before.Target)
	if err != nil {
		return Operation{}, err
	}
	if current.Protected {
		return Operation{}, ErrProtected
	}
	fingerprint, verifyErr := m.backend.Verify(proofCtx, op.Before, op.Desired, op.OwnershipSeed, op.Disable)
	if current.Target != op.Before.Target {
		verifyErr = ErrConflict
	}
	if fingerprint != op.AppliedFingerprint {
		verifyErr = ErrConflict
	}
	if verifyErr != nil {
		if m.timer != nil {
			m.timer.Stop()
		}
		m.state.Degraded = true
		m.state.DegradedReason = "pending target changed externally"
		op.Status = "degraded"
		op.Error = fmt.Sprintf("observed state could not be verified: %v", verifyErr)
		m.state.Operations[id] = *op
		if err = m.journal.Save(m.state); err != nil {
			return cloneOperation(*op), fmt.Errorf("persist degraded state: %w", err)
		}
		return cloneOperation(*op), ErrDegraded
	}
	old := *op
	previous, hadPrevious := m.state.Owned[op.Before.Target]
	var previousShared *StepTransaction
	if op.Disable {
		for _, owner := range m.state.StepOwners {
			if owner.Target != op.Before.Target || !owner.SharedLegacy {
				continue
			}
			backend, ok := m.stepBackend.(StepSharedLegacyBackend)
			if !ok {
				return Operation{}, errors.New("shared legacy verifier unavailable")
			}
			legacyCtx, e := m.withLegacyStepProof(context.Background())
			if e != nil {
				return Operation{}, e
			}
			rebound, e := backend.RebindSharedIngress(legacyCtx, cloneSteps(owner))
			if e != nil {
				return Operation{}, e
			}
			if err := validateOwnedSteps(&rebound); err != nil || rebound.ID != owner.ID || rebound.Target != owner.Target || rebound.User != owner.User || rebound.Kind != owner.Kind || rebound.PlanID != owner.PlanID || rebound.IdempotencyKey != owner.IdempotencyKey || !rebound.Deadline.Equal(owner.Deadline) || !reflect.DeepEqual(rebound.Desired, owner.Desired) || rebound.SharedLegacy {
				return Operation{}, ErrConflict
			}
			copy := cloneSteps(owner)
			previousShared = &copy
			m.state.StepOwners[owner.ID] = cloneSteps(rebound)
			m.state.StepOperations[owner.ID] = cloneSteps(rebound)
		}
	}
	if op.Disable {
		delete(m.state.Owned, op.Before.Target)
	} else {
		baseline := op.Before.Fingerprint
		if hadPrevious {
			baseline = previous.BaselineFingerprint
		}
		owner := Owned{Tree: op.Before.Tree, Fingerprint: op.AppliedFingerprint, Profile: cloneProfile(op.Desired), OwnershipSeed: op.OwnershipSeed, BaselineFingerprint: baseline}
		if verifier, ok := m.backend.(rebootVerifier); ok && op.Before.Physical && op.Before.Tree.Kind != "" {
			owner.BaselineBootID = verifier.CurrentBootID()
		}
		m.state.Owned[op.Before.Target] = owner
	}
	op.Status = "confirmed"
	m.state.Operations[id] = *op
	m.state.Active = nil
	m.state.Revision++
	if err = m.journal.Save(m.state); err != nil {
		m.state.Revision--
		if hadPrevious {
			m.state.Owned[op.Before.Target] = previous
		} else {
			delete(m.state.Owned, op.Before.Target)
		}
		m.state.Active = &old
		m.state.Operations[id] = old
		if previousShared != nil {
			m.state.StepOwners[previousShared.ID] = cloneSteps(*previousShared)
			m.state.StepOperations[previousShared.ID] = cloneSteps(*previousShared)
		}
		return Operation{}, err
	}
	if m.timer != nil {
		m.timer.Stop()
	}
	return cloneOperation(*op), nil
}
func (m *Manager) Rollback(ctx context.Context, user, id string) (Operation, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return Operation{}, ErrClosed
	}
	if m.state.Active == nil || m.state.Active.ID != id || m.state.Active.User != user {
		return Operation{}, ErrConflict
	}
	err := m.rollbackLocked(ctx, "cancelled")
	return cloneOperation(m.state.Operations[id]), err
}
func (m *Manager) Operation(user, id string) (Operation, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	op, ok := m.state.Operations[id]
	if !ok || op.User != user {
		return Operation{}, ErrConflict
	}
	return cloneOperation(op), nil
}
func (m *Manager) History() []Operation {
	m.mu.Lock()
	defer m.mu.Unlock()
	items := make([]Operation, 0, len(m.state.Operations))
	for _, v := range m.state.Operations {
		items = append(items, cloneOperation(v))
	}
	sort.Slice(items, func(i, j int) bool { return items[i].Deadline.After(items[j].Deadline) })
	if len(items) > 100 {
		items = items[:100]
	}
	return items
}

func (m *Manager) Active(user string) *Operation {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.state.Active == nil || m.state.Active.User != user {
		return nil
	}
	v := cloneOperation(*m.state.Active)
	return &v
}

// Shutdown restores an unconfirmed change before the Agent exits.
func (m *Manager) Shutdown(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.closed = true
	if m.state.Degraded {
		return ErrDegraded
	}
	if m.state.StepRecovery != nil {
		return m.rollbackStepLocked(ctx)
	}
	return m.rollbackLocked(ctx, "shutdown")
}

// RecoverLocal retries restoration only after the backend re-verifies ownership.
// Degraded state is cleared only if every confirmed owned target still matches.
func (m *Manager) RecoverLocal(ctx context.Context) (*Operation, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil, ErrClosed
	}
	if m.state.StepRecovery != nil {
		tx := cloneSteps(*m.state.StepRecovery)
		if tx.Status != "rolled_back" {
			if err := m.verifyLegacyOwnedLocked(ctx); err != nil {
				return nil, err
			}
			if err := m.validateStepUpdate(tx); err != nil {
				return nil, m.failOwnedStepsLocked(ctx, "owned update recovery is invalid", err)
			}
			if m.stepBackend == nil {
				return nil, errors.New("step recovery backend required")
			}
			recoveryCtx, err := m.stepOwnershipContextExcept(ctx, tx.UpdateOf)
			if err != nil {
				return nil, m.failOwnedStepsLocked(ctx, "confirmed step references changed", err)
			}
			if err := RollbackSteps(recoveryCtx, m.stepBackend, managerStepJournal{m}, &tx); err != nil {
				return nil, err
			}
		}
		previous := m.state.StepRecovery
		m.state.StepRecovery = nil
		m.state.Revision++
		if err := m.journal.Save(m.state); err != nil {
			m.state.StepRecovery = previous
			m.state.Revision--
			return nil, err
		}
	}
	var id string
	if m.state.Active != nil {
		id = m.state.Active.ID
		if err := m.rollbackLocked(ctx, "local_recovery"); err != nil {
			op := cloneOperation(m.state.Operations[id])
			return &op, err
		}
	}
	if m.state.Degraded {
		proofCtx, e := m.withLegacyStepProof(ctx)
		if e != nil {
			return nil, e
		}
		ctx = proofCtx
		for _, owned := range m.state.StepOwners {
			verifier, ok := m.stepBackend.(StepFinalVerifier)
			if !ok {
				return nil, ErrDegraded
			}
			if err := verifier.VerifyFinalSteps(ctx, cloneSteps(owned).Steps); err != nil {
				return nil, ErrDegraded
			}
		}
		for target, owned := range m.state.Owned {
			legacyCtx, e := m.withSharedLegacyEgress(ctx, target)
			if e != nil {
				return nil, e
			}
			observed, err := m.backend.Inspect(legacyCtx, target)
			if err != nil {
				return nil, err
			}
			if observed.Protected || observed.Fingerprint != owned.Fingerprint {
				return nil, ErrDegraded
			}
			fingerprint, err := m.backend.Verify(legacyCtx, observed, owned.Profile, owned.OwnershipSeed, false)
			if err != nil || fingerprint != owned.Fingerprint {
				return nil, ErrDegraded
			}
		}
		m.state.Degraded = false
		m.state.DegradedReason = ""
		if err := m.journal.Save(m.state); err != nil {
			m.state.Degraded = true
			m.state.DegradedReason = "could not persist recovery"
			return nil, err
		}
	}
	if id == "" {
		return nil, nil
	}
	op := cloneOperation(m.state.Operations[id])
	return &op, nil
}

// ForgetLocal drops stale ownership metadata only after an operator request and
// observation of an unowned, implicit baseline. It never changes the kernel.
func (m *Manager) ForgetLocal(ctx context.Context, target string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return ErrClosed
	}
	if m.state.StepRecovery != nil || len(m.state.StepOwners) != 0 {
		return ErrConflict
	}
	if !m.state.Degraded {
		return ErrConflict
	}
	previous, ok := m.state.Owned[target]
	if !ok {
		return ErrConflict
	}
	observed, err := m.backend.Inspect(ctx, target)
	if err != nil {
		return err
	}
	if observed.Protected || !observed.CanForget || previous.Tree != observed.Tree || (observed.Tree.Kind != "" && previous.BaselineFingerprint != observed.Fingerprint) {
		return ErrProtected
	}
	var oldActive *Operation
	if m.state.Active != nil {
		active := m.state.Active
		if active.Before.Target != target || !active.Disable || active.Status != "degraded" || observed.Fingerprint != active.Before.BaselineFingerprint {
			return ErrConflict
		}
		v := cloneOperation(*active)
		oldActive = &v
		active.Status = "reconciled"
		active.Error = "operator accepted observed baseline"
		m.state.Operations[active.ID] = *active
		m.state.Active = nil
	}
	delete(m.state.Owned, target)
	previousVerified, hadVerified := m.state.Verified[target]
	delete(m.state.Verified, target)
	m.state.Revision++
	if err = m.journal.Save(m.state); err != nil {
		m.state.Owned[target] = previous
		if hadVerified {
			m.state.Verified[target] = previousVerified
		}
		m.state.Revision--
		if oldActive != nil {
			m.state.Active = oldActive
			m.state.Operations[oldActive.ID] = *oldActive
		}
		return err
	}
	for other, owned := range m.state.Owned {
		state, err := m.backend.Inspect(ctx, other)
		if err != nil || state.Protected || state.Fingerprint != owned.Fingerprint {
			return ErrDegraded
		}
		fingerprint, err := m.backend.Verify(ctx, state, owned.Profile, owned.OwnershipSeed, false)
		if err != nil || fingerprint != owned.Fingerprint {
			return ErrDegraded
		}
	}
	m.state.Degraded = false
	m.state.DegradedReason = ""
	if err = m.journal.Save(m.state); err != nil {
		m.state.Degraded = true
		m.state.DegradedReason = "could not persist recovery"
		return err
	}
	return nil
}
func (m *Manager) rollbackLocked(ctx context.Context, reason string) error {
	op := m.state.Active
	if op == nil {
		return nil
	}
	if m.timer != nil {
		m.timer.Stop()
	}
	if err := m.verifyOwnedStepsLocked(ctx); err != nil {
		return err
	}
	proofCtx, proofErr := m.withSharedLegacyEgress(ctx, op.Before.Target)
	if proofErr != nil {
		return proofErr
	}
	ctx = proofCtx
	// After a restart an absent qdisc could have been removed externally; it is
	// not proof that this Agent performed the disable.
	provedApplied := op.Status == "pending" && reason != "restart"
	if err := m.backend.Rollback(ctx, op.Before, op.Desired, op.OwnershipSeed, op.Disable, provedApplied); err != nil {
		m.state.Degraded = true
		m.state.DegradedReason = "rollback failed"
		op.Status = "degraded"
		op.Error = err.Error()
		m.state.Operations[op.ID] = *op
		if saveErr := m.journal.Save(m.state); saveErr != nil {
			return fmt.Errorf("rollback: %v; persist degraded: %w", err, saveErr)
		}
		return fmt.Errorf("rollback: %w", err)
	}
	op.Status = "rolled_back"
	op.Error = reason
	m.state.Operations[op.ID] = *op
	m.state.Active = nil
	m.state.Revision++
	if err := m.journal.Save(m.state); err != nil {
		m.state.Degraded = true
		m.state.DegradedReason = "could not persist rollback"
		m.state.Active = op
		op.Status = "degraded"
		op.Error = "recovery succeeded but journal write failed"
		m.state.Operations[op.ID] = *op
		return fmt.Errorf("persist rollback: %w", err)
	}
	return nil
}

// CheckDrift observes active and confirmed settings without changing them.
func (m *Manager) CheckDrift(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return ErrClosed
	}
	if m.state.Degraded {
		return ErrDegraded
	}
	fail := func(reason string) error {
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
			m.state.Operations[m.state.Active.ID] = *m.state.Active
		}
		if m.state.StepRecovery != nil {
			m.state.StepRecovery.Status = "degraded"
			m.state.StepRecovery.Error = reason
			if m.state.StepRecovery.PlanID != "" {
				m.state.StepOperations[m.state.StepRecovery.ID] = cloneSteps(*m.state.StepRecovery)
			}
		}
		if err := m.journal.Save(m.state); err != nil {
			return fmt.Errorf("persist degraded state: %w", err)
		}
		return ErrDegraded
	}
	if len(m.state.StepOwners) > 0 || m.state.StepRecovery != nil {
		proofCtx, err := m.withLegacyStepProof(ctx)
		if err != nil {
			return fail("legacy egress reference verifier unavailable")
		}
		ctx = proofCtx
	}
	for id, owned := range m.state.StepOwners {
		if err := validateDisabledOwner(m.stepBackend, owned); err != nil {
			return fail("invalid disabled owner")
		}
		if owned.SharedLegacy {
			verifier, ok := m.stepBackend.(StepSharedLegacyBackend)
			if !ok || verifier.ValidateSharedLegacy(owned) != nil {
				return fail("invalid shared legacy owner")
			}
		}
		if m.state.StepRecovery != nil && m.state.StepRecovery.UpdateOf == id && m.state.StepRecovery.Status == "pending" {
			continue
		}
		verifier, ok := m.stepBackend.(StepFinalVerifier)
		if !ok {
			return fail("owned step verifier unavailable")
		}
		if err := verifier.VerifyFinalSteps(ctx, cloneSteps(owned).Steps); err != nil {
			return fail("confirmed step state changed")
		}
	}
	if m.state.StepRecovery != nil && m.state.StepRecovery.Status == "pending" && m.state.StepRecovery.PlanID != "" {
		verifier, ok := m.stepBackend.(StepFinalVerifier)
		if !ok {
			return fail("pending step verifier unavailable")
		}
		if err := verifier.VerifyFinalSteps(ctx, cloneSteps(*m.state.StepRecovery).Steps); err != nil {
			return fail("pending step state changed")
		}
	}
	if op := m.state.Active; op != nil && op.Status == "pending" {
		legacyCtx, e := m.withSharedLegacyEgress(ctx, op.Before.Target)
		if e != nil {
			return fail("shared ingress proof unavailable")
		}
		fp, err := m.backend.Verify(legacyCtx, op.Before, op.Desired, op.OwnershipSeed, op.Disable)
		if err != nil || fp != op.AppliedFingerprint {
			return fail("pending target could not be verified")
		}
	}
	for target, owned := range m.state.Owned {
		if m.state.Active != nil && m.state.Active.Before.Target == target {
			continue
		}
		legacyCtx, e := m.withSharedLegacyEgress(ctx, target)
		if e != nil {
			return fail("shared ingress proof unavailable")
		}
		observed, err := m.backend.Inspect(legacyCtx, target)
		if err != nil || observed.Protected || observed.Fingerprint != owned.Fingerprint {
			return fail("confirmed target changed or is unavailable")
		}
		fp, err := m.backend.Verify(legacyCtx, observed, owned.Profile, owned.OwnershipSeed, false)
		if err != nil || fp != owned.Fingerprint {
			return fail("confirmed target could not be verified")
		}
	}
	return nil
}
func matchesDesired(observed *domain.Profile, desired domain.Profile) bool {
	if observed == nil {
		return false
	}
	a, b := *observed, desired
	var ar, br int64
	var an, bn bool
	if a.RateBPS != nil {
		ar = *a.RateBPS
		an = true
	}
	if b.RateBPS != nil {
		br = *b.RateBPS
		bn = true
	}
	a.RateBPS = nil
	b.RateBPS = nil
	return a == b && an == bn && ar == br
}
func cloneProfile(p domain.Profile) domain.Profile {
	if p.RateBPS != nil {
		r := *p.RateBPS
		p.RateBPS = &r
	}
	return p
}
func cloneSnapshot(s Snapshot) Snapshot {
	s.Reasons = append([]string(nil), s.Reasons...)
	if s.Profile != nil {
		p := cloneProfile(*s.Profile)
		s.Profile = &p
	}
	return s
}
func clonePlan(p Plan) Plan {
	p.Before = cloneSnapshot(p.Before)
	p.Desired = cloneProfile(p.Desired)
	return p
}
func cloneOperation(o Operation) Operation {
	o.Before = cloneSnapshot(o.Before)
	o.Desired = cloneProfile(o.Desired)
	o.Effects = append([]string(nil), o.Effects...)
	return o
}
