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

const bridgeNetemKind = "set_owned_bridge_port_netem"

// BuildBridgeSteps prepares a two-port bridge. A-to-B is controlled on
// B's egress; B-to-A is controlled on A's egress.
func (b *LinkSteps) BuildBridgeSteps(ctx context.Context, first, second string, firstToSecond, secondToFirst domain.Profile) ([]transaction.Step, error) {
	steps, err := b.BuildBridgePortSteps(ctx, first, second)
	if err != nil {
		return nil, err
	}
	up, err := NewBridgeActivationStep(steps[1], steps[2])
	if err != nil {
		return nil, err
	}
	aToB, err := NewBridgeNetemStep(up, second, firstToSecond, b.Limits)
	if err != nil {
		return nil, err
	}
	bToA, err := NewBridgeNetemStep(up, first, secondToFirst, b.Limits)
	if err != nil {
		return nil, err
	}
	return append(steps, up, aToB, bToA), nil
}

// PhysicalBridgePreflight prepares a trial with identical port identities and
// baselines; both directions use zero impairment and are restored before use.
func (b *LinkSteps) PhysicalBridgePreflight(ctx context.Context, first, second string, steps []transaction.Step) ([]transaction.Step, error) {
	if len(steps) != 6 {
		return nil, errors.New("invalid bridge plan")
	}
	a, err := parseBridgePortStep(steps[1])
	if err != nil || a.Target != first || a.Attached != "" {
		return nil, errors.New("invalid first bridge port baseline")
	}
	z, err := parseBridgePortStep(steps[2])
	if err != nil || z.Target != second || z.Attached != "" {
		return nil, errors.New("invalid second bridge port baseline")
	}
	if !a.Physical && !z.Physical {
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
	trial, err := b.BuildBridgeSteps(ctx, first, second, zero, zero)
	if err != nil {
		return nil, err
	}
	ta, e1 := parseBridgePortStep(trial[1])
	tz, e2 := parseBridgePortStep(trial[2])
	if e1 != nil || e2 != nil || !sameBridgeBaseline(a, ta) || !sameBridgeBaseline(z, tz) {
		return nil, transaction.ErrConflict
	}
	return trial, nil
}

func sameBridgeBaseline(a, b bridgePortSpec) bool {
	return a.Target == b.Target && a.Index == b.Index && a.Physical == b.Physical && a.Provenance == b.Provenance && a.BootID == b.BootID && a.Baseline == b.Baseline && a.RootQdisc == b.RootQdisc && a.RootKind == b.RootKind && a.RootHandle == b.RootHandle && a.RootQueues == b.RootQueues && a.DefaultQdisc == b.DefaultQdisc && a.LocalFDB == b.LocalFDB
}

type bridgeQdiscProof struct {
	Index       int            `json:"index"`
	Profile     domain.Profile `json:"profile"`
	Seed        uint64         `json:"seed"`
	Fingerprint string         `json:"fingerprint"`
}

type bridgeNetemSpec struct {
	Activation bridgeActivationSpec `json:"activation"`
	Target     string               `json:"target"`
	Profile    domain.Profile       `json:"profile"`
	Seed       uint64               `json:"seed"`
	Applied    string               `json:"applied,omitempty"`
	Prior      *bridgeQdiscProof    `json:"prior,omitempty"`
}

func NewBridgeNetemStep(activation transaction.Step, target string, profile domain.Profile, limits domain.Limits) (transaction.Step, error) {
	up, err := parseBridgeActivationStep(activation)
	if err != nil {
		return transaction.Step{}, err
	}
	if target != up.First.Target && target != up.Second.Target {
		return transaction.Step{}, errors.New("netem target is not a bridge port")
	}
	port := up.First
	if target == up.Second.Target {
		port = up.Second
	}
	link, err := netlink.LinkByIndex(port.Index)
	if err != nil {
		return transaction.Step{}, err
	}
	// Linux can silently replace a zero transmit queue length when netem is
	// installed. Until that change has its own journaled step, do not apply
	// netem to a port whose original queue length would be altered.
	if link.Attrs() == nil || link.Attrs().TxQLen != 1000 {
		return transaction.Step{}, errors.New("bridge netem requires a verified transmit queue length of 1000")
	}
	if _, err = tc.BuildNetem(1, netlink.MakeHandle(0xca01, 0), profile, limits); err != nil {
		return transaction.Step{}, err
	}
	var token [8]byte
	if _, err = rand.Read(token[:]); err != nil {
		return transaction.Step{}, err
	}
	seed := binary.BigEndian.Uint64(token[:])
	if seed == 0 {
		return transaction.Step{}, errors.New("invalid netem seed")
	}
	data, err := json.Marshal(bridgeNetemSpec{Activation: up, Target: target, Profile: profile, Seed: seed})
	return transaction.Step{Kind: bridgeNetemKind, Data: data}, err
}

func parseBridgeNetemStep(step transaction.Step) (bridgeNetemSpec, error) {
	var s bridgeNetemSpec
	if step.Kind != bridgeNetemKind {
		return s, errors.New("unsupported bridge netem step")
	}
	dec := json.NewDecoder(bytes.NewReader(step.Data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&s); err != nil {
		return s, err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return s, errors.New("trailing bridge netem data")
	}
	data, err := json.Marshal(s.Activation)
	if err != nil {
		return s, err
	}
	if _, err = parseBridgeActivationStep(transaction.Step{Kind: bridgeActivationKind, Data: data}); err != nil {
		return s, err
	}
	if s.Seed == 0 || (s.Target != s.Activation.First.Target && s.Target != s.Activation.Second.Target) {
		return s, errors.New("invalid bridge netem target or seed")
	}
	if s.Applied != "" {
		if len(s.Applied) != 64 {
			return s, errors.New("invalid bridge netem fingerprint")
		}
		if _, err = hex.DecodeString(s.Applied); err != nil {
			return s, err
		}
	}
	if s.Prior != nil {
		if s.Prior.Index <= 0 || s.Prior.Seed == 0 || len(s.Prior.Fingerprint) != 64 {
			return s, errors.New("invalid prior bridge netem")
		}
		if _, err = hex.DecodeString(s.Prior.Fingerprint); err != nil {
			return s, err
		}
		selected := s.selectedPort()
		if s.Prior.Index == selected.Index || (s.Prior.Index != s.Activation.First.Index && s.Prior.Index != s.Activation.Second.Index) {
			return s, errors.New("prior netem belongs to another target")
		}
	}
	return s, nil
}

func (s bridgeNetemSpec) selectedPort() bridgePortSpec {
	if s.Target == s.Activation.First.Target {
		return s.Activation.First
	}
	return s.Activation.Second
}

func (s bridgeNetemSpec) proofs(includeCurrent bool) map[int]bridgeQdiscProof {
	proofs := make(map[int]bridgeQdiscProof, 2)
	if s.Prior != nil {
		proofs[s.Prior.Index] = *s.Prior
	}
	if includeCurrent {
		port := s.selectedPort()
		proofs[port.Index] = bridgeQdiscProof{Index: port.Index, Profile: s.Profile, Seed: s.Seed, Fingerprint: s.Applied}
	}
	return proofs
}

func (b *LinkSteps) inspectBridgeNetem(ctx context.Context, step transaction.Step) (transaction.StepState, error) {
	s, err := parseBridgeNetemStep(step)
	if err != nil {
		return transaction.StepConflict, err
	}
	if err = s.Profile.Validate(b.Limits); err != nil {
		return transaction.StepConflict, err
	}
	if s.Prior != nil {
		if err = s.Prior.Profile.Validate(b.Limits); err != nil {
			return transaction.StepConflict, err
		}
	}
	if s.Activation.ActiveFingerprint == "" || len(s.selectedPort().RootQdisc) != 64 {
		return transaction.StepConflict, transaction.ErrConflict
	}
	port := s.selectedPort()
	qs, err := tc.ObserveQdiscs(port.Index)
	if err != nil {
		return transaction.StepConflict, err
	}
	applied := len(qs) == 1 && qs[0].Kind == "netem"
	if applied && s.Applied == "" {
		if port.RootKind != "pfifo_fast" && port.RootKind != "mq" {
			return transaction.StepConflict, nil
		}
		// New tree journals persist the seed before mutation, so a complete
		// seeded netem can be identified even if capture was interrupted.
		s.Applied, err = tc.VerifyIFBNetem(port.Index, s.Profile, b.Limits, s.Seed)
		if err != nil {
			return transaction.StepConflict, err
		}
	}
	recovering := 0
	if !applied && port.RootKind == "mq" {
		if tree, e := tc.ObserveBridgeTree(port.Index); e != nil || tree.Fingerprint != port.RootQdisc {
			if _, e = tc.BridgeTreeRestoring(port.Index, port.RootQueues, port.DefaultQdisc); e != nil {
				return transaction.StepConflict, e
			}
			recovering = port.Index
		}
	}
	if _, err = b.checkBridgeActivationRecovery(ctx, s.Activation, true, s.proofs(applied), recovering); err != nil {
		return transaction.StepConflict, err
	}
	if applied || recovering != 0 {
		return transaction.StepAfter, nil
	}
	return transaction.StepBefore, nil
}

func (b *LinkSteps) applyBridgeNetem(ctx context.Context, step transaction.Step) error {
	if b == nil || b.SeedProbe == nil {
		return errors.New("netem capability probe unavailable")
	}
	if err := b.SeedProbe(ctx); err != nil {
		return err
	}
	state, err := b.inspectBridgeNetem(ctx, step)
	if err != nil {
		return err
	}
	if state != transaction.StepBefore {
		return transaction.ErrConflict
	}
	s, err := parseBridgeNetemStep(step)
	if err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	port := s.selectedPort()
	if port.RootKind == "pfifo_fast" || port.RootKind == "mq" {
		return tc.AddBridgeTreeNetem(port.Index, s.Profile, b.Limits, s.Seed, port.RootQdisc)
	}
	return tc.AddBridgeNetem(port.Index, s.Profile, b.Limits, s.Seed, port.RootQdisc, port.RootHandle)
}

func (b *LinkSteps) captureBridgeNetem(ctx context.Context, step transaction.Step) (transaction.Step, error) {
	s, err := parseBridgeNetemStep(step)
	if err != nil {
		return step, err
	}
	if s.Applied != "" {
		return step, transaction.ErrConflict
	}
	port := s.selectedPort()
	s.Applied, err = tc.VerifyIFBNetem(port.Index, s.Profile, b.Limits, s.Seed)
	if err != nil {
		return step, err
	}
	if _, err = b.checkBridgeActivationQdiscs(ctx, s.Activation, true, s.proofs(true)); err != nil {
		return step, err
	}
	step.Data, err = json.Marshal(s)
	return step, err
}

func (b *LinkSteps) undoBridgeNetem(ctx context.Context, step transaction.Step) error {
	state, err := b.inspectBridgeNetem(ctx, step)
	if err != nil {
		return err
	}
	if state != transaction.StepAfter {
		return transaction.ErrConflict
	}
	s, err := parseBridgeNetemStep(step)
	if err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	port := s.selectedPort()
	if port.RootKind == "pfifo_fast" || port.RootKind == "mq" {
		return tc.RestoreBridgeTree(port.Index, s.Profile, b.Limits, s.Seed, s.Applied, port.RootQdisc, port.RootKind, port.DefaultQdisc, port.RootQueues)
	}
	if port.RootKind == "fq_codel" && port.RootHandle == 0 {
		if err = tc.RequireDefaultFQCodel(); err != nil {
			return err
		}
	}
	return tc.RestoreBridgeNetem(port.Index, s.Profile, b.Limits, s.Seed, s.Applied, port.RootQdisc, port.RootHandle)
}

func bindBridgeNetemSteps(index int, steps []transaction.Step) ([]transaction.Step, error) {
	switch steps[index].Kind {
	case bridgeActivationKind:
		up, err := parseBridgeActivationStep(steps[index])
		if err != nil || up.ActiveFingerprint == "" {
			return nil, transaction.ErrConflict
		}
		for i := index + 1; i < len(steps); i++ {
			if steps[i].Kind != bridgeNetemKind {
				continue
			}
			netem, e := parseBridgeNetemStep(steps[i])
			if e != nil {
				return nil, e
			}
			if netem.Activation.First.Bridge.Alias != up.First.Bridge.Alias {
				continue
			}
			if !samePortPlan(netem.Activation.First, up.First) || !samePortPlan(netem.Activation.Second, up.Second) || netem.Activation.ActiveFingerprint != "" || netem.Prior != nil || netem.Applied != "" {
				return nil, transaction.ErrConflict
			}
			netem.Activation = up
			steps[i].Data, e = json.Marshal(netem)
			if e != nil {
				return nil, e
			}
		}
	case bridgeNetemKind:
		current, err := parseBridgeNetemStep(steps[index])
		if err != nil || current.Applied == "" || current.Prior != nil {
			return steps, err
		}
		for i := index + 1; i < len(steps); i++ {
			if steps[i].Kind != bridgeNetemKind {
				continue
			}
			next, e := parseBridgeNetemStep(steps[i])
			if e != nil {
				return nil, e
			}
			if next.Activation.First.Bridge.Alias != current.Activation.First.Bridge.Alias {
				continue
			}
			if next.Target == current.Target || next.Activation != current.Activation || next.Prior != nil || next.Applied != "" {
				return nil, transaction.ErrConflict
			}
			port := current.selectedPort()
			next.Prior = &bridgeQdiscProof{Index: port.Index, Profile: current.Profile, Seed: current.Seed, Fingerprint: current.Applied}
			steps[i].Data, e = json.Marshal(next)
			if e != nil {
				return nil, e
			}
		}
	}
	return steps, nil
}

// verifyBridgeFinalSteps checks the full dependency chain and both qdiscs.
func (b *LinkSteps) verifyBridgeFinalSteps(ctx context.Context, steps []transaction.Step) error {
	create, err := parseLinkStep(steps[0])
	if err != nil {
		return err
	}
	first, err := parseBridgePortStep(steps[1])
	if err != nil {
		return err
	}
	second, err := parseBridgePortStep(steps[2])
	if err != nil {
		return err
	}
	up, err := parseBridgeActivationStep(steps[3])
	if err != nil {
		return err
	}
	a, err := parseBridgeNetemStep(steps[4])
	if err != nil {
		return err
	}
	z, err := parseBridgeNetemStep(steps[5])
	if err != nil {
		return err
	}
	if create.Kind != "bridge" || create.Fingerprint == "" || first.Bridge != create || second.Bridge != create || up.First != first || up.Second != second || up.ActiveFingerprint == "" || a.Activation != up || z.Activation != up || a.Target == z.Target || a.Applied == "" || z.Applied == "" || a.Prior != nil || z.Prior == nil {
		return transaction.ErrConflict
	}
	expectedPrior := bridgeQdiscProof{Index: a.selectedPort().Index, Profile: a.Profile, Seed: a.Seed, Fingerprint: a.Applied}
	if !reflect.DeepEqual(*z.Prior, expectedPrior) {
		return transaction.ErrConflict
	}
	state, err := b.inspectBridgeNetem(ctx, steps[5])
	if err != nil {
		return err
	}
	if state != transaction.StepAfter {
		return transaction.ErrConflict
	}
	return nil
}
