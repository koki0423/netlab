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

const ownedUpdateKind = "change_owned_direction"

type ownedUpdateSpec struct {
	OwnerID   string             `json:"owner_id"`
	Kind      string             `json:"kind"`
	Target    string             `json:"target"`
	Direction string             `json:"direction"`
	Before    []transaction.Step `json:"before"`
	After     domain.Profile     `json:"after"`
	Seed      uint64             `json:"seed"`
	Applied   string             `json:"applied,omitempty"`
}

// BuildOwnedStepUpdate prepares one direction only; its complete before graph
// and new seed are journalled before a qdisc can be changed.
func (b *LinkSteps) BuildOwnedStepUpdate(ctx context.Context, owner transaction.StepTransaction, direction string, p domain.Profile) ([]transaction.Step, error) {
	validDirection := (owner.Kind == "" && direction == "ingress") || (owner.Kind == "duplex" && (direction == "ingress" || direction == "egress")) || (owner.Kind == "bridge" && (direction == "a_to_b" || direction == "b_to_a"))
	if owner.Status != "confirmed" || owner.ID == "" || owner.Target == "" || !validDirection || owner.DisabledDirection == direction {
		return nil, errors.New("unsupported owned direction update")
	}
	if err := p.Validate(b.Limits); err != nil {
		return nil, err
	}
	if err := b.VerifyFinalSteps(ctx, owner.Steps); err != nil {
		return nil, err
	}
	var token [8]byte
	if _, err := rand.Read(token[:]); err != nil {
		return nil, err
	}
	seed := binary.BigEndian.Uint64(token[:])
	if seed == 0 {
		return nil, errors.New("invalid update seed")
	}
	spec := ownedUpdateSpec{OwnerID: owner.ID, Kind: owner.Kind, Target: owner.Target, Direction: direction, Before: owner.Steps, After: p, Seed: seed}
	data, err := json.Marshal(spec)
	if err != nil {
		return nil, err
	}
	if len(data) > 16384 {
		return nil, errors.New("owned direction update exceeds journal limit")
	}
	return []transaction.Step{{Kind: ownedUpdateKind, Data: data}}, nil
}

