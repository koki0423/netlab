//go:build linux

package topology

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"

	"github.com/vishvananda/netlink"
	"netlab/internal/domain"
	"netlab/internal/tc"
	"netlab/internal/transaction"
)

const ifbNetemKind = "set_owned_ifb_netem"

type ifbNetemSpec struct {
	Link                     linkSpec       `json:"link"`
	Profile                  domain.Profile `json:"profile"`
	Seed                     uint64         `json:"seed"`
	UpFingerprint            string         `json:"up_fingerprint,omitempty"`
	ActiveLinkFingerprint    string         `json:"active_link_fingerprint,omitempty"`
	BaselineQdiscFingerprint string         `json:"baseline_qdisc_fingerprint,omitempty"`
	AppliedQdiscFingerprint  string         `json:"applied_qdisc_fingerprint,omitempty"`
}

func NewIFBNetemStep(create transaction.Step, p domain.Profile, limits domain.Limits) (transaction.Step, error) {
	link, err := parseLinkStep(create)
	if err != nil {
		return transaction.Step{}, err
	}
	if link.Kind != "ifb" {
		return transaction.Step{}, errors.New("netem step requires an IFB")
	}
	if _, err = tc.BuildNetem(1, netlink.MakeHandle(0xca01, 0), p, limits); err != nil {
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
	data, err := json.Marshal(ifbNetemSpec{Link: link, Profile: p, Seed: seed})
	if err != nil {
		return transaction.Step{}, err
	}
	return transaction.Step{Kind: ifbNetemKind, Data: data}, nil
}

func parseNetemStep(step transaction.Step) (ifbNetemSpec, error) {
	var s ifbNetemSpec
	if step.Kind != ifbNetemKind {
		return s, errors.New("unsupported IFB netem step")
	}
	dec := json.NewDecoder(bytes.NewReader(step.Data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&s); err != nil {
		return s, err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		if err == nil {
			return s, errors.New("trailing IFB netem data")
		}
		return s, err
	}
	data, err := json.Marshal(s.Link)
	if err != nil {
		return s, err
	}
	if _, err = parseLinkStep(transaction.Step{Kind: createLinkKind, Data: data}); err != nil {
		return s, err
	}
	if s.Link.Kind != "ifb" || s.Seed == 0 {
		return s, errors.New("invalid IFB netem identity")
	}
	for _, fp := range []string{s.UpFingerprint, s.ActiveLinkFingerprint, s.BaselineQdiscFingerprint, s.AppliedQdiscFingerprint} {
		if fp != "" {
			if len(fp) != 64 {
				return s, errors.New("invalid netem fingerprint")
			}
			if _, err = hex.DecodeString(fp); err != nil {
				return s, err
			}
		}
	}
	return s, nil
}

func (b *LinkSteps) inspectNetemStep(ctx context.Context, step transaction.Step) (transaction.StepState, error) {
	if b == nil || b.ManagementInterface == "" {
		return transaction.StepConflict, errors.New("management interface required")
	}
	s, err := parseNetemStep(step)
	if err != nil {
		return transaction.StepConflict, err
	}
	if err = s.Profile.Validate(b.Limits); err != nil {
		return transaction.StepConflict, err
	}
	if s.Link.Fingerprint == "" || s.UpFingerprint == "" || s.ActiveLinkFingerprint == "" || s.BaselineQdiscFingerprint == "" {
		return transaction.StepConflict, errors.New("IFB baseline is not bound")
	}
	link, err := netlink.LinkByName(s.Link.Name)
	if err != nil {
		return transaction.StepConflict, err
	}
	linkFP, err := b.inspectActiveIFBBase(ctx, s.Link, link)
	if err != nil {
		return transaction.StepConflict, err
	}
	if linkFP != s.ActiveLinkFingerprint {
		return transaction.StepConflict, nil
	}
	qs, err := tc.ObserveQdiscs(link.Attrs().Index)
	if err != nil {
		return transaction.StepConflict, err
	}
	if len(qs) != 1 {
		return transaction.StepConflict, nil
	}
	if qs[0].Kind == "netem" {
		if s.AppliedQdiscFingerprint == "" {
			return transaction.StepConflict, nil
		}
		fp, e := tc.VerifyIFBNetem(link.Attrs().Index, s.Profile, b.Limits, s.Seed)
		if e != nil {
			return transaction.StepConflict, e
		}
		if fp != s.AppliedQdiscFingerprint || fp != qs[0].Fingerprint {
			return transaction.StepConflict, nil
		}
		return transaction.StepAfter, nil
	}
	if err = tc.ValidateImplicitIFBQdisc(qs[0]); err != nil {
		return transaction.StepConflict, err
	}
	combined := sha256.Sum256([]byte(linkFP + "\x00" + qs[0].Fingerprint))
	if qs[0].Fingerprint != s.BaselineQdiscFingerprint || hex.EncodeToString(combined[:]) != s.UpFingerprint {
		return transaction.StepConflict, nil
	}
	return transaction.StepBefore, nil
}

func (b *LinkSteps) applyNetemStep(ctx context.Context, step transaction.Step) error {
	s, err := parseNetemStep(step)
	if err != nil {
		return err
	}
	state, err := b.inspectNetemStep(ctx, step)
	if err != nil {
		return err
	}
	if state != transaction.StepBefore {
		return transaction.ErrConflict
	}
	link, err := netlink.LinkByName(s.Link.Name)
	if err != nil {
		return err
	}
	fp, err := b.inspectActiveIFBBase(ctx, s.Link, link)
	if err != nil {
		return err
	}
	if fp != s.ActiveLinkFingerprint {
		return transaction.ErrConflict
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	return tc.AddIFBNetem(link.Attrs().Index, s.Profile, b.Limits, s.Seed, s.BaselineQdiscFingerprint)
}
func (b *LinkSteps) captureNetemStep(ctx context.Context, step transaction.Step) (transaction.Step, error) {
	s, err := parseNetemStep(step)
	if err != nil {
		return step, err
	}
	if s.AppliedQdiscFingerprint != "" {
		return step, errors.New("IFB netem already captured")
	}
	link, err := netlink.LinkByName(s.Link.Name)
	if err != nil {
		return step, err
	}
	fp, err := b.inspectActiveIFBBase(ctx, s.Link, link)
	if err != nil {
		return step, err
	}
	if fp != s.ActiveLinkFingerprint {
		return step, transaction.ErrConflict
	}
	s.AppliedQdiscFingerprint, err = tc.VerifyIFBNetem(link.Attrs().Index, s.Profile, b.Limits, s.Seed)
	if err != nil {
		return step, err
	}
	step.Data, err = json.Marshal(s)
	return step, err
}
func (b *LinkSteps) undoNetemStep(ctx context.Context, step transaction.Step) error {
	s, err := parseNetemStep(step)
	if err != nil {
		return err
	}
	state, err := b.inspectNetemStep(ctx, step)
	if err != nil {
		return err
	}
	if state != transaction.StepAfter {
		return transaction.ErrConflict
	}
	link, err := netlink.LinkByName(s.Link.Name)
	if err != nil {
		return err
	}
	fp, err := b.inspectActiveIFBBase(ctx, s.Link, link)
	if err != nil {
		return err
	}
	if fp != s.ActiveLinkFingerprint {
		return transaction.ErrConflict
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	return tc.RemoveIFBNetem(link.Attrs().Index, s.Profile, b.Limits, s.Seed, s.AppliedQdiscFingerprint, s.BaselineQdiscFingerprint)
}
