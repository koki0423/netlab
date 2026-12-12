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
	"netlab/internal/tc"
	"netlab/internal/transaction"
)

const ifbRedirectKind = "add_owned_ifb_redirect"

type ifbRedirectSpec struct {
	Ingress  ingressQdiscSpec `json:"ingress"`
	Netem    ifbNetemSpec     `json:"netem"`
	Handle   uint32           `json:"handle"`
	Cookie   []byte           `json:"cookie"`
	Captured bool             `json:"captured"`
}

func NewIFBRedirectStep(ingress, netem transaction.Step) (transaction.Step, error) {
	i, err := parseIngressQdiscStep(ingress)
	if err != nil {
		return transaction.Step{}, err
	}
	n, err := parseNetemStep(netem)
	if err != nil {
		return transaction.Step{}, err
	}
	var token [20]byte
	if _, err = rand.Read(token[:]); err != nil {
		return transaction.Step{}, err
	}
	handle := binary.BigEndian.Uint32(token[:4])
	if handle == 0 {
		return transaction.Step{}, errors.New("invalid redirect handle")
	}
	data, err := json.Marshal(ifbRedirectSpec{Ingress: i, Netem: n, Handle: handle, Cookie: token[4:]})
	if err != nil {
		return transaction.Step{}, err
	}
	return transaction.Step{Kind: ifbRedirectKind, Data: data}, nil
}

