//go:build linux

package tc

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netlink/nl"
	"golang.org/x/sys/unix"
)

const (
	netemPad       = 9
	netemLatency64 = 10
	netemJitter64  = 11
	netemSeed      = 14
)

// addSeeded is deliberately package-private: callers must separately establish
// target safety, ownership, a durable recovery record and exclusive access.
func addSeeded(q *netlink.Netem, seed uint64) error {
	return modifySeeded(q, seed, true)
}
func replaceSeeded(q *netlink.Netem, seed uint64) error {
	return modifySeededWithFlags(q, seed, unix.NLM_F_CREATE|unix.NLM_F_REPLACE, true)
}
func changeSeeded(q *netlink.Netem, seed uint64) error {
	return modifySeeded(q, seed, false)
}
func modifySeeded(q *netlink.Netem, seed uint64, create bool) error {
	flags := uint16(0)
	if create {
		flags = unix.NLM_F_CREATE | unix.NLM_F_EXCL
	}
	return modifySeededWithFlags(q, seed, flags, create)
}
func modifySeededWithFlags(q *netlink.Netem, seed uint64, extraFlags uint16, create bool) error {
	if q == nil || seed == 0 {
		return errors.New("netem and nonzero recovery seed required")
	}
	flags := unix.NLM_F_ACK | int(extraFlags)
	req := nl.NewNetlinkRequest(unix.RTM_NEWQDISC, flags)
	a := q.Attrs()
	req.AddData(&nl.TcMsg{Family: nl.FAMILY_ALL, Ifindex: int32(a.LinkIndex), Handle: a.Handle, Parent: a.Parent})
	req.AddData(nl.NewRtAttr(nl.TCA_KIND, nl.ZeroTerminated("netem")))
	opt := nl.TcNetemQopt{Latency: q.Latency, Limit: q.Limit, Loss: q.Loss, Gap: q.Gap, Duplicate: q.Duplicate, Jitter: q.Jitter}
	options := nl.NewRtAttr(nl.TCA_OPTIONS, opt.Serialize())
	if q.CorruptProb != 0 || !create {
		v := nl.TcNetemCorrupt{Probability: q.CorruptProb}
		options.AddRtAttr(nl.TCA_NETEM_CORRUPT, v.Serialize())
	}
	if q.ReorderProb != 0 || !create {
		v := nl.TcNetemReorder{Probability: q.ReorderProb}
		options.AddRtAttr(nl.TCA_NETEM_REORDER, v.Serialize())
	}
	if q.Rate64 != 0 || !create {
		r := nl.TcNetemRate{}
		if q.Rate64 >= 1<<32 {
			r.Rate = math.MaxUint32
			options.AddRtAttr(nl.TCA_NETEM_RATE64, nl.Uint64Attr(q.Rate64))
		} else {
			r.Rate = uint32(q.Rate64)
		}
		options.AddRtAttr(nl.TCA_NETEM_RATE, r.Serialize())
	}
	options.AddRtAttr(netemSeed, nl.Uint64Attr(seed))
	req.AddData(options)
	_, err := req.Execute(unix.NETLINK_ROUTE, 0)
	return err
}

// verifySeededOptions fails closed on unsupported or unrecognized parameters.
func verifySeededOptions(data []byte, want *netlink.Netem, seed uint64) error {
	if want == nil || seed == 0 || len(data) < nl.SizeofTcNetemQopt {
		return errors.New("invalid netem observation")
	}
	o := nl.DeserializeTcNetemQopt(data)
	if o.Latency != want.Latency || o.Jitter != want.Jitter || o.Limit != want.Limit || o.Loss != want.Loss || o.Gap != want.Gap || o.Duplicate != want.Duplicate {
		return errors.New("netem base options differ")
	}
	parts, err := parseAttributes(data[nl.SizeofTcNetemQopt:])
	if err != nil {
		return err
	}
	seen := map[uint16]bool{}
	var gotSeed, gotRate64 uint64
	var gotRate32 uint32
	var reorder, corrupt uint32
	for _, part := range parts {
		kind := part.kind & netlinkAttributeTypeMask
		if part.kind != kind {
			return errors.New("unexpected netem attribute flags")
		}
		if seen[kind] && kind != netemPad {
			return errors.New("duplicate netem attribute")
		}
		seen[kind] = true
		v := part.value
		switch kind {
		case netemPad:
			for _, x := range v {
				if x != 0 {
					return errors.New("invalid padding")
				}
			}
		case netemSeed:
			if len(v) != 8 {
				return errors.New("invalid seed length")
			}
			gotSeed = binary.NativeEndian.Uint64(v)
		case nl.TCA_NETEM_CORR:
			if len(v) != 12 || binary.NativeEndian.Uint32(v) != 0 || binary.NativeEndian.Uint32(v[4:]) != 0 || binary.NativeEndian.Uint32(v[8:]) != 0 {
				return errors.New("unsupported correlation")
			}
		case nl.TCA_NETEM_REORDER:
			if len(v) != 8 || binary.NativeEndian.Uint32(v[4:]) != 0 {
				return errors.New("unsupported reorder correlation")
			}
			reorder = binary.NativeEndian.Uint32(v)
		case nl.TCA_NETEM_CORRUPT:
			if len(v) != 8 || binary.NativeEndian.Uint32(v[4:]) != 0 {
				return errors.New("unsupported corruption correlation")
			}
			corrupt = binary.NativeEndian.Uint32(v)
		case nl.TCA_NETEM_RATE:
			if len(v) != 16 || binary.NativeEndian.Uint32(v[4:]) != 0 || binary.NativeEndian.Uint32(v[8:]) != 0 || binary.NativeEndian.Uint32(v[12:]) != 0 {
				return errors.New("unsupported rate overhead")
			}
			gotRate32 = binary.NativeEndian.Uint32(v)
		case nl.TCA_NETEM_RATE64:
			if len(v) != 8 {
				return errors.New("invalid rate64")
			}
			gotRate64 = binary.NativeEndian.Uint64(v)
		case netemLatency64, netemJitter64:
			if len(v) != 8 {
				return errors.New("invalid 64-bit delay")
			}
			ticks := want.Latency
			if kind == netemJitter64 {
				ticks = want.Jitter
			}
			expected := uint64(math.Round(float64(ticks) / netlink.TickInUsec() * 1000))
			if binary.NativeEndian.Uint64(v) != expected {
				return fmt.Errorf("64-bit delay differs: type %d", kind)
			}
		default:
			return fmt.Errorf("unsupported netem attribute %d", kind)
		}
	}
	if !seen[netemSeed] || gotSeed != seed {
		return errors.New("netem recovery seed differs or unsupported")
	}
	if reorder != want.ReorderProb || corrupt != want.CorruptProb {
		return errors.New("netem probability differs")
	}
	if want.Rate64 >= 1<<32 {
		if !seen[nl.TCA_NETEM_RATE64] || gotRate64 != want.Rate64 || gotRate32 != math.MaxUint32 {
			return errors.New("netem rate differs")
		}
	} else if gotRate64 != 0 || uint64(gotRate32) != want.Rate64 {
		return errors.New("netem rate differs")
	}
	return nil
}
