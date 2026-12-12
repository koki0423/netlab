//go:build linux

package tc

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netlink/nl"
	"golang.org/x/sys/unix"
)

const ingressPriority = 49152
const matchallPacketCount = 4
const classifierNotInHW = 8

// VerifyNoDeviceFilters checks the supported root and ingress attachment
// points. Unknown filter kinds and chains are rejected without decoding them.
func VerifyNoDeviceFilters(ifindex int) error {
	if ifindex <= 0 {
		return errors.New("invalid filter interface")
	}
	parents := []uint32{0, netlink.HANDLE_ROOT, netlink.MakeHandle(0xffff, 0), netlink.MakeHandle(0xffff, 0xfff2), netlink.MakeHandle(0xffff, 0xfff3)}
	for _, parent := range parents {
		if err := VerifyNoQdiscFilters(ifindex, parent); err != nil {
			return err
		}
	}
	return nil
}

// VerifyOnlyOwnedIngressFilters proves that the entire device filter dump
// contains only the known ingress redirect. A dump requested for a different
// parent may still include ingress filters, so each returned parent is
// checked instead of assuming that the kernel filters the dump by parent.
func VerifyOnlyOwnedIngressFilters(ifindex, targetIndex int, handle uint32, cookie []byte) error {
	if err := VerifyOwnedIngressFilter(ifindex, targetIndex, handle, cookie); err != nil {
		return err
	}
	parents := []uint32{0, netlink.HANDLE_ROOT, netlink.MakeHandle(0xffff, 0), netlink.MakeHandle(0xffff, 0xfff2), netlink.MakeHandle(0xffff, 0xfff3)}
	for _, parent := range parents {
		req := nl.NewNetlinkRequest(unix.RTM_GETTFILTER, unix.NLM_F_DUMP)
		req.AddData(&nl.TcMsg{Family: nl.FAMILY_ALL, Ifindex: int32(ifindex), Parent: parent})
		messages, err := req.Execute(unix.NETLINK_ROUTE, unix.RTM_NEWTFILTER)
		if err != nil {
			return err
		}
		if err = verifyOnlyIngressParents(messages, ifindex); err != nil {
			return err
		}
	}
	// Check the complete redirect after all attachment points have been read.
	return VerifyOwnedIngressFilter(ifindex, targetIndex, handle, cookie)
}

func verifyOnlyIngressParents(messages [][]byte, ifindex int) error {
	if ifindex <= 0 {
		return errors.New("invalid filter interface")
	}
	for _, message := range messages {
		if len(message) < nl.SizeofTcMsg {
			return errors.New("short filter message")
		}
		header := nl.DeserializeTcMsg(message)
		if header.Ifindex != int32(ifindex) || header.Parent != netlink.MakeHandle(0xffff, 0) {
			return errors.New("device has an unrelated filter")
		}
	}
	return nil
}

// VerifyNoQdiscFilters checks every chain attached to the named parent.
func VerifyNoQdiscFilters(ifindex int, parent uint32) error {
	return verifyTreeParent(ifindex, parent, "")
}
func verifyTreeParent(ifindex int, parent uint32, ingress string) error {
	if ifindex <= 0 {
		return errors.New("invalid filter interface")
	}
	req := nl.NewNetlinkRequest(unix.RTM_GETTFILTER, unix.NLM_F_DUMP)
	req.AddData(&nl.TcMsg{Family: nl.FAMILY_ALL, Ifindex: int32(ifindex), Parent: parent})
	messages, err := req.Execute(unix.NETLINK_ROUTE, unix.RTM_NEWTFILTER)
	if err != nil {
		return err
	}
	if ingress != "" {
		return verifyOnlyIngressParents(messages, ifindex)
	}
	for _, message := range messages {
		if len(message) < nl.SizeofTcMsg {
			return errors.New("short filter message")
		}
		if nl.DeserializeTcMsg(message).Ifindex != int32(ifindex) {
			return errors.New("unexpected filter device")
		}
		return errors.New("device has traffic filters")
	}
	return nil
}