func parseRedirectStep(step transaction.Step) (ifbRedirectSpec, error) {
	var s ifbRedirectSpec
	if step.Kind != ifbRedirectKind {
		return s, errors.New("unsupported redirect step")
	}
	dec := json.NewDecoder(bytes.NewReader(step.Data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&s); err != nil {
		return s, err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		if err == nil {
			return s, errors.New("trailing redirect data")
		}
		return s, err
	}
	i, err := json.Marshal(s.Ingress)
	if err != nil {
		return s, err
	}
	if _, err = parseIngressQdiscStep(transaction.Step{Kind: ingressQdiscKind, Data: i}); err != nil {
		return s, err
	}
	n, err := json.Marshal(s.Netem)
	if err != nil {
		return s, err
	}
	if _, err = parseNetemStep(transaction.Step{Kind: ifbNetemKind, Data: n}); err != nil {
		return s, err
	}
	if s.Handle == 0 || len(s.Cookie) != 16 || bytes.Equal(s.Cookie, make([]byte, 16)) {
		return s, errors.New("invalid redirect identity")
	}
	return s, nil
}

func bindRedirectSteps(index int, steps []transaction.Step) ([]transaction.Step, error) {
	for i := index + 1; i < len(steps); i++ {
		if steps[i].Kind != ifbRedirectKind {
			continue
		}
		r, err := parseRedirectStep(steps[i])
		if err != nil {
			return nil, err
		}
		switch steps[index].Kind {
		case createLinkKind:
			link, e := parseLinkStep(steps[index])
			if e != nil {
				return nil, e
			}
			if r.Netem.Link.Alias != link.Alias {
				continue
			}
			if !unboundLinkMatches(r.Netem.Link, link) {
				return nil, errors.New("redirect link identity differs")
			}
			r.Netem.Link = link
		case linkUpKind:
			up, e := parseUpStep(steps[index])
			if e != nil {
				return nil, e
			}
			if r.Netem.Link.Alias != up.Link.Alias {
				continue
			}
			if r.Netem.Link != up.Link || r.Netem.UpFingerprint != "" || r.Netem.ActiveLinkFingerprint != "" || r.Netem.BaselineQdiscFingerprint != "" {
				return nil, errors.New("redirect IFB baseline differs")
			}
			r.Netem.UpFingerprint = up.UpFingerprint
			r.Netem.ActiveLinkFingerprint = up.ActiveLinkFingerprint
			r.Netem.BaselineQdiscFingerprint = up.BaselineQdiscFingerprint
		case ifbNetemKind:
			n, e := parseNetemStep(steps[index])
			if e != nil {
				return nil, e
			}
			if r.Netem.Link.Alias != n.Link.Alias {
				continue
			}
			old := r.Netem
			old.AppliedQdiscFingerprint = n.AppliedQdiscFingerprint
			if !reflect.DeepEqual(old, n) || r.Netem.AppliedQdiscFingerprint != "" || n.AppliedQdiscFingerprint == "" {
				return nil, errors.New("redirect netem differs")
			}
			r.Netem = n
		case ingressQdiscKind:
			q, e := parseIngressQdiscStep(steps[index])
			if e != nil {
				return nil, e
			}
			if r.Ingress.Target != q.Target {
				continue
			}
			old := r.Ingress
			old.IngressFingerprint = q.IngressFingerprint
			if old != q || r.Ingress.IngressFingerprint != "" || q.IngressFingerprint == "" {
				return nil, errors.New("redirect ingress differs")
			}
			r.Ingress = q
		default:
			continue
		}
		steps[i].Data, err = json.Marshal(r)
		if err != nil {
			return nil, err
		}
	}
	return steps, nil
}

func (b *LinkSteps) redirectPrerequisites(ctx context.Context, s ifbRedirectSpec) (int, error) {
	if s.Ingress.IngressFingerprint == "" || s.Netem.AppliedQdiscFingerprint == "" {
		return 0, errors.New("redirect dependencies are not bound")
	}
	q, err := b.observeIngressBase(ctx, s.Ingress, false)
	if err != nil {
		return 0, err
	}
	if q == nil || q.Fingerprint != s.Ingress.IngressFingerprint {
		return 0, transaction.ErrConflict
	}
	data, err := json.Marshal(s.Netem)
	if err != nil {
		return 0, err
	}
	state, err := b.inspectNetemStep(ctx, transaction.Step{Kind: ifbNetemKind, Data: data})
	if err != nil {
		return 0, err
	}
	if state != transaction.StepAfter {
		return 0, transaction.ErrConflict
	}
	link, err := netlink.LinkByName(s.Netem.Link.Name)
	if err != nil {
		return 0, err
	}
	if link.Attrs() == nil || link.Attrs().Index == s.Ingress.Index {
		return 0, transaction.ErrConflict
	}
	return link.Attrs().Index, nil
}
func (b *LinkSteps) inspectRedirectStep(ctx context.Context, step transaction.Step) (transaction.StepState, error) {
	s, err := parseRedirectStep(step)
	if err != nil {
		return transaction.StepConflict, err
	}
	ifb, err := b.redirectPrerequisites(ctx, s)
	if err != nil {
		return transaction.StepConflict, err
	}
	if err = tc.VerifyEmptyIngressFilters(s.Ingress.Index); err == nil {
		return transaction.StepBefore, nil
	}
	// The random handle and cookie were persisted before installation.
	// Recheck the entire redirect even after a crash before capture.
	if err = tc.VerifyOnlyOwnedIngressFilters(s.Ingress.Index, ifb, s.Handle, s.Cookie); err != nil {
		return transaction.StepConflict, err
	}
	return transaction.StepAfter, nil
}
func (b *LinkSteps) applyRedirectStep(ctx context.Context, step transaction.Step) error {
	s, err := parseRedirectStep(step)
	if err != nil {
		return err
	}
	state, err := b.inspectRedirectStep(ctx, step)
	if err != nil {
		return err
	}
	if state != transaction.StepBefore {
		return transaction.ErrConflict
	}
	ifb, err := b.redirectPrerequisites(ctx, s)
	if err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	return tc.AddOwnedIngressFilter(s.Ingress.Index, ifb, s.Handle, s.Cookie)
}
func (b *LinkSteps) captureRedirectStep(ctx context.Context, step transaction.Step) (transaction.Step, error) {
	s, err := parseRedirectStep(step)
	if err != nil {
		return step, err
	}
	if s.Captured {
		return step, errors.New("redirect already captured")
	}
	ifb, err := b.redirectPrerequisites(ctx, s)
	if err != nil {
		return step, err
	}
	if err = tc.VerifyOnlyOwnedIngressFilters(s.Ingress.Index, ifb, s.Handle, s.Cookie); err != nil {
		return step, err
	}
	s.Captured = true
	step.Data, err = json.Marshal(s)
	return step, err
}
func (b *LinkSteps) undoRedirectStep(ctx context.Context, step transaction.Step) error {
	s, err := parseRedirectStep(step)
	if err != nil {
		return err
	}
	state, err := b.inspectRedirectStep(ctx, step)
	if err != nil {
		return err
	}
	if state != transaction.StepAfter {
		return transaction.ErrConflict
	}
	ifb, err := b.redirectPrerequisites(ctx, s)
	if err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	return tc.DeleteOwnedIngressFilter(s.Ingress.Index, ifb, s.Handle, s.Cookie)
}
