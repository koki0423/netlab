//go:build linux

package tc

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/vishvananda/netlink/nl"
	"golang.org/x/sys/unix"
)

// ObservedQdisc preserves a digest of every non-statistical raw attribute,
// including options the high-level netlink library does not decode.
type ObservedQdisc struct {
	Handle      uint32
	Parent      uint32
	Info        uint32
	Kind        string
	Fingerprint string
	Options     []byte
	Unsupported []uint16
}
type rawAttribute struct {
	kind  uint16
	value []byte
}

// ValidateImplicitIFBQdisc accepts only kernel-default root qdiscs whose
// complete options can be fingerprinted. Explicit handles and unknown options
// must not be treated as an implicit baseline.
func ValidateImplicitIFBQdisc(q ObservedQdisc) error {
	if q.Handle != 0 || q.Parent != 0xffffffff || len(q.Unsupported) != 0 {
		return errors.New("unsupported IFB root qdisc")
	}
	switch q.Kind {
	case "noqueue":
		if len(q.Options) != 0 {
			return errors.New("unexpected noqueue options")
		}
		return nil
	case "fq_codel":
		attrs, err := parseAttributes(q.Options)
		if err != nil {
			return err
		}
		seen := map[uint16]bool{}
		for _, attr := range attrs {
			kind := attr.kind & netlinkAttributeTypeMask
			if kind != attr.kind || kind < 1 || kind > 9 || seen[kind] || len(attr.value) != 4 {
				return errors.New("unsupported fq_codel option")
			}
			seen[kind] = true
		}
		if len(attrs) == 0 {
			return errors.New("fq_codel options unavailable")
		}
		return nil
	default:
		return errors.New("unsupported implicit IFB qdisc")
	}
}

// ValidateUnreferencingRoot accepts only understood implicit roots. It does
// not prove the absence of filters; callers must check filters separately.
func ValidateUnreferencingRoot(q ObservedQdisc) error {
	if q.Kind == "noqueue" || q.Kind == "fq_codel" {
		return ValidateImplicitIFBQdisc(q)
	}
	if q.Kind != "pfifo_fast" || q.Handle != 0 || q.Parent != 0xffffffff || len(q.Unsupported) != 0 || len(q.Options) != 20 || binary.NativeEndian.Uint32(q.Options[:4]) != 3 {
		return errors.New("unsupported implicit root qdisc")
	}
	for _, band := range q.Options[4:] {
		if band >= 3 {
			return errors.New("invalid pfifo_fast priority map")
		}
	}
	return nil
}

const netlinkAttributeTypeMask uint16 = 0x3fff

func parseAttributes(data []byte) ([]rawAttribute, error) {
	var attrs []rawAttribute
	for len(data) > 0 {
		if len(data) < 4 {
			return nil, errors.New("truncated netlink attribute header")
		}
		size := int(binary.NativeEndian.Uint16(data))
		kind := binary.NativeEndian.Uint16(data[2:])
		aligned := (size + 3) &^ 3
		if size < 4 || size > len(data) || aligned > len(data) {
			return nil, errors.New("invalid netlink attribute length")
		}
		attrs = append(attrs, rawAttribute{kind: kind, value: append([]byte(nil), data[4:size]...)})
		data = data[aligned:]
	}
	return attrs, nil
}

func fingerprint(index int32, handle, parent, info uint32, attrs []rawAttribute) string {
	filtered := make([]rawAttribute, 0, len(attrs))
	for _, a := range attrs {
		switch a.kind & netlinkAttributeTypeMask {
		case nl.TCA_STATS, nl.TCA_XSTATS, nl.TCA_RATE, nl.TCA_STATS2, nl.TCA_PAD:
			continue
		}
		filtered = append(filtered, a)
	}
	sort.Slice(filtered, func(i, j int) bool {
		if filtered[i].kind != filtered[j].kind {
			return filtered[i].kind < filtered[j].kind
		}
		return bytes.Compare(filtered[i].value, filtered[j].value) < 0
	})
	var b bytes.Buffer
	for _, v := range []uint32{uint32(index), handle, parent, info} {
		_ = binary.Write(&b, binary.BigEndian, v)
	}
	for _, a := range filtered {
		_ = binary.Write(&b, binary.BigEndian, a.kind)
		_ = binary.Write(&b, binary.BigEndian, uint32(len(a.value)))
		_, _ = b.Write(a.value)
	}
	h := sha256.Sum256(b.Bytes())
	return hex.EncodeToString(h[:])
}

