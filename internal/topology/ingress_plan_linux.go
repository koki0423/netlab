//go:build linux

package topology

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"reflect"

	"github.com/vishvananda/netlink"

	"netlab/internal/domain"
	"netlab/internal/transaction"
)

// BuildIngressSteps constructs an internal plan. Physical targets are tested
// and restored by the transaction manager before the plan is applied.
func (b *LinkSteps) BuildIngressSteps(ctx context.Context, target string, p domain.Profile) ([]transaction.Step, error) {
	steps, _, err := b.buildIngressSteps(ctx, target, p, -1)
	return steps, err
}

// BuildPhysicalIngressPreflight prepares a zero-impairment apply-and-restore
// trial. It does not authorize a lasting physical NIC setting.
func (b *LinkSteps) BuildPhysicalIngressPreflight(ctx context.Context, target string) ([]transaction.Step, string, error) {
	if b == nil || b.SeedProbe == nil {
		return nil, "", errors.New("netem capability probe unavailable")
	}
	if err := b.SeedProbe(ctx); err != nil {
		return nil, "", err
	}
	limit := 1000
	if b.Limits.MaxLimitPackets < limit {
		limit = b.Limits.MaxLimitPackets
	}
	return b.buildIngressSteps(ctx, target, domain.Profile{LimitPackets: limit}, 1)
}

// PhysicalIngressPreflight checks the plan's original identity and baseline
// against a freshly prepared physical test. Virtual ingress needs no test.
func (b *LinkSteps) PhysicalIngressPreflight(ctx context.Context, target string, steps []transaction.Step) ([]transaction.Step, error) {
	if len(steps) != 5 {
		return nil, errors.New("invalid ingress plan")
	}
	i, err := parseIngressQdiscStep(steps[3])
	if err != nil || i.Target != target || i.IngressFingerprint != "" {
		return nil, errors.New("invalid ingress plan baseline")
	}
	if !i.Physical {
		return nil, nil
	}
	baseline, err := json.Marshal(i)
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256(baseline)
	trial, fingerprint, err := b.BuildPhysicalIngressPreflight(ctx, target)
	if err != nil {
		return nil, err
	}
	if fingerprint != hex.EncodeToString(digest[:]) {
		return nil, transaction.ErrConflict
	}
	return trial, nil
}

// physicalKind is -1 for either target, 0 for virtual, and 1 for physical.
func (b *LinkSteps) buildIngressSteps(ctx context.Context, target string, p domain.Profile, physicalKind int) ([]transaction.Step, string, error) {
	if b == nil || b.Guard == nil {
		return nil, "", errors.New("target guard unavailable")
	}
	ingress, err := b.NewIngressQdiscStep(ctx, target)
	if err != nil {
		return nil, "", err
	}
	i, err := parseIngressQdiscStep(ingress)
	if err != nil {
		return nil, "", err
	}
	if (physicalKind == 0 && i.Physical) || (physicalKind == 1 && !i.Physical) {
		return nil, "", errors.New("target kind does not match ingress operation")
	}
	baseline, err := json.Marshal(i)
	if err != nil {
		return nil, "", err
	}
	digest := sha256.Sum256(baseline)
	create, err := NewLinkStep("ifb")
	if err != nil {
		return nil, "", err
	}
	spec, err := parseLinkStep(create)
	if err != nil {
		return nil, "", err
	}
	if err = b.checkLinkReferences(ctx, spec, &netlink.LinkAttrs{}); err != nil {
		return nil, "", err
	}
	if err = planIFBProof(ctx, &spec); err != nil {
		return nil, "", err
	}
	create.Data, err = json.Marshal(spec)
	if err != nil {
		return nil, "", err
	}
	up, err := NewLinkUpStep(create)
	if err != nil {
		return nil, "", err
	}
	netem, err := NewIFBNetemStep(create, p, b.Limits)
	if err != nil {
		return nil, "", err
	}
	redirect, err := NewIFBRedirectStep(ingress, netem)
	if err != nil {
		return nil, "", err
	}
	return []transaction.Step{create, up, netem, ingress, redirect}, hex.EncodeToString(digest[:]), nil
}

