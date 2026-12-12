//go:build linux

package tc

import (
	"context"
	"errors"

	"github.com/vishvananda/netlink"
	"netlab/internal/domain"
)

type ingressCompatibilityKey struct{}
type IngressCompatibility struct {
	Index       int
	Fingerprint string
	IFBIndex    int
	Handle      uint32
	Cookie      []byte
}

// WithOwnedIngress is called only after the topology backend proves the
// complete IFB ownership graph. The filter is reverified on every observation.
func WithOwnedIngress(ctx context.Context, p IngressCompatibility) context.Context {
	p.Cookie = append([]byte(nil), p.Cookie...)
	return context.WithValue(ctx, ingressCompatibilityKey{}, p)
}

func compatibleLegacyRoot(ctx context.Context, index int, qs []ObservedQdisc) (ObservedQdisc, error) {
	p, ok := ctx.Value(ingressCompatibilityKey{}).(IngressCompatibility)
	if !ok || p.Index != index || p.Fingerprint == "" || p.IFBIndex <= 0 || p.IFBIndex == index || len(qs) != 2 {
		return ObservedQdisc{}, errors.New("owned ingress proof missing")
	}
	root, err := duplexQdiscs(index, p.Fingerprint)
	if err != nil {
		return ObservedQdisc{}, err
	}
	if err = VerifyOnlyOwnedIngressFilters(index, p.IFBIndex, p.Handle, p.Cookie); err != nil {
		return ObservedQdisc{}, err
	}
	if root.Kind == "netem" {
		if err = verifyTreeParent(index, root.Handle, p.Fingerprint); err != nil {
			return ObservedQdisc{}, err
		}
	}
	return root, nil
}

// VerifyLegacyRoot accepts the same seeded root with or without a separate
// ingress qdisc; the caller verifies the ingress ownership independently.
func VerifyLegacyRoot(index int, p domain.Profile, limits domain.Limits, seed uint64) (string, error) {
	qs, err := ObserveQdiscs(index)
	if err != nil {
		return "", err
	}
	if len(qs) == 1 {
		return VerifyIFBNetem(index, p, limits, seed)
	}
	if len(qs) != 2 {
		return "", errors.New("unexpected qdisc tree")
	}
	for _, q := range qs {
		if q.Parent == netlink.HANDLE_INGRESS && q.Kind == "ingress" && q.Handle == netlink.MakeHandle(0xffff, 0) && len(q.Options) == 0 && len(q.Unsupported) == 0 {
			return VerifyDuplexNetem(index, p, limits, seed, q.Fingerprint)
		}
	}
	return "", errors.New("owned ingress qdisc not found")
}