// VerifyEmptyIngressFilters refuses even unsupported or incomplete filter
// dumps, so an ingress qdisc containing external configuration is preserved.
func VerifyEmptyIngressFilters(ifindex int) error {
	if ifindex <= 0 {
		return errors.New("invalid filter interface")
	}
	req := nl.NewNetlinkRequest(unix.RTM_GETTFILTER, unix.NLM_F_DUMP)
	req.AddData(&nl.TcMsg{Family: nl.FAMILY_ALL, Ifindex: int32(ifindex), Parent: netlink.MakeHandle(0xffff, 0)})
	messages, err := req.Execute(unix.NETLINK_ROUTE, unix.RTM_NEWTFILTER)
	if err != nil {
		return err
	}
	if len(messages) != 0 {
		return errors.New("ingress filters exist")
	}
	return nil
}

// AddOwnedIngressFilter adds a single software-only matchall redirect with a
// 128-bit ownership cookie. Callers must first persist the cookie and recovery
// record and independently verify the target and existing ingress qdisc.
func AddOwnedIngressFilter(ifindex, targetIndex int, handle uint32, cookie []byte) error {
	if ifindex <= 0 || targetIndex <= 0 || ifindex == targetIndex || handle == 0 || !validIngressCookie(cookie) {
		return errors.New("invalid ingress filter identity")
	}
	req := nl.NewNetlinkRequest(unix.RTM_NEWTFILTER, unix.NLM_F_CREATE|unix.NLM_F_EXCL|unix.NLM_F_ACK)
	req.AddData(&nl.TcMsg{Family: nl.FAMILY_ALL, Ifindex: int32(ifindex), Parent: netlink.MakeHandle(0xffff, 0), Handle: handle, Info: netlink.MakeHandle(ingressPriority, nl.Swap16(unix.ETH_P_ALL))})
	req.AddData(nl.NewRtAttr(nl.TCA_KIND, nl.ZeroTerminated("matchall")))
	options := nl.NewRtAttr(nl.TCA_OPTIONS, nil)
	options.AddRtAttr(nl.TCA_MATCHALL_FLAGS, nl.Uint32Attr(nl.TCA_CLS_FLAGS_SKIP_HW))
	actions := options.AddRtAttr(nl.TCA_MATCHALL_ACT, nil)
	table := actions.AddRtAttr(nl.TCA_ACT_TAB, nil)
	table.AddRtAttr(nl.TCA_ACT_KIND, nl.ZeroTerminated("mirred"))
	table.AddRtAttr(nl.TCA_ACT_COOKIE, append([]byte(nil), cookie...))
	actionOptions := table.AddRtAttr(nl.TCA_ACT_OPTIONS, nil)
	// struct tc_mirred is seven native-endian 32-bit fields. Encode it
	// explicitly instead of relying on unsafe struct serialization.
	mirred := make([]byte, 28)
	binary.NativeEndian.PutUint32(mirred[8:12], uint32(netlink.TC_ACT_STOLEN))
	binary.NativeEndian.PutUint32(mirred[20:24], uint32(netlink.TCA_EGRESS_REDIR))
	binary.NativeEndian.PutUint32(mirred[24:28], uint32(targetIndex))
	actionOptions.AddRtAttr(nl.TCA_MIRRED_PARMS, mirred)
	req.AddData(options)
	_, err := req.Execute(unix.NETLINK_ROUTE, 0)
	return err
}

