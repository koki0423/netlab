//go:build linux

package topology

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"reflect"

	"netlab/internal/tc"
	"netlab/internal/transaction"
)

const ownedDisableKind = "disable_owned_direction"

// The dormant ingress IFB is retained until the complete owner is restored;
// only its verified redirect is removed. This permits crash-safe rollback
// without reconstructing an IFB whose kernel identity would have changed.
type ownedDisableSpec struct {
	OwnerID   string             `json:"owner_id"`
	Target    string             `json:"target"`
	Direction string             `json:"direction"`
	Before    []transaction.Step `json:"before"`
}

type disabledRestoreKey struct{}

// ScenarioRestoredIngress verifies the original IFB creation, link-up and
// ingress qdisc records. Only the profile and its dependent redirect proof
// can have been rebound by a scenario update.
func (b *LinkSteps) ScenarioRestoredIngress(ctx context.Context, disabled, initial transaction.StepTransaction) ([]transaction.Step, error) {
	if err := b.ValidateDisabledOwner(disabled); err != nil {
		return nil, err
	}
	if disabled.DisabledDirection != "egress" || len(initial.Steps) != 5 || !reflect.DeepEqual(disabled.Desired, initial.Desired) {
		return nil, transaction.ErrConflict
	}
	steps := disabled.Steps[:5]
	for _, i := range []int{0, 1, 3} {
		if !reflect.DeepEqual(steps[i], initial.Steps[i]) {
			return nil, transaction.ErrConflict
		}
	}
	if err := b.VerifyFinalSteps(ctx, steps); err != nil {
		return nil, err
	}
	return steps, nil
}

func (b *LinkSteps) ValidateDisabledOwner(owner transaction.StepTransaction) error {
	if owner.Kind != "duplex" || owner.DisabledDirection == "" || owner.Desired == nil || owner.SecondaryDesired == nil || len(owner.Steps) != 7 {
		return transaction.ErrConflict
	}
	spec, err := parseOwnedDisable(owner.Steps[6])
	if err != nil || spec.OwnerID != owner.ID || spec.Target != owner.Target || spec.Direction != owner.DisabledDirection || !reflect.DeepEqual(spec.Before, owner.Steps[:6]) {
		return transaction.ErrConflict
	}
	ingress, err := parseNetemStep(owner.Steps[2])
	if err != nil || !reflect.DeepEqual(ingress.Profile, *owner.Desired) {
		return transaction.ErrConflict
	}
	egress, err := parseDuplexStep(owner.Steps[5])
	if err != nil || !reflect.DeepEqual(egress.Profile, *owner.SecondaryDesired) {
		return transaction.ErrConflict
	}
	return nil
}

func (b *LinkSteps) WithDisabledRestore(ctx context.Context, tx transaction.StepTransaction) (context.Context, error) {
	if tx.Kind != "duplex" || tx.UpdateOf != "" || len(tx.Steps) != 7 {
		return nil, transaction.ErrConflict
	}
	spec, err := parseOwnedDisable(tx.Steps[6])
	if err != nil || spec.OwnerID != tx.ID || spec.Target != tx.Target || spec.Direction != tx.DisabledDirection {
		return nil, transaction.ErrConflict
	}
	// Earlier undo captures may legitimately update link baselines once the
	// duplex step is already restored. The special context is then unnecessary.
	if tx.Attempted <= 5 {
		return ctx, nil
	}
	if !reflect.DeepEqual(spec.Before, tx.Steps[:6]) {
		return nil, transaction.ErrConflict
	}
	return context.WithValue(ctx, disabledRestoreKey{}, spec), nil
}

func restoringDisabledIngress(ctx context.Context, step transaction.Step) bool {
	spec, ok := ctx.Value(disabledRestoreKey{}).(ownedDisableSpec)
	return ok && spec.Direction == "ingress" && reflect.DeepEqual(spec.Before[5], step)
}

