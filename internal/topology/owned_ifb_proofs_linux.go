//go:build linux

package topology

import (
	"context"
	"errors"

	"github.com/vishvananda/netlink"
	"netlab/internal/tc"
	"netlab/internal/transaction"
)

type ownedStepProofKey struct{}

// WithOwnedSteps attaches immutable journal records for other confirmed IFBs.
// Each record is reverified immediately before it is used by a link scan.
func (b *LinkSteps) WithOwnedSteps(ctx context.Context, owners []transaction.StepTransaction) (context.Context, error) {
	if b == nil {
		return nil, errors.New("step backend unavailable")
	}
	clones, err := cloneOwnedStepProofs(owners)
	if err != nil {
		return nil, err
	}
	proofCtx := context.WithValue(ctx, ownedStepProofKey{}, clones)
	if _, err = b.verifiedOtherIFBs(proofCtx, ""); err != nil {
		return nil, err
	}
	return proofCtx, nil
}

func cloneOwnedStepProofs(owners []transaction.StepTransaction) ([]transaction.StepTransaction, error) {
	clones := make([]transaction.StepTransaction, len(owners))
	for i, owner := range owners {
		if owner.Status != "confirmed" || (owner.Kind != "" && owner.Kind != "duplex") {
			return nil, errors.New("unsupported owned step proof")
		}
		clones[i] = owner
		clones[i].Steps = append([]transaction.Step(nil), owner.Steps...)
		for j := range clones[i].Steps {
			clones[i].Steps[j].Data = append([]byte(nil), owner.Steps[j].Data...)
		}
	}
	return clones, nil
}

// verifiedOtherIFBs identifies only interfaces whose complete owned graph
// has been verified and whose filters cannot redirect to the IFB being removed.
func (b *LinkSteps) verifiedOtherIFBs(ctx context.Context, excludedName string) (map[int]bool, error) {
	owners, _ := ctx.Value(ownedStepProofKey{}).([]transaction.StepTransaction)
	allowed := make(map[int]bool, len(owners)*2)
	for _, owner := range owners {
		if owner.DisabledDirection != "" {
			if err := b.ValidateDisabledOwner(owner); err != nil {
				return nil, err
			}
		}
		if err := b.VerifyFinalSteps(ctx, owner.Steps); err != nil {
			return nil, err
		}
		if len(owner.Steps) < 5 {
			return nil, errors.New("incomplete owned IFB proof")
		}
		redirect, err := parseRedirectStep(owner.Steps[4])
		if err != nil {
			return nil, err
		}
		if redirect.Netem.Link.Name == excludedName {
			return nil, transaction.ErrConflict
		}
		ifb, err := netlink.LinkByName(redirect.Netem.Link.Name)
		if err != nil {
			return nil, err
		}
		if ifb.Attrs() == nil || ifb.Attrs().Index <= 0 || redirect.Ingress.Index == ifb.Attrs().Index || allowed[redirect.Ingress.Index] || allowed[ifb.Attrs().Index] {
			return nil, transaction.ErrConflict
		}
		if owner.DisabledDirection == "ingress" {
			err = tc.VerifyEmptyIngressFilters(redirect.Ingress.Index)
		} else {
			err = tc.VerifyOnlyOwnedIngressFilters(redirect.Ingress.Index, ifb.Attrs().Index, redirect.Handle, redirect.Cookie)
		}
		if err != nil {
			return nil, err
		}
		if err = tc.VerifyNoDeviceFilters(ifb.Attrs().Index); err != nil {
			return nil, err
		}
		allowed[redirect.Ingress.Index], allowed[ifb.Attrs().Index] = true, true
	}
	return allowed, nil
}