// ObserveQdiscs reads raw rtnetlink data and fails closed on incomplete dumps.
func ObserveQdiscs(index int) ([]ObservedQdisc, error) {
	if index <= 0 {
		return nil, errors.New("interface index must be positive")
	}
	req := nl.NewNetlinkRequest(unix.RTM_GETQDISC, unix.NLM_F_DUMP)
	req.AddData(&nl.TcMsg{Family: nl.FAMILY_ALL, Ifindex: int32(index)})
	messages, err := req.Execute(unix.NETLINK_ROUTE, unix.RTM_NEWQDISC)
	if err != nil {
		return nil, fmt.Errorf("qdisc dump: %w", err)
	}
	result := make([]ObservedQdisc, 0, len(messages))
	for _, data := range messages {
		if len(data) < nl.SizeofTcMsg {
			return nil, errors.New("short qdisc message")
		}
		header := nl.DeserializeTcMsg(data)
		if header.Ifindex != int32(index) {
			continue
		}
		parsed, err := parseAttributes(data[nl.SizeofTcMsg:])
		if err != nil {
			return nil, fmt.Errorf("qdisc attributes: %w", err)
		}
		kind := ""
		var options []byte
		var unsupported []uint16
		var kindSeen, optionsSeen bool
		for _, a := range parsed {
			if a.kind == nl.TCA_KIND {
				if kindSeen {
					return nil, errors.New("duplicate qdisc kind")
				}
				kindSeen = true
				kind = strings.TrimRight(string(a.value), "\x00")
			}
			if a.kind&netlinkAttributeTypeMask == nl.TCA_OPTIONS {
				if optionsSeen {
					return nil, errors.New("duplicate qdisc options")
				}
				optionsSeen = true
				options = append([]byte(nil), a.value...)
			}
			switch a.kind & netlinkAttributeTypeMask {
			case nl.TCA_KIND, nl.TCA_OPTIONS, nl.TCA_STATS, nl.TCA_STATS2, nl.TCA_XSTATS, nl.TCA_RATE, nl.TCA_PAD:
			case nl.TCA_HW_OFFLOAD:
				if len(a.value) != 1 {
					unsupported = append(unsupported, a.kind)
					break
				}
				for _, v := range a.value {
					if v != 0 {
						unsupported = append(unsupported, a.kind)
						break
					}
				}
			case nl.TCA_FCNT:
				if len(a.value) != 4 {
					unsupported = append(unsupported, a.kind)
					break
				}
				for _, v := range a.value {
					if v != 0 {
						unsupported = append(unsupported, a.kind)
						break
					}
				}
			default:
				unsupported = append(unsupported, a.kind)
			}
		}
		if kind == "" {
			return nil, errors.New("qdisc kind missing")
		}
		result = append(result, ObservedQdisc{Handle: header.Handle, Parent: header.Parent, Info: header.Info, Kind: kind, Fingerprint: fingerprint(header.Ifindex, header.Handle, header.Parent, header.Info, parsed), Options: options, Unsupported: unsupported})
	}
	sort.Slice(result, func(i, j int) bool {
		if result[i].Parent != result[j].Parent {
			return result[i].Parent < result[j].Parent
		}
		if result[i].Handle != result[j].Handle {
			return result[i].Handle < result[j].Handle
		}
		return result[i].Fingerprint < result[j].Fingerprint
	})
	return result, nil
}