// VerifyOwnedIngressFilter rejects unknown filters and options rather than
// relying on the high-level netlink decoder, which skips unknown attributes.
func VerifyOwnedIngressFilter(ifindex, targetIndex int, handle uint32, cookie []byte) error {
	if ifindex <= 0 || targetIndex <= 0 || ifindex == targetIndex || handle == 0 || !validIngressCookie(cookie) {
		return errors.New("invalid ingress filter identity")
	}
	req := nl.NewNetlinkRequest(unix.RTM_GETTFILTER, unix.NLM_F_DUMP)
	req.AddData(&nl.TcMsg{Family: nl.FAMILY_ALL, Ifindex: int32(ifindex), Parent: netlink.MakeHandle(0xffff, 0)})
	messages, err := req.Execute(unix.NETLINK_ROUTE, unix.RTM_NEWTFILTER)
	if err != nil {
		return err
	}
	seen := false
	templateSeen := false
	for _, message := range messages {
		if len(message) < nl.SizeofTcMsg {
			return errors.New("short filter message")
		}
		h := nl.DeserializeTcMsg(message)
		if h.Ifindex != int32(ifindex) || h.Parent != netlink.MakeHandle(0xffff, 0) {
			return errors.New("unexpected filter target")
		}
		attrs, e := parseAttributes(message[nl.SizeofTcMsg:])
		if e != nil {
			return e
		}
		kind := ""
		var options []byte
		var haveOptions, haveKind, haveChain bool
		for _, a := range attrs {
			switch a.kind & netlinkAttributeTypeMask {
			case nl.TCA_KIND:
				if haveKind {
					return errors.New("duplicate filter kind")
				}
				haveKind = true
				kind = strings.TrimRight(string(a.value), "\x00")
			case nl.TCA_OPTIONS:
				if haveOptions {
					return errors.New("duplicate filter options")
				}
				haveOptions = true
				options = a.value
			case nl.TCA_CHAIN:
				if haveChain || len(a.value) != 4 || binary.NativeEndian.Uint32(a.value) != 0 {
					return errors.New("unexpected filter chain")
				}
				haveChain = true
			case nl.TCA_STATS, nl.TCA_STATS2, nl.TCA_XSTATS, nl.TCA_PAD:
			default:
				return fmt.Errorf("unsupported filter attribute %d", a.kind)
			}
		}
		if !haveKind || kind != "matchall" {
			return errors.New("unexpected filter kind")
		}
		// Linux emits a classifier header before the detailed entry.
		if !haveOptions && h.Handle == 0 {
			if templateSeen || h.Info != netlink.MakeHandle(ingressPriority, nl.Swap16(unix.ETH_P_ALL)) {
				return errors.New("unexpected classifier header")
			}
			templateSeen = true
			continue
		}
		if seen || !haveOptions || h.Handle != handle || h.Info != netlink.MakeHandle(ingressPriority, nl.Swap16(unix.ETH_P_ALL)) {
			return errors.New("unexpected filter identity")
		}
		if e = verifyRedirectOptions(options, targetIndex, cookie); e != nil {
			return e
		}
		seen = true
	}
	if !seen {
		return errors.New("owned ingress filter is missing")
	}
	return nil
}

func validIngressCookie(cookie []byte) bool {
	if len(cookie) != 16 {
		return false
	}
	for _, v := range cookie {
		if v != 0 {
			return true
		}
	}
	return false
}

// DeleteOwnedIngressFilter refuses to delete a filter unless its complete
// configuration and cookie still match. The caller owns the ingress qdisc.
func DeleteOwnedIngressFilter(ifindex, targetIndex int, handle uint32, cookie []byte) error {
	if err := VerifyOwnedIngressFilter(ifindex, targetIndex, handle, cookie); err != nil {
		return err
	}
	filter := &netlink.MatchAll{FilterAttrs: netlink.FilterAttrs{LinkIndex: ifindex, Parent: netlink.MakeHandle(0xffff, 0), Handle: handle, Priority: ingressPriority, Protocol: unix.ETH_P_ALL}}
	if err := netlink.FilterDel(filter); err != nil {
		return err
	}
	req := nl.NewNetlinkRequest(unix.RTM_GETTFILTER, unix.NLM_F_DUMP)
	req.AddData(&nl.TcMsg{Family: nl.FAMILY_ALL, Ifindex: int32(ifindex), Parent: netlink.MakeHandle(0xffff, 0)})
	messages, err := req.Execute(unix.NETLINK_ROUTE, unix.RTM_NEWTFILTER)
	if err != nil {
		return err
	}
	if len(messages) != 0 {
		return errors.New("ingress filter state is not empty after deletion")
	}
	return nil
}

func verifyRedirectOptions(data []byte, target int, cookie []byte) error {
	attrs, err := parseAttributes(data)
	if err != nil {
		return err
	}
	var actionSeen, flagsSeen, packetsSeen bool
	for _, a := range attrs {
		switch a.kind & netlinkAttributeTypeMask {
		case nl.TCA_MATCHALL_FLAGS:
			if flagsSeen || len(a.value) != 4 {
				return errors.New("invalid classifier flags")
			}
			flagsSeen = true
			flags := binary.NativeEndian.Uint32(a.value)
			if flags&nl.TCA_CLS_FLAGS_SKIP_HW == 0 || flags & ^uint32(nl.TCA_CLS_FLAGS_SKIP_HW|classifierNotInHW) != 0 {
				return errors.New("unsupported classifier flags")
			}
		case matchallPacketCount:
			if packetsSeen || len(a.value) != 8 {
				return errors.New("invalid packet statistics")
			}
			packetsSeen = true
		case nl.TCA_MATCHALL_ACT:
			if actionSeen {
				return errors.New("duplicate classifier action")
			}
			actionSeen = true
			if err = verifyRedirectAction(a.value, target, cookie); err != nil {
				return err
			}
		default:
			return fmt.Errorf("unsupported matchall attribute %d", a.kind)
		}
	}
	if !actionSeen || !flagsSeen {
		return errors.New("classifier action or flags missing")
	}
	return nil
}

