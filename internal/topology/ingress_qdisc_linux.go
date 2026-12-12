//go:build linux

package topology

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/vishvananda/netlink"
	"netlab/internal/tc"
	"netlab/internal/transaction"
)

const ingressQdiscKind = "add_ingress_qdisc"

type restoringTreeKey struct{}
type ingressRootProofKey struct{}
type ingressRootProof struct {
	Index       int
	Fingerprint string
}

func withVerifiedIngressRoot(ctx context.Context, index int, fingerprint string) context.Context {
	return context.WithValue(ctx, ingressRootProofKey{}, ingressRootProof{Index: index, Fingerprint: fingerprint})
}

type ingressQdiscSpec struct {
	Target             string `json:"target"`
	Index              int    `json:"index"`
	Physical           bool   `json:"physical"`
	Provenance         string `json:"provenance"`
	BootID             string `json:"boot_id"`
	RootFingerprint    string `json:"root_fingerprint"`
	IngressFingerprint string `json:"ingress_fingerprint,omitempty"`
	SharedLegacy       bool   `json:"shared_legacy,omitempty"`
}

// NewIngressQdiscStep observes a permitted target without modifying it.
func (b *LinkSteps) NewIngressQdiscStep(ctx context.Context, target string) (transaction.Step, error) {
	if b == nil || b.Guard == nil || target == "" {
		return transaction.Step{}, errors.New("guard and target required")
	}
	id, err := b.Guard(ctx, target)
	if err != nil {
		return transaction.Step{}, err
	}
	if id.ID != target || id.Index <= 0 || (id.Physical && id.Provenance == "") {
		return transaction.Step{}, errors.New("invalid target identity")
	}
	qs, err := tc.EndpointQdiscs(id.Index)
	if err != nil {
		return transaction.Step{}, err
	}
	if len(qs) != 1 {
		return transaction.Step{}, errors.New("target root qdisc is not a supported endpoint baseline")
	}
	shared := false
	if !supportedIngressRoot(qs[0]) {
		valid, e := b.matchesLegacyRoot(ctx, target, id.Index, qs[0])
		if e != nil || !valid {
			return transaction.Step{}, errors.New("target root qdisc is not a supported endpoint baseline")
		}
		shared = true
	}
	boot, err := currentBootID()
	if err != nil {
		return transaction.Step{}, err
	}
	s := ingressQdiscSpec{Target: target, Index: id.Index, Physical: id.Physical, Provenance: id.Provenance, BootID: boot, RootFingerprint: qs[0].Fingerprint, SharedLegacy: shared}
	data, err := json.Marshal(s)
	if err != nil {
		return transaction.Step{}, err
	}
	return transaction.Step{Kind: ingressQdiscKind, Data: data}, nil
}

