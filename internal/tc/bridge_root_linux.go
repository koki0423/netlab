//go:build linux

package tc

import (
	"errors"
	"fmt"

	"github.com/vishvananda/netlink"
	"netlab/internal/domain"
)

// AddBridgeNetem preserves the existing implicit path and additionally allows
// a verified explicit default fq_codel, whose handle is durably recorded.
func AddBridgeNetem(index int, p domain.Profile, limits domain.Limits, seed uint64, baseline string, rootHandle uint32) error {
	qs, err := ObserveQdiscs(index)
	if err != nil {
		return err
	}
	if len(qs) != 1 || baseline == "" || qs[0].Fingerprint != baseline || qs[0].Handle != rootHandle {
		return errors.New("bridge qdisc baseline changed")
	}
	if err = ValidateBridgeRoot(qs[0], index); err != nil {
		return err
	}
	if err = VerifyNoDeviceFilters(index); err != nil {
		return err
	}
	if rootHandle == 0 {
		return AddIFBNetem(index, p, limits, seed, baseline)
	}
	q, err := BuildNetem(index, ownedIFBHandle, p, limits)
	if err != nil {
		return err
	}
	return replaceSeeded(q, seed)
}

// RestoreBridgeNetem replaces a verified owned netem atomically when its
// original root was explicit. The full raw fingerprint must match afterward.
func RestoreBridgeNetem(index int, p domain.Profile, limits domain.Limits, seed uint64, applied, baseline string, rootHandle uint32) error {
	if rootHandle == 0 {
		return RemoveIFBNetem(index, p, limits, seed, applied, baseline)
	}
	current, err := VerifyIFBNetem(index, p, limits, seed)
	if err != nil {
		return err
	}
	if applied == "" || current != applied || baseline == "" || rootHandle&0xffff != 0 || rootHandle == ownedIFBHandle || rootHandle == 0xffff0000 {
		return errors.New("bridge netem or recorded baseline changed")
	}
	q := &netlink.GenericQdisc{QdiscAttrs: netlink.QdiscAttrs{LinkIndex: index, Handle: rootHandle, Parent: netlink.HANDLE_ROOT}, QdiscType: "fq_codel"}
	if err = netlink.QdiscReplace(q); err != nil {
		return fmt.Errorf("restore explicit bridge qdisc: %w", err)
	}
	qs, err := ObserveQdiscs(index)
	if err != nil {
		return err
	}
	if len(qs) != 1 || qs[0].Fingerprint != baseline || qs[0].Handle != rootHandle {
		return errors.New("explicit bridge baseline did not restore")
	}
	return ValidateBridgeRoot(qs[0], index)
}
