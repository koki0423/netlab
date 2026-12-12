//go:build linux

package tc

import (
	"encoding/binary"
	"errors"
	"os"
	"strings"

	"github.com/vishvananda/netlink"
)

// ValidateRestorableRoot admits noqueue and a narrow, unmodified default
// fq_codel. The caller must also preserve and compare its full fingerprint.
func ValidateRestorableRoot(q ObservedQdisc, index int) error {
	if err := ValidateImplicitIFBQdisc(q); err != nil {
		return err
	}
	if q.Kind == "noqueue" {
		return nil
	}
	if err := RequireDefaultFQCodel(); err != nil {
		return err
	}
	link, err := netlink.LinkByIndex(index)
	if err != nil || link.Attrs() == nil || link.Attrs().MTU <= 0 {
		return errors.New("target MTU unavailable")
	}
	return validateDefaultFQCodel(q, link.Attrs().MTU)
}

// ValidateBridgeRoot also accepts an explicitly installed, standard fq_codel.
// Its handle is recorded and restored with a single qdisc replacement.
func ValidateBridgeRoot(q ObservedQdisc, index int) error {
	if q.Handle == 0 {
		return ValidateRestorableRoot(q, index)
	}
	if q.Kind != "fq_codel" || q.Parent != 0xffffffff || q.Handle&0xffff != 0 || q.Handle == ownedIFBHandle || q.Handle == 0xffff0000 || len(q.Unsupported) != 0 {
		return errors.New("unsupported explicit bridge root qdisc")
	}
	link, err := netlink.LinkByIndex(index)
	if err != nil || link.Attrs() == nil || link.Attrs().MTU <= 0 {
		return errors.New("target MTU unavailable")
	}
	q.Handle = 0 // validate the same default options, independent of its handle
	return validateDefaultFQCodel(q, link.Attrs().MTU)
}

// RequireDefaultFQCodel must also be called immediately before deleting an
// owned netem whose recorded baseline is the implicit default fq_codel.
func RequireDefaultFQCodel() error {
	defaultQdisc, err := CurrentDefaultQdisc()
	if err != nil || defaultQdisc != "fq_codel" {
		return errors.New("fq_codel is not the current default qdisc")
	}
	return nil
}

func CurrentDefaultQdisc() (string, error) {
	data, err := os.ReadFile("/proc/sys/net/core/default_qdisc")
	if err != nil {
		return "", err
	}
	value := strings.TrimSpace(string(data))
	if value == "" || len(value) > 64 || strings.ContainsAny(value, " \t\r\n") {
		return "", errors.New("invalid default qdisc")
	}
	return value, nil
}

func validateDefaultFQCodel(q ObservedQdisc, mtu int) error {
	if q.Kind != "fq_codel" || mtu <= 0 {
		return errors.New("default fq_codel and target MTU required")
	}
	if err := ValidateImplicitIFBQdisc(q); err != nil {
		return err
	}
	attrs, err := parseAttributes(q.Options)
	if err != nil {
		return err
	}
	values := make(map[uint16]uint32, len(attrs))
	for _, attr := range attrs {
		values[attr.kind] = binary.NativeEndian.Uint32(attr.value)
	}
	// Missing, extra or modified settings are rejected. target and interval
	// can round down by one microsecond in the kernel's time conversion.
	if len(values) != 8 || (values[1] != 4999 && values[1] != 5000) || values[2] != 10240 ||
		(values[3] != 99999 && values[3] != 100000) || values[4] != 1 || values[5] != 1024 ||
		values[6] != uint32(mtu+14) || values[8] != 64 || values[9] != 32*1024*1024 {
		return errors.New("fq_codel options differ from recognized kernel defaults")
	}
	return nil
}