func parseOwnedDisable(step transaction.Step) (ownedDisableSpec, error) {
	var spec ownedDisableSpec
	if step.Kind != ownedDisableKind {
		return spec, errors.New("unsupported direction disable")
	}
	dec := json.NewDecoder(bytes.NewReader(step.Data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&spec); err != nil {
		return spec, err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return spec, errors.New("trailing direction disable data")
	}
	if spec.OwnerID == "" || spec.Target == "" || (spec.Direction != "ingress" && spec.Direction != "egress") || len(spec.Before) != 6 {
		return spec, errors.New("invalid direction disable")
	}
	return spec, nil
}

func (b *LinkSteps) BuildOwnedStepDisable(ctx context.Context, owner transaction.StepTransaction, direction string) ([]transaction.Step, error) {
	if owner.Kind != "duplex" || owner.Status != "confirmed" || owner.DisabledDirection != "" || (direction != "ingress" && direction != "egress") {
		return nil, transaction.ErrConflict
	}
	if err := b.VerifyFinalSteps(ctx, owner.Steps); err != nil {
		return nil, err
	}
	data, err := json.Marshal(ownedDisableSpec{OwnerID: owner.ID, Target: owner.Target, Direction: direction, Before: owner.Steps})
	if err != nil {
		return nil, err
	}
	if len(data) > 16384 {
		return nil, errors.New("direction disable exceeds journal limit")
	}
	return []transaction.Step{{Kind: ownedDisableKind, Data: data}}, nil
}

func (b *LinkSteps) verifyDisabled(ctx context.Context, spec ownedDisableSpec) error {
	if spec.Direction == "egress" {
		return b.VerifyFinalSteps(ctx, spec.Before[:5])
	}
	duplex, err := parseDuplexStep(spec.Before[5])
	if err != nil {
		return err
	}
	redirect, err := parseRedirectStep(spec.Before[4])
	if err != nil {
		return err
	}
	if duplex.Applied == "" || !reflect.DeepEqual(duplex.Redirect, redirect) {
		return transaction.ErrConflict
	}
	fingerprint, err := tc.VerifyDuplexNetem(redirect.Ingress.Index, duplex.Profile, b.Limits, duplex.Seed, redirect.Ingress.IngressFingerprint)
	if err != nil || fingerprint != duplex.Applied {
		return transaction.ErrConflict
	}
	return b.verifyIngressChain(withVerifiedIngressRoot(ctx, redirect.Ingress.Index, fingerprint), spec.Before[:5], transaction.StepBefore)
}

func (b *LinkSteps) inspectOwnedDisable(ctx context.Context, step transaction.Step) (transaction.StepState, error) {
	spec, err := parseOwnedDisable(step)
	if err != nil {
		return transaction.StepConflict, err
	}
	if err = b.VerifyFinalSteps(ctx, spec.Before); err == nil {
		return transaction.StepBefore, nil
	}
	if ctx.Err() != nil {
		return transaction.StepConflict, ctx.Err()
	}
	if err = b.verifyDisabled(ctx, spec); err != nil {
		return transaction.StepConflict, err
	}
	return transaction.StepAfter, nil
}

func (b *LinkSteps) changeOwnedDisable(ctx context.Context, step transaction.Step, undo bool) error {
	spec, err := parseOwnedDisable(step)
	if err != nil {
		return err
	}
	state, err := b.inspectOwnedDisable(ctx, step)
	if err != nil {
		return err
	}
	if (!undo && state != transaction.StepBefore) || (undo && state != transaction.StepAfter) {
		return transaction.ErrConflict
	}
	if spec.Direction == "ingress" {
		duplex, e := parseDuplexStep(spec.Before[5])
		if e != nil {
			return e
		}
		ctx = withVerifiedIngressRoot(ctx, duplex.Redirect.Ingress.Index, duplex.Applied)
		if undo {
			err = b.applyRedirectStep(ctx, spec.Before[4])
		} else {
			err = b.undoRedirectStep(ctx, spec.Before[4])
		}
	} else {
		if undo {
			err = b.applyDuplexStep(ctx, spec.Before[5])
		} else {
			err = b.undoDuplexStep(ctx, spec.Before[5])
		}
	}
	if err != nil {
		return err
	}
	if undo {
		return b.VerifyFinalSteps(ctx, spec.Before)
	}
	return b.verifyDisabled(ctx, spec)
}
