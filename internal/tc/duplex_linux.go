//go:build linux

package tc

import (
	"errors"
	"fmt"

	"github.com/vishvananda/netlink"
	"netlab/internal/domain"
)

// duplexQdiscs admits exactly one root and one previously verified ingress
// qdisc. The caller must separately verify the ingress filter ownership.
func duplexQdiscs(index int, ingressFingerprint string) (ObservedQdisc, error) {
	qs, err := EndpointQdiscs(index)
	if err != nil {
		return ObservedQdisc{}, err
	}
	if len(qs) != 2 || ingressFingerprint == "" {
		return ObservedQdisc{}, errors.New("duplex qdisc tree differs")
	}
	var root *ObservedQdisc
	ingressFound := false
	for i := range qs {
		q := qs[i]
		switch {
		case q.Parent == netlink.HANDLE_ROOT:
			if root != nil || len(q.Unsupported) != 0 {
				return ObservedQdisc{}, errors.New("ambiguous root qdisc")
			}
			root = &q
		case q.Parent == netlink.HANDLE_INGRESS && q.Kind == "ingress" && q.Handle == netlink.MakeHandle(0xffff, 0) && len(q.Options) == 0 && len(q.Unsupported) == 0 && q.Fingerprint == ingressFingerprint:
			if ingressFound {
				return ObservedQdisc{}, errors.New("ambiguous ingress qdisc")
			}
			ingressFound = true
		default:
			return ObservedQdisc{}, errors.New("unknown duplex qdisc")
		}
	}
	if root == nil || !ingressFound {
		return ObservedQdisc{}, errors.New("duplex qdisc missing")
	}
	return *root, nil
}

func DuplexRoot(index int, ingressFingerprint string) (ObservedQdisc, error) {
	return duplexQdiscs(index, ingressFingerprint)
}

func AddDuplexNetem(index int, p domain.Profile, limits domain.Limits, seed uint64, baseline, ingressFingerprint string) error {
	root, err := duplexQdiscs(index, ingressFingerprint)
	if err != nil {
		return err
	}
	if root.Fingerprint != baseline || ValidateEndpointRoot(root, index) != nil {
		return errors.New("duplex root baseline changed")
	}
	q, err := BuildNetem(index, ownedIFBHandle, p, limits)
	if err != nil {
		return err
	}
	if treeKind(root.Kind) {
		return replaceSeeded(q, seed)
	}
	return addSeeded(q, seed)
}

func VerifyDuplexNetem(index int, p domain.Profile, limits domain.Limits, seed uint64, ingressFingerprint string) (string, error) {
	root, err := duplexQdiscs(index, ingressFingerprint)
	if err != nil {
		return "", err
	}
	if root.Kind != "netem" || root.Handle != ownedIFBHandle {
		return "", errors.New("duplex netem is not recognized")
	}
	if err = verifyTreeParent(index, ownedIFBHandle, ingressFingerprint); err != nil {
		return "", err
	}
	want, err := BuildNetem(index, ownedIFBHandle, p, limits)
	if err != nil {
		return "", err
	}
	if err = verifySeededOptions(root.Options, want, seed); err != nil {
		return "", err
	}
	return root.Fingerprint, nil
}

// ChangeDuplexNetem preserves the separately verified ingress qdisc and
// requires a durable caller-owned recovery record for both profiles and seeds.
func ChangeDuplexNetem(index int, before, after domain.Profile, limits domain.Limits, beforeSeed, afterSeed uint64, beforeFingerprint, ingressFingerprint string) (string, error) {
	current, err := VerifyDuplexNetem(index, before, limits, beforeSeed, ingressFingerprint)
	if err != nil {
		return "", err
	}
	if beforeFingerprint == "" || current != beforeFingerprint || afterSeed == 0 {
		return "", errors.New("owned duplex netem changed externally")
	}
	want, err := BuildNetem(index, ownedIFBHandle, after, limits)
	if err != nil {
		return "", err
	}
	if err = changeSeeded(want, afterSeed); err != nil {
		return "", err
	}
	return VerifyDuplexNetem(index, after, limits, afterSeed, ingressFingerprint)
}

func RemoveDuplexNetem(index int, p domain.Profile, limits domain.Limits, seed uint64, applied, baseline, ingressFingerprint string) error {
	fingerprint, err := VerifyDuplexNetem(index, p, limits, seed, ingressFingerprint)
	if err != nil {
		return err
	}
	if applied == "" || fingerprint != applied || baseline == "" {
		return errors.New("duplex netem changed externally")
	}
	q := &netlink.GenericQdisc{QdiscAttrs: netlink.QdiscAttrs{LinkIndex: index, Handle: ownedIFBHandle, Parent: netlink.HANDLE_ROOT}, QdiscType: "netem"}
	if err = netlink.QdiscDel(q); err != nil {
		return err
	}
	root, err := duplexQdiscs(index, ingressFingerprint)
	if err != nil {
		return err
	}
	if root.Fingerprint != baseline || ValidateEndpointRoot(root, index) != nil {
		return fmt.Errorf("duplex root baseline did not restore")
	}
	return nil
}
