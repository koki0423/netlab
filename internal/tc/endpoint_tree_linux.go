package tc

import (
	"errors"

	"github.com/vishvananda/netlink"
	"netlab/internal/domain"
)

// Only callers that separately verify the redirect may supply an ingress
// fingerprint. Never hide an unknown ingress attachment from tree validation.
func rootTreeQdiscs(index int, ingress string) ([]ObservedQdisc, error) {
	qs, err := ObserveQdiscs(index)
	if err != nil || ingress == "" {
		return qs, err
	}
	for i, q := range qs {
		if q.Parent == netlink.HANDLE_INGRESS && q.Kind == "ingress" && q.Handle == 0xffff0000 && q.Fingerprint == ingress && len(q.Unsupported) == 0 && len(q.Options) == 0 {
			return append(qs[:i], qs[i+1:]...), nil
		}
	}
	return nil, errors.New("verified ingress attachment missing")
}
func verifyTreeFilters(index int, ingress string) error {
	if ingress == "" {
		return VerifyNoDeviceFilters(index)
	}
	return verifyTreeParent(index, netlink.HANDLE_ROOT, ingress)
}
func treeKind(k string) bool { return k == "mq" || k == "pfifo_fast" }

// EndpointQdiscs represents a verified standard tree by its semantic root.
// The optional ingress is still returned and must pass normal ownership checks.
func EndpointQdiscs(index int) ([]ObservedQdisc, error) {
	qs, err := ObserveQdiscs(index)
	if err != nil {
		return nil, err
	}
	var root, ing ObservedQdisc
	for _, q := range qs {
		if q.Parent == netlink.HANDLE_ROOT {
			root = q
		}
		if q.Parent == netlink.HANDLE_INGRESS {
			ing = q
		}
	}
	if !treeKind(root.Kind) {
		return qs, nil
	}
	t, err := observeTree(index, ing.Fingerprint)
	if err != nil {
		return nil, err
	}
	if root.Kind != t.Kind || root.Handle != t.Handle {
		return nil, errors.New("endpoint tree changed during inspection")
	}
	root.Fingerprint = t.Fingerprint
	out := []ObservedQdisc{root}
	if ing.Fingerprint != "" {
		out = append(out, ing)
	}
	return out, nil
}

// The semantic digest independently identifies the supported tree. Match
// only these two templates, including the live queue count for mq. A changed
// queue count cannot select a different baseline. Legacy snapshots need no
// migration. Standalone digests additionally bind boot, device and provenance.
func recordedTree(index int, baseline string, wrap func(string) string) (BridgeTree, error) {
	l, err := netlink.LinkByIndex(index)
	if err != nil {
		return BridgeTree{}, err
	}
	for _, t := range []BridgeTree{{Kind: "pfifo_fast"}, {Kind: "mq", Queues: l.Attrs().NumTxQueues}} {
		t.Fingerprint = treeFingerprint(t.Kind, t.Queues)
		if wrap(t.Fingerprint) == baseline {
			return t, nil
		}
	}
	return BridgeTree{}, nil
}
func rawDigest(s string) string { return s }
func treeDefault(kind string) (string, error) {
	if kind != "mq" {
		return "", nil
	}
	k, err := CurrentDefaultQdisc()
	if err != nil {
		return "", err
	}
	if k != "fq_codel" && k != "pfifo_fast" {
		return "", errors.New("unsupported default for mq recovery")
	}
	return k, nil
}
func ValidateEndpointRoot(q ObservedQdisc, index int) error {
	if !treeKind(q.Kind) {
		return ValidateRestorableRoot(q, index)
	}
	t, err := recordedTree(index, q.Fingerprint, rawDigest)
	if err != nil {
		return err
	}
	if t.Kind != q.Kind {
		return errors.New("unverified endpoint tree")
	}
	_, err = treeDefault(t.Kind)
	return err
}

// RestoringIngress checks the exact intermediate mq layout, including every
// leaf and filter attachment. The caller must still verify the IFB redirect.
func RestoringIngress(index int, baseline, ingress, defaultKind string) (*ObservedQdisc, error) {
	t, err := recordedTree(index, baseline, rawDigest)
	if err != nil {
		return nil, err
	}
	if t.Kind != "mq" || ingress == "" {
		return nil, errors.New("missing mq recovery proof")
	}
	if _, err = treeRestoring(index, t.Queues, defaultKind, ingress); err != nil {
		return nil, err
	}
	qs, err := ObserveQdiscs(index)
	if err != nil {
		return nil, err
	}
	for _, q := range qs {
		if q.Parent == netlink.HANDLE_INGRESS && q.Fingerprint == ingress {
			return &q, nil
		}
	}
	return nil, errors.New("ingress changed during mq recovery")
}

func RestoreDuplexTree(index int, p domain.Profile, limits domain.Limits, seed uint64, applied, baseline, kind, defaultKind, ingress string) error {
	t, err := recordedTree(index, baseline, rawDigest)
	if err != nil {
		return err
	}
	if !treeKind(kind) || t.Kind != kind || ingress == "" {
		return errors.New("duplex tree identity changed")
	}
	return restoreTree(index, p, limits, seed, applied, baseline, kind, defaultKind, t.Queues, ingress)
}