func verifyRedirectAction(data []byte, target int, cookie []byte) error {
	tables, err := parseAttributes(data)
	if err != nil {
		return err
	}
	if len(tables) != 1 || tables[0].kind&netlinkAttributeTypeMask != nl.TCA_ACT_TAB {
		return errors.New("unexpected action table")
	}
	attrs, err := parseAttributes(tables[0].value)
	if err != nil {
		return err
	}
	var kindSeen, cookieSeen, optionsSeen, statsSeen, flagsSeen, hwCountSeen bool
	for _, a := range attrs {
		switch a.kind & netlinkAttributeTypeMask {
		case nl.TCA_ACT_KIND:
			if kindSeen || strings.TrimRight(string(a.value), "\x00") != "mirred" {
				return errors.New("unexpected action kind")
			}
			kindSeen = true
		case nl.TCA_ACT_COOKIE:
			if cookieSeen || !bytes.Equal(a.value, cookie) {
				return errors.New("action cookie mismatch")
			}
			cookieSeen = true
		case nl.TCA_ACT_OPTIONS:
			if optionsSeen {
				return errors.New("duplicate action options")
			}
			optionsSeen = true
			if err = verifyMirredOptions(a.value, target); err != nil {
				return err
			}
		case nl.TCA_ACT_STATS:
			if statsSeen {
				return errors.New("duplicate action statistics")
			}
			statsSeen = true
		case nl.TCA_ACT_PAD:
		case nl.TCA_ACT_FLAGS:
			// The kernel reports the software-only action as a bitfield.
			if flagsSeen || len(a.value) != 8 || binary.NativeEndian.Uint32(a.value) != 2 || binary.NativeEndian.Uint32(a.value[4:]) != 2 {
				return errors.New("unsupported action flags")
			}
			flagsSeen = true
		case nl.TCA_ACT_IN_HW_COUNT:
			if hwCountSeen || len(a.value) != 4 || binary.NativeEndian.Uint32(a.value) != 0 {
				return errors.New("action is hardware offloaded")
			}
			hwCountSeen = true
		default:
			return fmt.Errorf("unsupported action attribute %d", a.kind)
		}
	}
	if !kindSeen || !cookieSeen || !optionsSeen {
		return errors.New("action ownership data missing")
	}
	return nil
}

func verifyMirredOptions(data []byte, target int) error {
	attrs, err := parseAttributes(data)
	if err != nil {
		return err
	}
	seen := false
	timestampSeen := false
	for _, a := range attrs {
		switch a.kind & netlinkAttributeTypeMask {
		case nl.TCA_MIRRED_TM:
			if timestampSeen || len(a.value) != 32 {
				return errors.New("invalid action timestamp")
			}
			timestampSeen = true
		case nl.TCA_MIRRED_PARMS:
			if seen || len(a.value) != 28 {
				return errors.New("invalid redirect parameters")
			}
			seen = true
			p := a.value
			if binary.NativeEndian.Uint32(p[4:8]) != 0 || binary.NativeEndian.Uint32(p[8:12]) != uint32(netlink.TC_ACT_STOLEN) || binary.NativeEndian.Uint32(p[12:16]) != 1 || binary.NativeEndian.Uint32(p[16:20]) != 1 || binary.NativeEndian.Uint32(p[20:24]) != uint32(netlink.TCA_EGRESS_REDIR) || binary.NativeEndian.Uint32(p[24:28]) != uint32(target) {
				return errors.New("redirect parameters differ")
			}
		default:
			return fmt.Errorf("unsupported mirred attribute %d", a.kind)
		}
	}
	if !seen {
		return errors.New("redirect parameters missing")
	}
	return nil
}