func parseOwnedUpdate(step transaction.Step) (ownedUpdateSpec, error) {
	var spec ownedUpdateSpec
	if step.Kind != ownedUpdateKind {
		return spec, errors.New("unsupported update step")
	}
	dec := json.NewDecoder(bytes.NewReader(step.Data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&spec); err != nil {
		return spec, err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return spec, errors.New("trailing update data")
	}
	validDirection := (spec.Kind == "" && spec.Direction == "ingress" && len(spec.Before) == 5) || (spec.Kind == "duplex" && (spec.Direction == "ingress" || spec.Direction == "egress") && (len(spec.Before) == 6 || len(spec.Before) == 7)) || (spec.Kind == "bridge" && (spec.Direction == "a_to_b" || spec.Direction == "b_to_a") && len(spec.Before) == 6)
	if spec.OwnerID == "" || spec.Target == "" || spec.Seed == 0 || !validDirection {
		return spec, errors.New("invalid owned direction update")
	}
	if spec.Applied != "" {
		if len(spec.Applied) != 64 {
			return spec, errors.New("invalid updated fingerprint")
		}
		if _, err := hex.DecodeString(spec.Applied); err != nil {
			return spec, err
		}
	}
	return spec, nil
}

func (b *LinkSteps) updatedGraph(spec ownedUpdateSpec, fingerprint string) ([]transaction.Step, error) {
	steps, err := b.updatedGraphCore(spec, fingerprint)
	if err != nil {
		return nil, err
	}
	if spec.Kind == "duplex" && len(steps) == 7 {
		disabled, e := parseOwnedDisable(steps[6])
		if e != nil || disabled.Direction == spec.Direction || disabled.OwnerID != spec.OwnerID || disabled.Target != spec.Target || !reflect.DeepEqual(disabled.Before, spec.Before[:6]) {
			return nil, transaction.ErrConflict
		}
		disabled.Before = append([]transaction.Step(nil), steps[:6]...)
		steps[6].Data, e = json.Marshal(disabled)
		if e != nil {
			return nil, e
		}
	}
	return steps, nil
}

func (b *LinkSteps) updatedGraphCore(spec ownedUpdateSpec, fingerprint string) ([]transaction.Step, error) {
	steps := append([]transaction.Step(nil), spec.Before...)
	for i := range steps {
		steps[i].Data = append([]byte(nil), steps[i].Data...)
	}
	if spec.Kind == "bridge" {
		index := 4
		if spec.Direction == "b_to_a" {
			index = 5
		}
		netem, err := parseBridgeNetemStep(steps[index])
		if err != nil {
			return nil, err
		}
		netem.Profile, netem.Seed, netem.Applied = spec.After, spec.Seed, fingerprint
		steps[index].Data, err = json.Marshal(netem)
		if err != nil {
			return nil, err
		}
		if index == 4 {
			second, e := parseBridgeNetemStep(steps[5])
			if e != nil {
				return nil, e
			}
			port := netem.selectedPort()
			second.Prior = &bridgeQdiscProof{Index: port.Index, Profile: netem.Profile, Seed: netem.Seed, Fingerprint: netem.Applied}
			steps[5].Data, e = json.Marshal(second)
			if e != nil {
				return nil, e
			}
		}
		return steps, nil
	}
	if spec.Direction == "ingress" {
		netem, err := parseNetemStep(steps[2])
		if err != nil {
			return nil, err
		}
		netem.Profile, netem.Seed, netem.AppliedQdiscFingerprint = spec.After, spec.Seed, fingerprint
		steps[2].Data, err = json.Marshal(netem)
		if err != nil {
			return nil, err
		}
		redirect, err := parseRedirectStep(steps[4])
		if err != nil {
			return nil, err
		}
		redirect.Netem = netem
		steps[4].Data, err = json.Marshal(redirect)
		if err != nil {
			return nil, err
		}
		if spec.Kind == "duplex" {
			duplex, e := parseDuplexStep(steps[5])
			if e != nil {
				return nil, e
			}
			duplex.Redirect = redirect
			steps[5].Data, e = json.Marshal(duplex)
			if e != nil {
				return nil, e
			}
		}
		return steps, nil
	}
	duplex, err := parseDuplexStep(steps[5])
	if err != nil {
		return nil, err
	}
	duplex.Profile, duplex.Seed, duplex.Applied = spec.After, spec.Seed, fingerprint
	steps[5].Data, err = json.Marshal(duplex)
	return steps, err
}

func (b *LinkSteps) updatedFingerprint(spec ownedUpdateSpec) (string, error) {
	if spec.Kind == "bridge" {
		index := 4
		if spec.Direction == "b_to_a" {
			index = 5
		}
		before, err := parseBridgeNetemStep(spec.Before[index])
		if err != nil {
			return "", err
		}
		return tc.VerifyIFBNetem(before.selectedPort().Index, spec.After, b.Limits, spec.Seed)
	}
	if spec.Direction == "ingress" {
		netem, err := parseNetemStep(spec.Before[2])
		if err != nil {
			return "", err
		}
		link, err := netlink.LinkByName(netem.Link.Name)
		if err != nil || link.Attrs() == nil {
			return "", transaction.ErrConflict
		}
		return tc.VerifyIFBNetem(link.Attrs().Index, spec.After, b.Limits, spec.Seed)
	}
	duplex, err := parseDuplexStep(spec.Before[5])
	if err != nil {
		return "", err
	}
	return tc.VerifyDuplexNetem(duplex.Redirect.Ingress.Index, spec.After, b.Limits, spec.Seed, duplex.Redirect.Ingress.IngressFingerprint)
}

func (b *LinkSteps) inspectOwnedUpdate(ctx context.Context, step transaction.Step) (transaction.StepState, error) {
	spec, err := parseOwnedUpdate(step)
	if err != nil {
		return transaction.StepConflict, err
	}
	if err = spec.After.Validate(b.Limits); err != nil {
		return transaction.StepConflict, err
	}
	if err = b.VerifyFinalSteps(ctx, spec.Before); err == nil {
		return transaction.StepBefore, nil
	}
	if ctx.Err() != nil {
		return transaction.StepConflict, ctx.Err()
	}
	fp, err := b.updatedFingerprint(spec)
	if err != nil || (spec.Applied != "" && fp != spec.Applied) {
		return transaction.StepConflict, transaction.ErrConflict
	}
	after, err := b.updatedGraph(spec, fp)
	if err != nil {
		return transaction.StepConflict, err
	}
	if err = b.VerifyFinalSteps(ctx, after); err != nil {
		return transaction.StepConflict, err
	}
	return transaction.StepAfter, nil
}

func (b *LinkSteps) changeOwnedUpdate(ctx context.Context, step transaction.Step, undo bool) error {
	spec, err := parseOwnedUpdate(step)
	if err != nil {
		return err
	}
	state, err := b.inspectOwnedUpdate(ctx, step)
	if err != nil {
		return err
	}
	if !undo && state != transaction.StepBefore || undo && state != transaction.StepAfter {
		return transaction.ErrConflict
	}
	if b.SeedProbe == nil {
		return errors.New("netem capability probe unavailable")
	}
	if err = b.SeedProbe(ctx); err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	if spec.Kind == "bridge" {
		index := 4
		if spec.Direction == "b_to_a" {
			index = 5
		}
		before, e := parseBridgeNetemStep(spec.Before[index])
		if e != nil {
			return e
		}
		from, to, fromSeed, toSeed, expected := before.Profile, spec.After, before.Seed, spec.Seed, before.Applied
		if undo {
			expected, e = b.updatedFingerprint(spec)
			if e != nil {
				return e
			}
			from, to, fromSeed, toSeed = spec.After, before.Profile, spec.Seed, before.Seed
		}
		fp, e := tc.ChangeIFBNetem(before.selectedPort().Index, from, to, b.Limits, fromSeed, toSeed, expected)
		if e != nil {
			return e
		}
		if undo && fp != before.Applied {
			return transaction.ErrConflict
		}
	} else if spec.Direction == "ingress" {
		before, e := parseNetemStep(spec.Before[2])
		if e != nil {
			return e
		}
		link, e := netlink.LinkByName(before.Link.Name)
		if e != nil || link.Attrs() == nil {
			return transaction.ErrConflict
		}
		from, to, fromSeed, toSeed, expected := before.Profile, spec.After, before.Seed, spec.Seed, before.AppliedQdiscFingerprint
		if undo {
			expected, e = b.updatedFingerprint(spec)
			if e != nil {
				return e
			}
			from, to, fromSeed, toSeed = spec.After, before.Profile, spec.Seed, before.Seed
		}
		fp, e := tc.ChangeIFBNetem(link.Attrs().Index, from, to, b.Limits, fromSeed, toSeed, expected)
		if e != nil {
			return e
		}
		if undo && fp != before.AppliedQdiscFingerprint {
			return transaction.ErrConflict
		}
	} else {
		before, e := parseDuplexStep(spec.Before[5])
		if e != nil {
			return e
		}
		from, to, fromSeed, toSeed, expected := before.Profile, spec.After, before.Seed, spec.Seed, before.Applied
		if undo {
			expected, e = b.updatedFingerprint(spec)
			if e != nil {
				return e
			}
			from, to, fromSeed, toSeed = spec.After, before.Profile, spec.Seed, before.Seed
		}
		fp, e := tc.ChangeDuplexNetem(before.Redirect.Ingress.Index, from, to, b.Limits, fromSeed, toSeed, expected, before.Redirect.Ingress.IngressFingerprint)
		if e != nil {
			return e
		}
		if undo && fp != before.Applied {
			return transaction.ErrConflict
		}
	}
	if undo {
		return b.VerifyFinalSteps(ctx, spec.Before)
	}
	return nil
}

func (b *LinkSteps) captureOwnedUpdate(ctx context.Context, step transaction.Step) (transaction.Step, error) {
	spec, err := parseOwnedUpdate(step)
	if err != nil || spec.Applied != "" {
		return step, transaction.ErrConflict
	}
	spec.Applied, err = b.updatedFingerprint(spec)
	if err != nil {
		return step, err
	}
	after, err := b.updatedGraph(spec, spec.Applied)
	if err != nil {
		return step, err
	}
	if err = b.VerifyFinalSteps(ctx, after); err != nil {
		return step, err
	}
	step.Data, err = json.Marshal(spec)
	return step, err
}

// ValidateOwnedStepUpdate binds an update record to the exact persisted owner
// and requested direction before any recovery or kernel mutation is attempted.
func (b *LinkSteps) ValidateOwnedStepUpdate(owner, update transaction.StepTransaction) error {
	if owner.Status != "confirmed" || update.UpdateOf != owner.ID || update.User != owner.User || update.Target != owner.Target || update.SecondaryTarget != owner.SecondaryTarget || update.Kind != owner.Kind || len(update.Steps) != 1 || owner.Desired == nil || update.Desired == nil {
		return transaction.ErrConflict
	}
	if update.Steps[0].Kind == ownedPromoteKind {
		spec, err := parseOwnedPromote(update.Steps[0])
		if err != nil || owner.Kind != "" || update.PromotionDesired == nil || update.EnableDirection != "" || spec.OwnerID != owner.ID || spec.Target != owner.Target || !reflect.DeepEqual(spec.Before, owner.Steps) || !reflect.DeepEqual(*owner.Desired, *update.Desired) {
			return transaction.ErrConflict
		}
		egress, err := parseDuplexStep(spec.Egress)
		if err != nil || !reflect.DeepEqual(egress.Profile, *update.PromotionDesired) {
			return transaction.ErrConflict
		}
		return nil
	}
	if update.PromotionDesired != nil {
		return transaction.ErrConflict
	}
	if update.Steps[0].Kind == ownedEnableKind {
		spec, err := parseOwnedEnable(update.Steps[0])
		if err != nil || owner.Kind != "duplex" || owner.DisabledDirection == "" || update.DisabledDirection != "" || update.EnableDirection != owner.DisabledDirection || spec.OwnerID != owner.ID || spec.Target != owner.Target || spec.Direction != owner.DisabledDirection || !reflect.DeepEqual(spec.Before, owner.Steps) || owner.SecondaryDesired == nil || update.SecondaryDesired == nil || !reflect.DeepEqual(*owner.Desired, *update.Desired) || !reflect.DeepEqual(*owner.SecondaryDesired, *update.SecondaryDesired) {
			return transaction.ErrConflict
		}
		return b.ValidateDisabledOwner(owner)
	}
	if update.EnableDirection != "" {
		return transaction.ErrConflict
	}
	if update.Steps[0].Kind == ownedDisableKind {
		spec, err := parseOwnedDisable(update.Steps[0])
		if err != nil || owner.Kind != "duplex" || owner.DisabledDirection != "" || spec.OwnerID != owner.ID || spec.Target != owner.Target || spec.Direction != update.DisabledDirection || !reflect.DeepEqual(spec.Before, owner.Steps) || owner.SecondaryDesired == nil || update.SecondaryDesired == nil || !reflect.DeepEqual(*owner.Desired, *update.Desired) || !reflect.DeepEqual(*owner.SecondaryDesired, *update.SecondaryDesired) {
			return transaction.ErrConflict
		}
		return nil
	}
	if update.DisabledDirection != owner.DisabledDirection {
		return transaction.ErrConflict
	}
	spec, err := parseOwnedUpdate(update.Steps[0])
	if err != nil || spec.OwnerID != owner.ID || spec.Target != owner.Target || spec.Kind != owner.Kind || !reflect.DeepEqual(spec.Before, owner.Steps) {
		return transaction.ErrConflict
	}
	if owner.DisabledDirection != "" && (spec.Direction == owner.DisabledDirection || len(spec.Before) != 7) {
		return transaction.ErrConflict
	}
	if err = spec.After.Validate(b.Limits); err != nil {
		return err
	}
	if spec.Kind == "bridge" {
		first, e := parseBridgeNetemStep(spec.Before[4])
		if e != nil || !reflect.DeepEqual(first.Profile, *owner.Desired) || owner.SecondaryDesired == nil || update.SecondaryDesired == nil {
			return transaction.ErrConflict
		}
		second, e := parseBridgeNetemStep(spec.Before[5])
		if e != nil || !reflect.DeepEqual(second.Profile, *owner.SecondaryDesired) {
			return transaction.ErrConflict
		}
		if spec.Direction == "a_to_b" {
			if spec.Seed == first.Seed || !reflect.DeepEqual(spec.After, *update.Desired) || !reflect.DeepEqual(*owner.SecondaryDesired, *update.SecondaryDesired) {
				return transaction.ErrConflict
			}
		} else if spec.Seed == second.Seed || !reflect.DeepEqual(spec.After, *update.SecondaryDesired) || !reflect.DeepEqual(*owner.Desired, *update.Desired) {
			return transaction.ErrConflict
		}
		return nil
	}
	netem, err := parseNetemStep(spec.Before[2])
	if err != nil || !reflect.DeepEqual(netem.Profile, *owner.Desired) {
		return transaction.ErrConflict
	}
	if spec.Direction == "ingress" || spec.Direction == "a_to_b" {
		if spec.Seed == netem.Seed || !reflect.DeepEqual(spec.After, *update.Desired) {
			return transaction.ErrConflict
		}
		if owner.Kind == "duplex" && (owner.SecondaryDesired == nil || update.SecondaryDesired == nil || !reflect.DeepEqual(*owner.SecondaryDesired, *update.SecondaryDesired)) {
			return transaction.ErrConflict
		}
	} else {
		if owner.SecondaryDesired == nil || update.SecondaryDesired == nil || !reflect.DeepEqual(*owner.Desired, *update.Desired) || !reflect.DeepEqual(spec.After, *update.SecondaryDesired) {
			return transaction.ErrConflict
		}
		duplex, e := parseDuplexStep(spec.Before[5])
		if e != nil || spec.Seed == duplex.Seed || !reflect.DeepEqual(duplex.Profile, *owner.SecondaryDesired) {
			return transaction.ErrConflict
		}
	}
	return nil
}

// FinalizeOwnedStepUpdate derives the new owned graph from the durable update.
func (b *LinkSteps) FinalizeOwnedStepUpdate(ctx context.Context, owner transaction.StepTransaction, update transaction.StepTransaction) (transaction.StepTransaction, error) {
	if err := b.ValidateOwnedStepUpdate(owner, update); err != nil {
		return owner, err
	}
	if update.Steps[0].Kind == ownedPromoteKind {
		s, err := parseOwnedPromote(update.Steps[0])
		if err != nil {
			return owner, err
		}
		e, err := parseDuplexStep(s.Egress)
		if err != nil || e.Applied == "" {
			return owner, transaction.ErrConflict
		}
		after, err := b.promotedGraph(s)
		if err != nil {
			return owner, err
		}
		if err = b.VerifyFinalSteps(ctx, after); err != nil {
			return owner, err
		}
		owner.Steps = after
		owner.Attempted = len(after)
		owner.Kind = "duplex"
		p := *update.PromotionDesired
		owner.SecondaryDesired = &p
		return owner, nil
	}
	if update.Steps[0].Kind == ownedEnableKind {
		if err := b.VerifyFinalSteps(ctx, update.Steps); err != nil {
			return owner, err
		}
		owner.Steps = owner.Steps[:6]
		owner.Attempted = len(owner.Steps)
		owner.DisabledDirection = ""
		return owner, nil
	}
	if update.Steps[0].Kind == ownedDisableKind {
		if err := b.VerifyFinalSteps(ctx, update.Steps); err != nil {
			return owner, err
		}
		owner.Steps = append(owner.Steps, update.Steps[0])
		owner.Attempted = len(owner.Steps)
		owner.DisabledDirection = update.DisabledDirection
		return owner, nil
	}
	spec, err := parseOwnedUpdate(update.Steps[0])
	if err != nil || spec.Applied == "" || spec.OwnerID != owner.ID || spec.Target != owner.Target || spec.Kind != owner.Kind || !reflect.DeepEqual(spec.Before, owner.Steps) {
		return owner, transaction.ErrConflict
	}
	after, err := b.updatedGraph(spec, spec.Applied)
	if err != nil {
		return owner, err
	}
	if err = b.VerifyFinalSteps(ctx, after); err != nil {
		return owner, err
	}
	owner.Steps = after
	p := spec.After
	if spec.Direction == "ingress" || spec.Direction == "a_to_b" {
		owner.Desired = &p
	} else {
		owner.SecondaryDesired = &p
	}
	return owner, nil
}
