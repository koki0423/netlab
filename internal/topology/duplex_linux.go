//go:build linux

package topology

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"reflect"

	"github.com/vishvananda/netlink"
	"netlab/internal/domain"
	"netlab/internal/tc"
	"netlab/internal/transaction"
)

const duplexEgressKind = "set_owned_duplex_egress"

type duplexEgressSpec struct {
	Redirect     ifbRedirectSpec `json:"redirect"`
	Profile      domain.Profile  `json:"profile"`
	Seed         uint64          `json:"seed"`
	Applied      string          `json:"applied,omitempty"`
	RootKind     string          `json:"root_kind,omitempty"`
	MTU          int             `json:"mtu,omitempty"`
	DefaultQdisc string          `json:"default_qdisc,omitempty"`
}

// BuildDuplexSteps prepares both directions as one recoverable transaction.
// Existing independent ingress or egress settings must first be restored.
func (b *LinkSteps) BuildDuplexSteps(ctx context.Context, target string, ingress, egress domain.Profile) ([]transaction.Step, error) {
	steps, _, err := b.buildIngressSteps(ctx, target, ingress, -1)
	if err != nil {
		return nil, err
	}
	step, err := NewDuplexEgressStep(steps[4], egress, b.Limits)
	if err != nil {
		return nil, err
	}
	return append(steps, step), nil
}

// PhysicalDuplexPreflight builds a zero-impairment trial tied to the exact
// planned source identity and root qdisc. The manager journals and restores it
// before applying the actual physical operation.
func (b *LinkSteps) PhysicalDuplexPreflight(ctx context.Context, target string, steps []transaction.Step) ([]transaction.Step, error) {
	if len(steps) != 6 {
		return nil, errors.New("invalid duplex plan")
	}
	planned, err := parseDuplexStep(steps[5])
	if err != nil || planned.Redirect.Ingress.Target != target || planned.Redirect.Captured || planned.Applied != "" {
		return nil, errors.New("invalid duplex plan baseline")
	}
	if !planned.Redirect.Ingress.Physical {
		return nil, nil
	}
	if b == nil || b.SeedProbe == nil {
		return nil, errors.New("netem capability probe unavailable")
	}
	if err = b.SeedProbe(ctx); err != nil {
		return nil, err
	}
	limit := 1000
	if b.Limits.MaxLimitPackets < limit {
		limit = b.Limits.MaxLimitPackets
	}
	zero := domain.Profile{LimitPackets: limit}
	trial, err := b.BuildDuplexSteps(ctx, target, zero, zero)
	if err != nil {
		return nil, err
	}
	tested, err := parseDuplexStep(trial[5])
	if err != nil || tested.Redirect.Ingress != planned.Redirect.Ingress || tested.RootKind != planned.RootKind || tested.MTU != planned.MTU || tested.DefaultQdisc != planned.DefaultQdisc {
		return nil, transaction.ErrConflict
	}
	return trial, nil
}

func NewDuplexEgressStep(redirect transaction.Step, profile domain.Profile, limits domain.Limits) (transaction.Step, error) {
	r, err := parseRedirectStep(redirect)
	if err != nil {
		return transaction.Step{}, err
	}
	link, err := netlink.LinkByIndex(r.Ingress.Index)
	if err != nil {
		return transaction.Step{}, err
	}
	if link.Attrs() == nil || link.Attrs().TxQLen != 1000 {
		return transaction.Step{}, errors.New("duplex netem requires a verified transmit queue length of 1000")
	}
	qdiscs, err := tc.EndpointQdiscs(r.Ingress.Index)
	if err != nil {
		return transaction.Step{}, err
	}
	if len(qdiscs) != 1 || qdiscs[0].Fingerprint != r.Ingress.RootFingerprint || tc.ValidateEndpointRoot(qdiscs[0], r.Ingress.Index) != nil {
		return transaction.Step{}, errors.New("duplex netem requires a verified restorable root baseline")
	}
	if err = tc.VerifyNoDeviceFilters(r.Ingress.Index); err != nil {
		return transaction.Step{}, err
	}
	if _, err = tc.BuildNetem(r.Ingress.Index, netlink.MakeHandle(0xca01, 0), profile, limits); err != nil {
		return transaction.Step{}, err
	}
	var token [8]byte
	if _, err = rand.Read(token[:]); err != nil {
		return transaction.Step{}, err
	}
	seed := binary.BigEndian.Uint64(token[:])
	if seed == 0 {
		return transaction.Step{}, errors.New("invalid duplex netem seed")
	}
	defaultQdisc := ""
	if r.Ingress.Physical || qdiscs[0].Kind == "mq" {
		defaultQdisc, err = tc.CurrentDefaultQdisc()
		if err != nil {
			return transaction.Step{}, err
		}
	}
	data, err := json.Marshal(duplexEgressSpec{Redirect: r, Profile: profile, Seed: seed, RootKind: qdiscs[0].Kind, MTU: link.Attrs().MTU, DefaultQdisc: defaultQdisc})
	return transaction.Step{Kind: duplexEgressKind, Data: data}, err
}