func parseIngressQdiscStep(step transaction.Step) (ingressQdiscSpec, error) {
	var s ingressQdiscSpec
	if step.Kind != ingressQdiscKind {
		return s, errors.New("unsupported ingress qdisc step")
	}
	dec := json.NewDecoder(bytes.NewReader(step.Data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&s); err != nil {
		return s, err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		if err == nil {
			return s, errors.New("trailing ingress data")
		}
		return s, err
	}
	if s.Target == "" || len(s.Target) > 256 || s.Index <= 0 || (s.Physical && s.Provenance == "") || len(s.Provenance) > 4096 {
		return s, errors.New("invalid ingress target")
	}
	for _, fp := range []string{s.RootFingerprint, s.IngressFingerprint} {
		if fp != "" {
			if len(fp) != 64 {
				return s, errors.New("invalid qdisc fingerprint")
			}
			if _, err := hex.DecodeString(fp); err != nil {
				return s, err
			}
		}
	}
	if s.RootFingerprint == "" {
		return s, errors.New("root fingerprint missing")
	}
	boot, err := currentBootID()
	if err != nil {
		return s, err
	}
	if s.BootID != boot {
		return s, errors.New("target boot identity changed")
	}
	return s, nil
}

func implicitNoqueue(q tc.ObservedQdisc) bool {
	return q.Parent == netlink.HANDLE_ROOT && q.Kind == "noqueue" && q.Handle == 0 && len(q.Options) == 0 && len(q.Unsupported) == 0
}
func supportedIngressRoot(q tc.ObservedQdisc) bool {
	// EndpointQdiscs has verified the complete tree.
	if q.Kind == "mq" || q.Kind == "pfifo_fast" {
		return true
	}
	return (q.Kind == "noqueue" || q.Kind == "fq_codel") && tc.ValidateImplicitIFBQdisc(q) == nil
}
func supportedIngress(q tc.ObservedQdisc) bool {
	return q.Parent == netlink.HANDLE_INGRESS && q.Kind == "ingress" && q.Handle == netlink.MakeHandle(0xffff, 0) && len(q.Options) == 0 && len(q.Unsupported) == 0
}

func (b *LinkSteps) observeIngress(ctx context.Context, s ingressQdiscSpec) (*tc.ObservedQdisc, error) {
	return b.observeIngressBase(ctx, s, true)
}
func (b *LinkSteps) observeIngressBase(ctx context.Context, s ingressQdiscSpec, requireEmpty bool) (*tc.ObservedQdisc, error) {
	if b == nil || b.Guard == nil {
		return nil, errors.New("target guard unavailable")
	}
	id, err := b.Guard(ctx, s.Target)
	if err != nil {
		return nil, err
	}
	if id.ID != s.Target || id.Index != s.Index || id.Physical != s.Physical || id.Provenance != s.Provenance {
		return nil, transaction.ErrConflict
	}
	if k, ok := ctx.Value(restoringTreeKey{}).(string); ok && !requireEmpty && transaction.InRollback(ctx) {
		return tc.RestoringIngress(id.Index, s.RootFingerprint, s.IngressFingerprint, k)
	}
	qs, err := tc.EndpointQdiscs(id.Index)
	if err != nil {
		return nil, err
	}
	var root, ingress *tc.ObservedQdisc
	for i := range qs {
		q := qs[i]
		if q.Parent == netlink.HANDLE_ROOT {
			if root != nil {
				return nil, transaction.ErrConflict
			}
			validRoot := supportedIngressRoot(q) && q.Fingerprint == s.RootFingerprint
			if s.SharedLegacy {
				matched, e := b.matchesLegacyRoot(ctx, s.Target, s.Index, q)
				if e != nil {
					return nil, e
				}
				validRoot = matched
			}
			if proof, ok := ctx.Value(ingressRootProofKey{}).(ingressRootProof); ok {
				validRoot = proof.Index == s.Index && proof.Fingerprint != "" && q.Kind == "netem" && q.Handle == netlink.MakeHandle(0xca01, 0) && len(q.Unsupported) == 0 && q.Fingerprint == proof.Fingerprint
			}
			if !validRoot {
				return nil, transaction.ErrConflict
			}
			root = &q
		} else if supportedIngress(q) {
			if ingress != nil {
				return nil, transaction.ErrConflict
			}
			ingress = &q
		} else {
			return nil, transaction.ErrConflict
		}
	}
	if root == nil {
		return nil, transaction.ErrConflict
	}
	if ingress != nil && requireEmpty {
		if err = tc.VerifyEmptyIngressFilters(id.Index); err != nil {
			return nil, err
		}
	}
	return ingress, nil
}
func (b *LinkSteps) inspectIngressQdiscStep(ctx context.Context, step transaction.Step) (transaction.StepState, error) {
	s, err := parseIngressQdiscStep(step)
	if err != nil {
		return transaction.StepConflict, err
	}
	q, err := b.observeIngress(ctx, s)
	if err != nil {
		return transaction.StepConflict, err
	}
	if q == nil {
		return transaction.StepBefore, nil
	}
	if s.IngressFingerprint == "" || q.Fingerprint != s.IngressFingerprint {
		return transaction.StepConflict, nil
	}
	return transaction.StepAfter, nil
}
func (b *LinkSteps) applyIngressQdiscStep(ctx context.Context, step transaction.Step) error {
	s, err := parseIngressQdiscStep(step)
	if err != nil {
		return err
	}
	state, err := b.inspectIngressQdiscStep(ctx, step)
	if err != nil {
		return err
	}
	if state != transaction.StepBefore {
		return transaction.ErrConflict
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	q := &netlink.Ingress{QdiscAttrs: netlink.QdiscAttrs{LinkIndex: s.Index, Handle: netlink.MakeHandle(0xffff, 0), Parent: netlink.HANDLE_INGRESS}}
	return netlink.QdiscAdd(q)
}
func (b *LinkSteps) captureIngressQdiscStep(ctx context.Context, step transaction.Step) (transaction.Step, error) {
	s, err := parseIngressQdiscStep(step)
	if err != nil {
		return step, err
	}
	if s.IngressFingerprint != "" {
		return step, errors.New("ingress qdisc already captured")
	}
	q, err := b.observeIngress(ctx, s)
	if err != nil {
		return step, err
	}
	if q == nil {
		return step, transaction.ErrConflict
	}
	s.IngressFingerprint = q.Fingerprint
	step.Data, err = json.Marshal(s)
	return step, err
}
func (b *LinkSteps) undoIngressQdiscStep(ctx context.Context, step transaction.Step) error {
	s, err := parseIngressQdiscStep(step)
	if err != nil {
		return err
	}
	state, err := b.inspectIngressQdiscStep(ctx, step)
	if err != nil {
		return err
	}
	if state != transaction.StepAfter {
		return transaction.ErrConflict
	}
	q, err := b.observeIngress(ctx, s)
	if err != nil {
		return err
	}
	if q == nil || q.Fingerprint != s.IngressFingerprint {
		return transaction.ErrConflict
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	ingress := &netlink.Ingress{QdiscAttrs: netlink.QdiscAttrs{LinkIndex: s.Index, Handle: netlink.MakeHandle(0xffff, 0), Parent: netlink.HANDLE_INGRESS}}
	if err = netlink.QdiscDel(ingress); err != nil {
		return fmt.Errorf("delete ingress qdisc: %w", err)
	}
	return nil
}