// VerifyFinalSteps checks the complete typed ingress dependency chain, then
// observes the final redirect, IFB netem, and source qdisc together.
func (b *LinkSteps) VerifyFinalSteps(ctx context.Context, steps []transaction.Step) error {
	if len(steps) == 1 && steps[0].Kind == ownedPromoteKind {
		state, err := b.inspectOwnedPromote(ctx, steps[0])
		if err != nil {
			return err
		}
		if state != transaction.StepAfter {
			return transaction.ErrConflict
		}
		return nil
	}
	if len(steps) == 1 && steps[0].Kind == ownedEnableKind {
		state, err := b.inspectOwnedEnable(ctx, steps[0])
		if err != nil {
			return err
		}
		if state != transaction.StepAfter {
			return transaction.ErrConflict
		}
		return nil
	}
	if len(steps) == 1 && steps[0].Kind == ownedDisableKind {
		state, err := b.inspectOwnedDisable(ctx, steps[0])
		if err != nil {
			return err
		}
		if state != transaction.StepAfter {
			return transaction.ErrConflict
		}
		return nil
	}
	if len(steps) == 7 && steps[6].Kind == ownedDisableKind {
		spec, err := parseOwnedDisable(steps[6])
		if err != nil || !reflect.DeepEqual(spec.Before, steps[:6]) {
			return transaction.ErrConflict
		}
		return b.VerifyFinalSteps(ctx, steps[6:])
	}
	if len(steps) == 1 && steps[0].Kind == ownedUpdateKind {
		state, err := b.inspectOwnedUpdate(ctx, steps[0])
		if err != nil {
			return err
		}
		if state != transaction.StepAfter {
			return transaction.ErrConflict
		}
		return nil
	}
	if len(steps) == 6 && steps[0].Kind == createLinkKind && steps[1].Kind == linkUpKind && steps[2].Kind == ifbNetemKind && steps[3].Kind == ingressQdiscKind && steps[4].Kind == ifbRedirectKind && steps[5].Kind == duplexEgressKind {
		duplex, err := parseDuplexStep(steps[5])
		if err != nil {
			return err
		}
		redirect, err := parseRedirectStep(steps[4])
		if err != nil {
			return err
		}
		if duplex.Applied == "" || !reflect.DeepEqual(duplex.Redirect, redirect) {
			return transaction.ErrConflict
		}
		state, err := b.inspectDuplexStep(ctx, steps[5])
		if err != nil || state != transaction.StepAfter {
			if err != nil {
				return err
			}
			return transaction.ErrConflict
		}
		verified := withVerifiedIngressRoot(ctx, duplex.Redirect.Ingress.Index, duplex.Applied)
		return b.VerifyFinalSteps(verified, steps[:5])
	}
	if len(steps) == 6 && steps[0].Kind == createLinkKind && steps[1].Kind == bridgePortKind && steps[2].Kind == bridgePortKind && steps[3].Kind == bridgeActivationKind && steps[4].Kind == bridgeNetemKind && steps[5].Kind == bridgeNetemKind {
		return b.verifyBridgeFinalSteps(ctx, steps)
	}
	return b.verifyIngressChain(ctx, steps, transaction.StepAfter)
}

func (b *LinkSteps) verifyIngressChain(ctx context.Context, steps []transaction.Step, expected transaction.StepState) error {
	if len(steps) != 5 || steps[0].Kind != createLinkKind || steps[1].Kind != linkUpKind || steps[2].Kind != ifbNetemKind || steps[3].Kind != ingressQdiscKind || steps[4].Kind != ifbRedirectKind {
		return errors.New("unsupported step transaction")
	}
	create, err := parseLinkStep(steps[0])
	if err != nil {
		return err
	}
	up, err := parseUpStep(steps[1])
	if err != nil {
		return err
	}
	netem, err := parseNetemStep(steps[2])
	if err != nil {
		return err
	}
	ingress, err := parseIngressQdiscStep(steps[3])
	if err != nil {
		return err
	}
	redirect, err := parseRedirectStep(steps[4])
	if err != nil {
		return err
	}
	if create.Fingerprint == "" || up.Link != create || netem.Link != create || netem.UpFingerprint != up.UpFingerprint || netem.ActiveLinkFingerprint != up.ActiveLinkFingerprint || netem.BaselineQdiscFingerprint != up.BaselineQdiscFingerprint || netem.AppliedQdiscFingerprint == "" || ingress.IngressFingerprint == "" || !reflect.DeepEqual(redirect.Netem, netem) || redirect.Ingress != ingress || !redirect.Captured {
		return transaction.ErrConflict
	}
	state, err := b.inspectRedirectStep(ctx, steps[4])
	if err != nil {
		return err
	}
	if state != expected {
		return transaction.ErrConflict
	}
	return nil
}
