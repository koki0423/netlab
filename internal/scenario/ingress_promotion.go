package scenario

import (
	"context"
	"errors"
	"reflect"

	"github.com/google/uuid"
	"netlab/internal/transaction"
)

func (b *EgressBackend) applyFromIngress(ctx context.Context, r egressReservation, target egressTarget, event Event, suffix string) error {
	revision := b.manager.Revision()
	owner, err := b.manager.ScenarioIngressOwner(ctx, r.RunID, r.User, target.Target, *target.InitialIngress, false)
	if err != nil {
		return err
	}
	if owner.DisabledDirection != "" {
		return transaction.ErrConflict
	}
	var plan transaction.StepPlan
	switch {
	case event.EndpointDirection() == "ingress":
		if reflect.DeepEqual(*owner.Desired, event.Profile) {
			return nil
		}
		if owner.Kind == "duplex" {
			plan, err = b.manager.PlanDuplex(ctx, r.User, target.Target, revision, event.Profile, *owner.SecondaryDesired)
		} else {
			plan, err = b.manager.PlanIngress(ctx, r.User, target.Target, revision, event.Profile)
		}
	case owner.Kind == "":
		plan, err = b.manager.PlanIngressPromotion(ctx, r.User, target.Target, revision, event.Profile)
	default:
		if reflect.DeepEqual(*owner.SecondaryDesired, event.Profile) {
			return nil
		}
		plan, err = b.manager.PlanDuplex(ctx, r.User, target.Target, revision, *owner.Desired, event.Profile)
	}
	if err != nil {
		return err
	}
	return b.confirmIngressChange(ctx, r, target, plan, suffix)
}

func (b *EgressBackend) confirmIngressChange(ctx context.Context, r egressReservation, target egressTarget, plan transaction.StepPlan, suffix string) error {
	if plan.UpdateOf != target.InitialIngress.ID || plan.SharedLegacy {
		return transaction.ErrConflict
	}
	key, err := transaction.ScenarioIngressKey(r.RunID, *target.InitialIngress)
	if err != nil {
		return err
	}
	op, err := b.manager.ApplyStepsKind(ctx, r.User, plan.ID, key+suffix, plan.Kind)
	if err != nil {
		return err
	}
	_, err = b.manager.ConfirmStepsKind(ctx, r.User, op.ID, plan.Kind)
	return err
}

func (b *EgressBackend) restoreFromIngress(ctx context.Context, r egressReservation, target egressTarget, mayHaveMutated bool) error {
	initial := *target.InitialIngress
	current := func() (transaction.StepTransaction, error) {
		return b.manager.ScenarioIngressOwner(ctx, r.RunID, r.User, target.Target, initial, !mayHaveMutated)
	}
	revision := b.manager.Revision()
	owner, err := current()
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(owner.Desired, initial.Desired) {
		event := Event{Target: target.Target, Direction: "ingress", Profile: *initial.Desired}
		if err = b.applyFromIngress(ctx, r, target, event, uuid.NewString()); err != nil {
			return err
		}
		revision = b.manager.Revision()
		owner, err = current()
		if err != nil {
			return err
		}
	}
	if owner.Kind == "duplex" {
		if owner.DisabledDirection == "" {
			plan, err := b.manager.PlanDuplexDisable(ctx, r.User, target.Target, "egress", revision)
			if err != nil {
				return err
			}
			if err = b.confirmIngressChange(ctx, r, target, plan, uuid.NewString()); err != nil {
				return err
			}
		}
		if err = b.manager.FinishScenarioIngressRestore(ctx, r.RunID, r.User, target.Target, initial); err != nil {
			return err
		}
	}
	owner, err = current()
	if err != nil {
		return err
	}
	if owner.Kind != "" || !reflect.DeepEqual(owner.Desired, initial.Desired) {
		return errors.New("standalone ingress was not restored")
	}
	return nil
}
