//go:build linux

package topology

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"reflect"

	"netlab/internal/transaction"
)

const ownedEnableKind = "enable_owned_direction"

type ownedEnableSpec struct {
	OwnerID   string             `json:"owner_id"`
	Target    string             `json:"target"`
	Direction string             `json:"direction"`
	Before    []transaction.Step `json:"before"`
}

func parseOwnedEnable(step transaction.Step) (ownedEnableSpec, error) {
	var spec ownedEnableSpec
	if step.Kind != ownedEnableKind {
		return spec, errors.New("unsupported direction enable")
	}
	dec := json.NewDecoder(bytes.NewReader(step.Data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&spec); err != nil {
		return spec, err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return spec, errors.New("trailing enable data")
	}
	if spec.OwnerID == "" || spec.Target == "" || (spec.Direction != "ingress" && spec.Direction != "egress") || len(spec.Before) != 7 {
		return spec, errors.New("invalid direction enable")
	}
	disabled, err := parseOwnedDisable(spec.Before[6])
	if err != nil || disabled.OwnerID != spec.OwnerID || disabled.Target != spec.Target || disabled.Direction != spec.Direction || !reflect.DeepEqual(disabled.Before, spec.Before[:6]) {
		return spec, transaction.ErrConflict
	}
	return spec, nil
}

func (b *LinkSteps) BuildOwnedStepEnable(ctx context.Context, owner transaction.StepTransaction, direction string) ([]transaction.Step, error) {
	if owner.Status != "confirmed" || owner.DisabledDirection != direction {
		return nil, transaction.ErrConflict
	}
	if err := b.ValidateDisabledOwner(owner); err != nil {
		return nil, err
	}
	if err := b.VerifyFinalSteps(ctx, owner.Steps); err != nil {
		return nil, err
	}
	data, err := json.Marshal(ownedEnableSpec{OwnerID: owner.ID, Target: owner.Target, Direction: direction, Before: owner.Steps})
	if err != nil {
		return nil, err
	}
	if len(data) > 16384 {
		return nil, errors.New("direction enable exceeds journal limit")
	}
	return []transaction.Step{{Kind: ownedEnableKind, Data: data}}, nil
}

func (b *LinkSteps) inspectOwnedEnable(ctx context.Context, step transaction.Step) (transaction.StepState, error) {
	spec, err := parseOwnedEnable(step)
	if err != nil {
		return transaction.StepConflict, err
	}
	if err = b.VerifyFinalSteps(ctx, spec.Before); err == nil {
		return transaction.StepBefore, nil
	}
	if ctx.Err() != nil {
		return transaction.StepConflict, ctx.Err()
	}
	if err = b.VerifyFinalSteps(ctx, spec.Before[:6]); err != nil {
		return transaction.StepConflict, err
	}
	return transaction.StepAfter, nil
}

func (b *LinkSteps) changeOwnedEnable(ctx context.Context, step transaction.Step, undo bool) error {
	spec, err := parseOwnedEnable(step)
	if err != nil {
		return err
	}
	state, err := b.inspectOwnedEnable(ctx, step)
	if err != nil {
		return err
	}
	if (!undo && state != transaction.StepBefore) || (undo && state != transaction.StepAfter) {
		return transaction.ErrConflict
	}
	return b.changeOwnedDisable(ctx, spec.Before[6], !undo)
}