func parseDuplexStep(step transaction.Step) (duplexEgressSpec, error) {
	var s duplexEgressSpec
	if step.Kind != duplexEgressKind {
		return s, errors.New("unsupported duplex operation")
	}
	dec := json.NewDecoder(bytes.NewReader(step.Data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&s); err != nil {
		return s, err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return s, errors.New("trailing duplex data")
	}
	data, err := json.Marshal(s.Redirect)
	if err != nil {
		return s, err
	}
	if _, err = parseRedirectStep(transaction.Step{Kind: ifbRedirectKind, Data: data}); err != nil {
		return s, err
	}
	if s.Seed == 0 {
		return s, errors.New("invalid duplex seed")
	}
	if (s.RootKind != "" && s.RootKind != "noqueue" && s.RootKind != "fq_codel" && s.RootKind != "mq" && s.RootKind != "pfifo_fast") || s.MTU < 0 || len(s.DefaultQdisc) > 64 || (s.Redirect.Ingress.Physical && (s.RootKind == "" || s.MTU == 0 || s.DefaultQdisc == "")) {
		return s, errors.New("invalid duplex root baseline")
	}
	if s.Applied != "" {
		if len(s.Applied) != 64 {
			return s, errors.New("invalid duplex fingerprint")
		}
		if _, err = hex.DecodeString(s.Applied); err != nil {
			return s, err
		}
	}
	return s, nil
}

func (b *LinkSteps) inspectDuplexStep(ctx context.Context, step transaction.Step) (transaction.StepState, error) {
	s, err := parseDuplexStep(step)
	if err != nil {
		return transaction.StepConflict, err
	}
	if err = s.Profile.Validate(b.Limits); err != nil {
		return transaction.StepConflict, err
	}
	if !s.Redirect.Captured || s.Redirect.Ingress.IngressFingerprint == "" {
		return transaction.StepConflict, transaction.ErrConflict
	}
	link, err := netlink.LinkByIndex(s.Redirect.Ingress.Index)
	if err != nil {
		return transaction.StepConflict, err
	}
	if link.Attrs() == nil || link.Attrs().TxQLen != 1000 || (s.MTU != 0 && link.Attrs().MTU != s.MTU) {
		return transaction.StepConflict, transaction.ErrConflict
	}
	if s.DefaultQdisc != "" {
		current, e := tc.CurrentDefaultQdisc()
		if e != nil || current != s.DefaultQdisc {
			return transaction.StepConflict, transaction.ErrConflict
		}
	}
	root, err := tc.DuplexRoot(s.Redirect.Ingress.Index, s.Redirect.Ingress.IngressFingerprint)
	recovering := err != nil && transaction.InRollback(ctx) && s.RootKind == "mq" && s.Applied != ""
	if recovering {
		ctx = context.WithValue(ctx, restoringTreeKey{}, s.DefaultQdisc)
	} else if err != nil {
		return transaction.StepConflict, err
	}
	applied := root.Kind == "netem"
	if applied {
		if s.Applied == "" && !transaction.InRollback(ctx) {
			return transaction.StepConflict, nil
		}
		fingerprint, e := tc.VerifyDuplexNetem(s.Redirect.Ingress.Index, s.Profile, b.Limits, s.Seed, s.Redirect.Ingress.IngressFingerprint)
		if e != nil {
			return transaction.StepConflict, e
		}
		if s.Applied != "" && fingerprint != s.Applied {
			return transaction.StepConflict, nil
		}
		ctx = withVerifiedIngressRoot(ctx, s.Redirect.Ingress.Index, fingerprint)
	} else if !recovering && (root.Fingerprint != s.Redirect.Ingress.RootFingerprint || tc.ValidateEndpointRoot(root, s.Redirect.Ingress.Index) != nil) {
		return transaction.StepConflict, nil
	}
	data, err := json.Marshal(s.Redirect)
	if err != nil {
		return transaction.StepConflict, err
	}
	state, err := b.inspectRedirectStep(ctx, transaction.Step{Kind: ifbRedirectKind, Data: data})
	if err != nil || (state != transaction.StepAfter && !(state == transaction.StepBefore && restoringDisabledIngress(ctx, step))) {
		if err != nil {
			return transaction.StepConflict, err
		}
		return transaction.StepConflict, nil
	}
	if applied || recovering {
		return transaction.StepAfter, nil
	}
	return transaction.StepBefore, nil
}

func (b *LinkSteps) applyDuplexStep(ctx context.Context, step transaction.Step) error {
	if b == nil || b.SeedProbe == nil {
		return errors.New("netem capability probe unavailable")
	}
	if err := b.SeedProbe(ctx); err != nil {
		return err
	}
	state, err := b.inspectDuplexStep(ctx, step)
	if err != nil {
		return err
	}
	if state != transaction.StepBefore {
		return transaction.ErrConflict
	}
	s, err := parseDuplexStep(step)
	if err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	return tc.AddDuplexNetem(s.Redirect.Ingress.Index, s.Profile, b.Limits, s.Seed, s.Redirect.Ingress.RootFingerprint, s.Redirect.Ingress.IngressFingerprint)
}

func (b *LinkSteps) captureDuplexStep(ctx context.Context, step transaction.Step) (transaction.Step, error) {
	s, err := parseDuplexStep(step)
	if err != nil {
		return step, err
	}
	if s.Applied != "" {
		return step, transaction.ErrConflict
	}
	s.Applied, err = tc.VerifyDuplexNetem(s.Redirect.Ingress.Index, s.Profile, b.Limits, s.Seed, s.Redirect.Ingress.IngressFingerprint)
	if err != nil {
		return step, err
	}
	step.Data, err = json.Marshal(s)
	if err != nil {
		return step, err
	}
	state, err := b.inspectDuplexStep(ctx, step)
	if err != nil || state != transaction.StepAfter {
		if err != nil {
			return step, err
		}
		return step, transaction.ErrConflict
	}
	return step, nil
}

func (b *LinkSteps) undoDuplexStep(ctx context.Context, step transaction.Step) error {
	state, err := b.inspectDuplexStep(ctx, step)
	if err != nil {
		return err
	}
	if state != transaction.StepAfter {
		return transaction.ErrConflict
	}
	s, err := parseDuplexStep(step)
	if err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	if s.RootKind == "fq_codel" {
		if err = tc.RequireDefaultFQCodel(); err != nil {
			return err
		}
	}
	i := s.Redirect.Ingress
	if s.RootKind == "mq" || s.RootKind == "pfifo_fast" {
		return tc.RestoreDuplexTree(i.Index, s.Profile, b.Limits, s.Seed, s.Applied, i.RootFingerprint, s.RootKind, s.DefaultQdisc, i.IngressFingerprint)
	}
	if s.Applied == "" {
		s.Applied, err = tc.VerifyDuplexNetem(i.Index, s.Profile, b.Limits, s.Seed, i.IngressFingerprint)
		if err != nil {
			return err
		}
	}
	return tc.RemoveDuplexNetem(s.Redirect.Ingress.Index, s.Profile, b.Limits, s.Seed, s.Applied, s.Redirect.Ingress.RootFingerprint, s.Redirect.Ingress.IngressFingerprint)
}

func bindDuplexSteps(index int, steps []transaction.Step) ([]transaction.Step, error) {
	if steps[index].Kind != ifbRedirectKind {
		return steps, nil
	}
	r, err := parseRedirectStep(steps[index])
	if err != nil || !r.Captured {
		return nil, transaction.ErrConflict
	}
	for i := index + 1; i < len(steps); i++ {
		if steps[i].Kind != duplexEgressKind {
			continue
		}
		s, e := parseDuplexStep(steps[i])
		if e != nil {
			return nil, e
		}
		old := s.Redirect
		if old.Ingress.Target != r.Ingress.Target {
			continue
		}
		if old.Captured || old.Handle != r.Handle || !bytes.Equal(old.Cookie, r.Cookie) || old.Ingress.Target != r.Ingress.Target || old.Ingress.Index != r.Ingress.Index || old.Ingress.Physical != r.Ingress.Physical || old.Ingress.Provenance != r.Ingress.Provenance || old.Ingress.BootID != r.Ingress.BootID || old.Ingress.RootFingerprint != r.Ingress.RootFingerprint || old.Netem.Link.Alias != r.Netem.Link.Alias || old.Netem.Link.Name != r.Netem.Link.Name || old.Netem.Link.MAC != r.Netem.Link.MAC || old.Netem.Seed != r.Netem.Seed || !reflect.DeepEqual(old.Netem.Profile, r.Netem.Profile) || s.Applied != "" {
			return nil, transaction.ErrConflict
		}
		s.Redirect = r
		steps[i].Data, e = json.Marshal(s)
		if e != nil {
			return nil, e
		}
	}
	return steps, nil
}
