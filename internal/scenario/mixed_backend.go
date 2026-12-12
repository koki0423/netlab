package scenario

import (
	"context"
	"errors"
	"fmt"
	"os"
	"reflect"
	"strings"

	"netlab/internal/transaction"
)

// MixedBackend coordinates the two Endpoint recovery graphs under one fence.
type MixedBackend struct {
	journal RunJournal
	egress  *EgressBackend
	ingress *IngressBackend
}

func NewMixedBackend(j RunJournal, e *EgressBackend, i *IngressBackend) (*MixedBackend, error) {
	if j == nil || e == nil || i == nil || e.manager != i.manager || e.gate != i.gate {
		return nil, errors.New("mixed backends must share manager and gate")
	}
	return &MixedBackend{journal: j, egress: e, ingress: i}, nil
}
func directionSubset(s Scenario, direction string) Scenario {
	out := s
	out.Events = nil
	for _, event := range s.Events {
		if event.EndpointDirection() == direction {
			out.Events = append(out.Events, event)
		}
	}
	return out
}
func (b *MixedBackend) ValidateDefinition(s Scenario, bindings Bindings) error {
	if s.Mode != "endpoint" {
		return errors.New("mixed backend requires endpoint mode")
	}
	egress, ingress := directionSubset(s, "egress"), directionSubset(s, "ingress")
	if len(egress.Events) == 0 || len(ingress.Events) == 0 {
		return errors.New("both endpoint directions are required")
	}
	if err := b.egress.ValidateDefinition(egress, bindings); err != nil {
		return err
	}
	return b.ingress.ValidateDefinition(ingress, bindings)
}
func (b *MixedBackend) Prepare(ctx context.Context, id, user string, s Scenario, bindings Bindings) error {
	if err := b.ValidateDefinition(s, bindings); err != nil {
		return err
	}
	if err := b.egress.Prepare(ctx, id, user, directionSubset(s, "egress"), bindings); err != nil {
		return err
	}
	er, err := b.egress.read()
	if err != nil {
		return err
	}
	shared := make(map[string]egressTarget)
	for _, target := range er.Targets {
		if target.Initial != nil {
			shared[target.Target] = target
		}
	}
	if err := b.ingress.prepare(ctx, id, user, directionSubset(s, "ingress"), bindings, shared); err != nil {
		return err
	}
	e, i := directionSubset(s, "egress"), directionSubset(s, "ingress")
	targets := map[string]bool{}
	for _, event := range i.Events {
		targets[event.Target] = true
	}
	egressTargets := map[string]bool{}
	promoted := map[string]bool{}
	for _, target := range er.Targets {
		if target.InitialIngress != nil {
			promoted[target.Target] = true
			targets[target.Target] = true
		}
	}
	legacyEvents := 0
	for _, event := range e.Events {
		if !promoted[event.Target] {
			egressTargets[event.Target] = true
			legacyEvents++
		}
	}
	legacySlots, stepSlots := b.egress.manager.OperationSlots()
	if (legacyEvents > 0 && legacySlots < legacyEvents+2*len(egressTargets)+8) || stepSlots < len(s.Events)+2*len(targets)+8 {
		return errors.New("insufficient transaction journal capacity for mixed scenario")
	}
	return nil
}
func (b *MixedBackend) run(id string) (Run, error) {
	run, err := b.journal.LoadRun()
	if err != nil {
		return Run{}, err
	}
	if run.ID != id {
		return Run{}, ErrRunConflict
	}
	return run, nil
}
func subsetIndex(events []Event, index int, direction string) int {
	n := 0
	for i := 0; i < index; i++ {
		if events[i].EndpointDirection() == direction {
			n++
		}
	}
	return n
}
func (b *MixedBackend) Apply(ctx context.Context, id string, index int, event Event) error {
	if b.egress.gate.Owner() != id {
		return ErrRunConflict
	}
	run, err := b.run(id)
	if err != nil {
		return err
	}
	if index < 0 || index >= len(run.Scenario.Events) || !reflect.DeepEqual(run.Scenario.Events[index], event) {
		return ErrRunConflict
	}
	er, err := b.egress.read()
	if err != nil {
		return err
	}
	ir, err := b.ingress.read()
	if err != nil {
		return err
	}
	if er.RunID != id || ir.RunID != id || er.User != ir.User || er.Status != "active" || ir.Status != "active" {
		return ErrRunConflict
	}
	user := ir.User
	m := b.egress.manager
	for _, target := range er.Targets {
		if target.Target == event.Target && target.InitialIngress != nil {
			return b.egress.applyFromIngress(ctx, er, target, event, fmt.Sprint(index))
		}
	}
	if duplex := m.OwnedStepKind(user, event.Target, "duplex"); duplex != nil {
		if !strings.HasPrefix(duplex.IdempotencyKey, "scenario:"+id+":") || duplex.Desired == nil || duplex.SecondaryDesired == nil || duplex.DisabledDirection != "" {
			return transaction.ErrConflict
		}
		ingress, egress := *duplex.Desired, *duplex.SecondaryDesired
		if event.EndpointDirection() == "ingress" {
			if reflect.DeepEqual(ingress, event.Profile) {
				return m.CheckDrift(ctx)
			}
			ingress = event.Profile
		} else {
			if reflect.DeepEqual(egress, event.Profile) {
				return m.CheckDrift(ctx)
			}
			egress = event.Profile
		}
		_, slots := m.OperationSlots()
		if slots <= len(ir.Targets)+1 {
			return errors.New("transaction journal capacity reserved for recovery")
		}
		plan, err := m.PlanDuplex(ctx, user, event.Target, m.Revision(), ingress, egress)
		if err != nil {
			return err
		}
		if plan.UpdateOf != duplex.ID {
			return transaction.ErrConflict
		}
		op, err := m.ApplyStepsKind(ctx, user, plan.ID, fmt.Sprintf("scenario:%s:duplex:%d", id, index), "duplex")
		if err != nil {
			return err
		}
		_, err = m.ConfirmStepsKind(ctx, user, op.ID, "duplex")
		return err
	}
	if event.EndpointDirection() == "egress" {
		if owner := m.OwnedStepKind(user, event.Target, ""); owner != nil && !owner.SharedLegacy {
			if !strings.HasPrefix(owner.IdempotencyKey, "scenario:"+id+":") {
				return transaction.ErrConflict
			}
			allowed := false
			for _, target := range er.Targets {
				if target.Target == event.Target {
					allowed = true
				}
			}
			if !allowed {
				return transaction.ErrConflict
			}
			_, slots := m.OperationSlots()
			if slots <= len(ir.Targets)+1 {
				return errors.New("transaction journal capacity reserved for recovery")
			}
			plan, err := m.PlanIngressPromotion(ctx, user, event.Target, m.Revision(), event.Profile)
			if err != nil {
				return err
			}
			if plan.UpdateOf != owner.ID {
				return transaction.ErrConflict
			}
			op, err := m.ApplyStepsKind(ctx, user, plan.ID, fmt.Sprintf("scenario:%s:promotion:%d", id, index), "")
			if err != nil {
				return err
			}
			_, err = m.ConfirmStepsKind(ctx, user, op.ID, "")
			return err
		}
		return b.egress.Apply(ctx, id, subsetIndex(run.Scenario.Events, index, "egress"), event)
	}
	allowShared := false
	for _, target := range er.Targets {
		if target.Target == event.Target {
			state, e := m.Target(ctx, event.Target)
			if e != nil {
				return e
			}
			if state.Desired != nil {
				if e = m.VerifyScenarioEgressOwnership(ctx, id, event.Target, target.BaselineFingerprint); e != nil {
					return e
				}
				allowShared = true
			}
			break
		}
	}
	return b.ingress.apply(ctx, id, subsetIndex(run.Scenario.Events, index, "ingress"), event, allowShared)
}
func (b *MixedBackend) Restore(ctx context.Context, id string, mayHaveMutated bool) error {
	if err := b.egress.gate.ReserveContext(ctx, id); err != nil {
		return err
	}
	ir, err := b.ingress.read()
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	haveIngress := err == nil && ir.RunID == id
	if !haveIngress && mayHaveMutated {
		return errors.New("missing mixed ingress reservation")
	}
	if err == nil && !haveIngress && ir.Status != "released" {
		return ErrRunConflict
	}
	if haveIngress {
		if ir.Status == "released" && ir.Retained {
			return errors.New("scenario state was retained")
		}
		if active := b.egress.manager.Active(ir.User); active != nil {
			if !strings.HasPrefix(active.IdempotencyKey, "scenario:"+id+":") {
				return transaction.ErrConflict
			}
			if _, err = b.egress.manager.Rollback(ctx, ir.User, active.ID); err != nil {
				return err
			}
		}
		// A pre-existing ingress shared by both reservations is restored
		// once, by the backend that journalled the promotion.
		er, e := b.egress.read()
		if e != nil {
			return e
		}
		if er.RunID != id || er.User != ir.User {
			return ErrRunConflict
		}
		initials := make(map[string]*transaction.StepTransaction)
		for _, target := range er.Targets {
			if target.InitialIngress != nil {
				initials[target.Target] = target.InitialIngress
			}
		}
		remaining := ir.Targets[:0]
		for _, target := range ir.Targets {
			if initial := initials[target.Target]; initial != nil {
				if !reflect.DeepEqual(initial, target.Initial) {
					return transaction.ErrConflict
				}
				continue
			}
			remaining = append(remaining, target)
		}
		ir.Targets = remaining
		if ir.Status == "active" {
			if err = b.ingress.undo(ctx, id, ir, mayHaveMutated); err != nil {
				return err
			}
		}
	}
	if err = b.egress.Restore(ctx, id, mayHaveMutated); err != nil {
		return err
	}
	if haveIngress {
		return b.ingress.verify(ctx, id, ir, mayHaveMutated)
	}
	return nil
}
func (b *MixedBackend) Release(ctx context.Context, id string, retain bool) error {
	if err := b.ingress.Release(ctx, id, retain); err != nil {
		return err
	}
	return b.egress.Release(ctx, id, retain)
}
func (b *MixedBackend) Finalize(ctx context.Context, id string) error {
	if err := b.egress.gate.ReserveContext(ctx, id); err != nil {
		return err
	}
	run, err := b.run(id)
	if err != nil {
		return err
	}
	er, ee := b.egress.read()
	ir, ie := b.ingress.read()
	if ee != nil && !errors.Is(ee, os.ErrNotExist) {
		return ee
	}
	if ie != nil && !errors.Is(ie, os.ErrNotExist) {
		return ie
	}
	if ee == nil && er.Status != "released" || ie == nil && ir.Status != "released" {
		return errors.New("mixed reservation has not been released")
	}
	if len(run.Results) > 0 && (ee != nil || ie != nil || er.RunID != id || ir.RunID != id) {
		return errors.New("mixed recovery evidence missing")
	}
	if ee == nil && er.RunID == id && er.Retained != run.CommitIntent {
		return transaction.ErrConflict
	}
	if ie == nil && ir.RunID == id && ir.Retained != run.CommitIntent {
		return transaction.ErrConflict
	}
	if err = b.egress.manager.EndScenarioFence(id); err != nil {
		return err
	}
	return b.egress.gate.Release(id)
}
