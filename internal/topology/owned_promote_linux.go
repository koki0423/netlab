//go:build linux

package topology

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"reflect"

	"github.com/vishvananda/netlink"
	"netlab/internal/domain"
	"netlab/internal/tc"
	"netlab/internal/transaction"
)

const ownedPromoteKind = "add_egress_to_owned_ingress"

type ownedPromoteSpec struct {
	OwnerID string             `json:"owner_id"`
	Target  string             `json:"target"`
	Before  []transaction.Step `json:"before"`
	Egress  transaction.Step   `json:"egress"`
}

func parseOwnedPromote(step transaction.Step) (ownedPromoteSpec, error) {
	var s ownedPromoteSpec
	if step.Kind != ownedPromoteKind {
		return s, errors.New("unsupported ingress promotion")
	}
	dec := json.NewDecoder(bytes.NewReader(step.Data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&s); err != nil {
		return s, err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return s, errors.New("trailing promotion data")
	}
	if s.OwnerID == "" || s.Target == "" || len(s.Before) != 5 {
		return s, transaction.ErrConflict
	}
	r, err := parseRedirectStep(s.Before[4])
	if err != nil {
		return s, err
	}
	e, err := parseDuplexStep(s.Egress)
	if err != nil || r.Ingress.Target != s.Target || !reflect.DeepEqual(e.Redirect, r) {
		return s, transaction.ErrConflict
	}
	return s, nil
}

func (b *LinkSteps) BuildIngressPromotion(ctx context.Context, owner transaction.StepTransaction, p domain.Profile) ([]transaction.Step, error) {
	if owner.Kind != "" || owner.Status != "confirmed" || owner.Desired == nil || len(owner.Steps) != 5 {
		return nil, transaction.ErrConflict
	}
	if err := p.Validate(b.Limits); err != nil {
		return nil, err
	}
	if err := b.VerifyFinalSteps(ctx, owner.Steps); err != nil {
		return nil, err
	}
	r, err := parseRedirectStep(owner.Steps[4])
	if err != nil {
		return nil, err
	}
	root, err := tc.DuplexRoot(r.Ingress.Index, r.Ingress.IngressFingerprint)
	if err != nil || root.Fingerprint != r.Ingress.RootFingerprint || tc.ValidateEndpointRoot(root, r.Ingress.Index) != nil {
		return nil, transaction.ErrConflict
	}
	link, err := netlink.LinkByIndex(r.Ingress.Index)
	if err != nil || link.Attrs() == nil || link.Attrs().TxQLen != 1000 {
		return nil, errors.New("transmit queue length must be 1000")
	}
	if _, err = tc.BuildNetem(r.Ingress.Index, netlink.MakeHandle(0xca01, 0), p, b.Limits); err != nil {
		return nil, err
	}
	var token [8]byte
	if _, err = rand.Read(token[:]); err != nil {
		return nil, err
	}
	seed := binary.BigEndian.Uint64(token[:])
	if seed == 0 {
		return nil, errors.New("invalid netem seed")
	}
	defaultQdisc := ""
	if r.Ingress.Physical || root.Kind == "mq" {
		defaultQdisc, err = tc.CurrentDefaultQdisc()
		if err != nil {
			return nil, err
		}
	}
	data, err := json.Marshal(duplexEgressSpec{Redirect: r, Profile: p, Seed: seed, RootKind: root.Kind, MTU: link.Attrs().MTU, DefaultQdisc: defaultQdisc})
	if err != nil {
		return nil, err
	}
	s := ownedPromoteSpec{OwnerID: owner.ID, Target: owner.Target, Before: owner.Steps, Egress: transaction.Step{Kind: duplexEgressKind, Data: data}}
	data, err = json.Marshal(s)
	if err != nil {
		return nil, err
	}
	if len(data) > 16384 {
		return nil, errors.New("ingress promotion exceeds journal limit")
	}
	return []transaction.Step{{Kind: ownedPromoteKind, Data: data}}, nil
}

func (b *LinkSteps) promotedGraph(s ownedPromoteSpec) ([]transaction.Step, error) {
	e, err := parseDuplexStep(s.Egress)
	if err != nil {
		return nil, err
	}
	fp, err := tc.VerifyDuplexNetem(e.Redirect.Ingress.Index, e.Profile, b.Limits, e.Seed, e.Redirect.Ingress.IngressFingerprint)
	if err != nil {
		return nil, err
	}
	if e.Applied != "" && e.Applied != fp {
		return nil, transaction.ErrConflict
	}
	e.Applied = fp
	data, err := json.Marshal(e)
	if err != nil {
		return nil, err
	}
	steps := append([]transaction.Step(nil), s.Before...)
	steps = append(steps, transaction.Step{Kind: duplexEgressKind, Data: data})
	return steps, nil
}

func (b *LinkSteps) inspectOwnedPromote(ctx context.Context, step transaction.Step) (transaction.StepState, error) {
	s, err := parseOwnedPromote(step)
	if err != nil {
		return transaction.StepConflict, err
	}
	if err = b.VerifyFinalSteps(ctx, s.Before); err == nil {
		return transaction.StepBefore, nil
	}
	if ctx.Err() != nil {
		return transaction.StepConflict, ctx.Err()
	}
	after, err := b.promotedGraph(s)
	if err != nil {
		return transaction.StepConflict, err
	}
	if err = b.VerifyFinalSteps(ctx, after); err != nil {
		return transaction.StepConflict, err
	}
	return transaction.StepAfter, nil
}

func (b *LinkSteps) changeOwnedPromote(ctx context.Context, step transaction.Step, undo bool) error {
	s, err := parseOwnedPromote(step)
	if err != nil {
		return err
	}
	state, err := b.inspectOwnedPromote(ctx, step)
	if err != nil {
		return err
	}
	if (!undo && state != transaction.StepBefore) || (undo && state != transaction.StepAfter) {
		return transaction.ErrConflict
	}
	if !undo {
		return b.applyDuplexStep(ctx, s.Egress)
	}
	after, err := b.promotedGraph(s)
	if err != nil {
		return err
	}
	if err = b.undoDuplexStep(ctx, after[5]); err != nil {
		return err
	}
	return b.VerifyFinalSteps(ctx, s.Before)
}

func (b *LinkSteps) captureOwnedPromote(ctx context.Context, step transaction.Step) (transaction.Step, error) {
	s, err := parseOwnedPromote(step)
	if err != nil {
		return step, err
	}
	after, err := b.promotedGraph(s)
	if err != nil {
		return step, err
	}
	if err = b.VerifyFinalSteps(ctx, after); err != nil {
		return step, err
	}
	s.Egress = after[5]
	step.Data, err = json.Marshal(s)
	return step, err
}
