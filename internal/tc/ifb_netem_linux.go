//go:build linux

package tc

import (
	"errors"
	"fmt"

	"github.com/vishvananda/netlink"
	"netlab/internal/domain"
)

const ownedIFBHandle = 0xca010000

// AddIFBNetem requires the caller to have verified the IFB identity and
// durably recorded the seed and expected baseline before calling it.
func AddIFBNetem(index int, p domain.Profile, limits domain.Limits, seed uint64, baseline string) error {
	qs, err := ObserveQdiscs(index)
	if err != nil {
		return err
	}
	if len(qs) != 1 || baseline == "" || qs[0].Fingerprint != baseline {
		return errors.New("IFB baseline changed")
	}
	if err = ValidateImplicitIFBQdisc(qs[0]); err != nil {
		return err
	}
	q, err := BuildNetem(index, ownedIFBHandle, p, limits)
	if err != nil {
		return err
	}
	return addSeeded(q, seed)
}

// VerifyIFBNetem verifies all supported netem attributes and the private seed.
func VerifyIFBNetem(index int, p domain.Profile, limits domain.Limits, seed uint64) (string, error) {
	qs, err := ObserveQdiscs(index)
	if err != nil {
		return "", err
	}
	if len(qs) != 1 || qs[0].Kind != "netem" || qs[0].Handle != ownedIFBHandle || qs[0].Parent != netlink.HANDLE_ROOT || len(qs[0].Unsupported) != 0 {
		return "", errors.New("IFB netem is not recognized")
	}
	if err = VerifyNoQdiscFilters(index, ownedIFBHandle); err != nil {
		return "", err
	}
	q, err := BuildNetem(index, ownedIFBHandle, p, limits)
	if err != nil {
		return "", err
	}
	if err = verifySeededOptions(qs[0].Options, q, seed); err != nil {
		return "", err
	}
	return qs[0].Fingerprint, nil
}

// ChangeIFBNetem changes a verified owned qdisc. The caller must persist both
// profiles and seeds before calling so an interrupted change can be undone.
func ChangeIFBNetem(index int, before, after domain.Profile, limits domain.Limits, beforeSeed, afterSeed uint64, beforeFingerprint string) (string, error) {
	current, err := VerifyIFBNetem(index, before, limits, beforeSeed)
	if err != nil {
		return "", err
	}
	if beforeFingerprint == "" || current != beforeFingerprint || afterSeed == 0 {
		return "", errors.New("owned netem changed externally")
	}
	want, err := BuildNetem(index, ownedIFBHandle, after, limits)
	if err != nil {
		return "", err
	}
	if err = changeSeeded(want, afterSeed); err != nil {
		return "", err
	}
	return VerifyIFBNetem(index, after, limits, afterSeed)
}

// RemoveIFBNetem never removes an unverified qdisc and requires the implicit
// baseline to match again after deletion.
func RemoveIFBNetem(index int, p domain.Profile, limits domain.Limits, seed uint64, applied, baseline string) error {
	current, err := VerifyIFBNetem(index, p, limits, seed)
	if err != nil {
		return err
	}
	if applied == "" || current != applied || baseline == "" {
		return errors.New("IFB netem changed externally")
	}
	q := &netlink.GenericQdisc{QdiscAttrs: netlink.QdiscAttrs{LinkIndex: index, Handle: ownedIFBHandle, Parent: netlink.HANDLE_ROOT}, QdiscType: "netem"}
	if err = netlink.QdiscDel(q); err != nil {
		return err
	}
	qs, err := ObserveQdiscs(index)
	if err != nil {
		return err
	}
	if len(qs) != 1 || qs[0].Fingerprint != baseline {
		return fmt.Errorf("IFB baseline did not restore")
	}
	return ValidateImplicitIFBQdisc(qs[0])
}
