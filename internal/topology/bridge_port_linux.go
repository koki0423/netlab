//go:build linux

package topology

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"sort"
	"time"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netlink/nl"
	"golang.org/x/sys/unix"
	"netlab/internal/tc"
	"netlab/internal/transaction"
)

type bridgePortSpec struct {
	Expected           string   `json:"expected_attachment,omitempty"`
	PreviousIndex      int      `json:"previous_index,omitempty"`
	PreviousDetails    string   `json:"previous_details,omitempty"`
	PreviousBase       string   `json:"previous_base,omitempty"`
	PreviousTarget     string   `json:"previous_target,omitempty"`
	PreviousProvenance string   `json:"previous_provenance,omitempty"`
	PreviousPhysical   bool     `json:"previous_physical,omitempty"`
	PreviousRoot       string   `json:"previous_root,omitempty"`
	Target             string   `json:"target"`
	Index              int      `json:"index"`
	Physical           bool     `json:"physical,omitempty"`
	Provenance         string   `json:"provenance"`
	BootID             string   `json:"boot_id"`
	Bridge             linkSpec `json:"bridge"`
	BridgeBefore       string   `json:"bridge_before,omitempty"`
	BridgeAfter        string   `json:"bridge_after,omitempty"`
	Baseline           string   `json:"baseline"`
	RootQdisc          string   `json:"root_qdisc"`
	RootKind           string   `json:"root_kind,omitempty"`
	RootHandle         uint32   `json:"root_handle,omitempty"`
	RootQueues         int      `json:"root_queues,omitempty"`
	DefaultQdisc       string   `json:"default_qdisc,omitempty"`
	LocalFDB           string   `json:"local_fdb,omitempty"`
	Attached           string   `json:"attached,omitempty"`
}

// BuildBridgePortSteps prepares the ownership and attachment portion of an
// inline bridge. It does not activate the bridge or expose it to clients.
func (b *LinkSteps) BuildBridgePortSteps(ctx context.Context, first, second string) ([]transaction.Step, error) {
	if first == "" || second == "" || first == second {
		return nil, errors.New("two distinct inline ports are required")
	}
	bridge, err := NewLinkStep("bridge")
	if err != nil {
		return nil, err
	}
	a, err := b.NewBridgePortStep(ctx, first, bridge)
	if err != nil {
		return nil, fmt.Errorf("first inline port: %w", err)
	}
	z, err := b.NewBridgePortStep(ctx, second, bridge)
	if err != nil {
		return nil, fmt.Errorf("second inline port: %w", err)
	}
	as, err := parseBridgePortStep(a)
	if err != nil {
		return nil, err
	}
	zs, err := parseBridgePortStep(z)
	if err != nil {
		return nil, err
	}
	if as.Index == zs.Index {
		return nil, errors.New("inline ports resolve to the same interface")
	}
	al, err := netlink.LinkByIndex(as.Index)
	if err != nil {
		return nil, err
	}
	zl, err := netlink.LinkByIndex(zs.Index)
	if err != nil {
		return nil, err
	}
	if al.Attrs() == nil || zl.Attrs() == nil || bytes.Equal(al.Attrs().HardwareAddr, zl.Attrs().HardwareAddr) {
		return nil, errors.New("inline port identities are ambiguous")
	}
	// Bridging the two ends of one veth pair creates a local forwarding loop.
	if al.Type() == "veth" && zl.Type() == "veth" && al.Attrs().ParentIndex == zs.Index && zl.Attrs().ParentIndex == as.Index {
		return nil, errors.New("inline ports must not be veth peers")
	}
	// Configure the new bridge conservatively before recording its fingerprint.
	// The kernel otherwise lowers its GSO limits when a physical port with a
	// smaller TSO limit is attached, making a legitimate change look external.
	bridgeSpec, err := parseLinkStep(bridge)
	if err != nil {
		return nil, err
	}
	bridgeSpec.GSOMaxSize, bridgeSpec.GSOMaxSegs = 65536, 65535
	for _, port := range []netlink.Link{al, zl} {
		attrs := port.Attrs()
		if attrs.TSOMaxSize == 0 || attrs.TSOMaxSegs == 0 {
			return nil, errors.New("bridge port TSO limits unavailable")
		}
		if attrs.TSOMaxSize < bridgeSpec.GSOMaxSize {
			bridgeSpec.GSOMaxSize = attrs.TSOMaxSize
		}
		if attrs.TSOMaxSegs < bridgeSpec.GSOMaxSegs {
			bridgeSpec.GSOMaxSegs = attrs.TSOMaxSegs
		}
	}
	if err = planBridgeProof(ctx, &bridgeSpec, &as, &zs, al, zl); err != nil {
		return nil, fmt.Errorf("prepare bridge recovery: %w", err)
	}
	bridge.Data, err = json.Marshal(bridgeSpec)
	if err != nil {
		return nil, err
	}
	as.Bridge, zs.Bridge = bridgeSpec, bridgeSpec
	a.Data, err = json.Marshal(as)
	if err != nil {
		return nil, err
	}
	z.Data, err = json.Marshal(zs)
	if err != nil {
		return nil, err
	}
	return []transaction.Step{bridge, a, z}, nil
}

// NewBridgePortStep accepts explicitly guarded and identifiable data ports.
func (b *LinkSteps) NewBridgePortStep(ctx context.Context, target string, bridge transaction.Step) (transaction.Step, error) {
	if b == nil || b.PortGuard == nil || target == "" {
		return transaction.Step{}, errors.New("inline port guard required")
	}
	br, err := parseLinkStep(bridge)
	if err != nil {
		return transaction.Step{}, err
	}
	if br.Kind != "bridge" {
		return transaction.Step{}, errors.New("bridge required")
	}
	id, err := b.PortGuard(ctx, target, 0)
	if err != nil {
		return transaction.Step{}, err
	}
	if id.ID != target || id.Index <= 0 || (id.Physical && id.Provenance == "") {
		return transaction.Step{}, errors.New("inline port identity is not verified")
	}
	port, err := netlink.LinkByIndex(id.Index)
	if err != nil {
		return transaction.Step{}, err
	}
	base, _, err := bridgePortFingerprint(port)
	if err != nil {
		return transaction.Step{}, err
	}
	qdisc, err := portQdiscFingerprint(id.Index)
	if err != nil {
		return transaction.Step{}, err
	}
	rootKind := "none"
	var rootHandle uint32
	qs, err := tc.ObserveQdiscs(id.Index)
	if err != nil {
		return transaction.Step{}, err
	}
	rootQueues := 0
	treeRoot := false
	for _, q := range qs {
		if q.Parent == netlink.HANDLE_ROOT && (q.Kind == "pfifo_fast" || q.Kind == "mq") {
			treeRoot = true
		}
	}
	if treeRoot {
		tree, e := tc.ObserveBridgeTree(id.Index)
		if e != nil {
			return transaction.Step{}, fmt.Errorf("observe port qdisc tree: %w", e)
		}
		if tree.Fingerprint != qdisc {
			return transaction.Step{}, transaction.ErrConflict
		}
		rootKind, rootQueues = tree.Kind, tree.Queues
	} else if len(qs) == 1 {
		if qs[0].Fingerprint != qdisc {
			return transaction.Step{}, transaction.ErrConflict
		}
		rootKind = qs[0].Kind
		rootHandle = qs[0].Handle
	} else if len(qs) != 0 {
		return transaction.Step{}, transaction.ErrConflict
	}
	localFDB, err := bridgePortLocalFDB(id.Index)
	if err != nil {
		return transaction.Step{}, err
	}
	// The kernel or a network manager can remove existing multicast entries
	// on detach without recreating them. Do not touch such a port.
	if localFDB != "" {
		return transaction.Step{}, errors.New("port has existing multicast entries that cannot be safely restored")
	}
	boot, err := currentBootID()
	if err != nil {
		return transaction.Step{}, err
	}
	defaultQdisc := ""
	if id.Physical || rootKind == "mq" {
		defaultQdisc, err = tc.CurrentDefaultQdisc()
		if err != nil {
			return transaction.Step{}, err
		}
	}
	if rootKind == "mq" && defaultQdisc != "fq_codel" && defaultQdisc != "pfifo_fast" {
		return transaction.Step{}, errors.New("mq restoration requires supported default qdisc")
	}
	s := bridgePortSpec{Target: target, Index: id.Index, Physical: id.Physical, Provenance: id.Provenance, BootID: boot, Bridge: br, Baseline: base, RootQdisc: qdisc, RootKind: rootKind, RootHandle: rootHandle, RootQueues: rootQueues, DefaultQdisc: defaultQdisc, LocalFDB: localFDB}
	data, err := json.Marshal(s)
	if err != nil {
		return transaction.Step{}, err
	}
	return transaction.Step{Kind: bridgePortKind, Data: data}, nil
}

func parseBridgePortStep(step transaction.Step) (bridgePortSpec, error) {
	var s bridgePortSpec
	if step.Kind != bridgePortKind {
		return s, errors.New("unsupported bridge port step")
	}
	dec := json.NewDecoder(bytes.NewReader(step.Data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&s); err != nil {
		return s, err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		if err == nil {
			return s, errors.New("trailing bridge port data")
		}
		return s, err
	}
	if s.Target == "" || len(s.Target) > 256 || s.Index <= 0 || len(s.Provenance) > 4096 || len(s.LocalFDB) > 2048 || (s.Physical && s.Provenance == "") {
		return s, errors.New("invalid bridge port identity")
	}
	for _, fp := range []string{s.Baseline, s.Attached, s.BridgeBefore, s.BridgeAfter, s.Expected, s.PreviousDetails, s.PreviousBase} {
		if fp != "" {
			if len(fp) != 64 {
				return s, errors.New("invalid port fingerprint")
			}
			if _, err := hex.DecodeString(fp); err != nil {
				return s, err
			}
		}
	}
	if s.Baseline == "" || (s.RootQdisc != "none" && len(s.RootQdisc) != 64) {
		return s, errors.New("port baseline missing")
	}
	if s.RootKind != "" && s.RootKind != "none" && s.RootKind != "noqueue" && s.RootKind != "fq_codel" && s.RootKind != "pfifo_fast" && s.RootKind != "mq" {
		return s, errors.New("unsupported port root baseline")
	}
	if s.RootHandle != 0 && (s.RootKind != "fq_codel" || s.RootHandle&0xffff != 0 || s.RootHandle == 0xca010000 || s.RootHandle == 0xffff0000) {
		return s, errors.New("unsupported explicit port root handle")
	}
	if (s.RootKind == "mq" && (s.RootQueues < 1 || s.RootQueues > 1024 || (s.DefaultQdisc != "fq_codel" && s.DefaultQdisc != "pfifo_fast"))) || (s.RootKind != "mq" && s.RootQueues != 0) {
		return s, errors.New("invalid port qdisc queue count")
	}
	if len(s.DefaultQdisc) > 64 || (s.Physical && (s.RootKind == "" || s.DefaultQdisc == "")) || (s.RootKind == "none" && s.RootQdisc != "none") || (s.RootKind != "" && s.RootKind != "none" && s.RootQdisc == "none") {
		return s, errors.New("inconsistent port root baseline")
	}
	if s.RootQdisc != "none" {
		if _, err := hex.DecodeString(s.RootQdisc); err != nil {
			return s, err
		}
	}
	data, err := json.Marshal(s.Bridge)
	if err != nil {
		return s, err
	}
	br, err := parseLinkStep(transaction.Step{Kind: createLinkKind, Data: data})
	if err != nil {
		return s, err
	}
	if br.Kind != "bridge" {
		return s, errors.New("invalid bridge identity")
	}
	boot, err := currentBootID()
	if err != nil {
		return s, err
	}
	if s.BootID != boot {
		return s, errors.New("port boot identity changed")
	}
	return s, nil
}

func portQdiscFingerprint(index int) (string, error) {
	qs, err := tc.ObserveQdiscs(index)
	if err != nil {
		return "", err
	}
	if len(qs) == 0 {
		return "none", nil
	}
	for _, q := range qs {
		if q.Parent == netlink.HANDLE_ROOT && (q.Kind == "pfifo_fast" || q.Kind == "mq") {
			tree, err := tc.ObserveBridgeTree(index)
			if err != nil {
				return "", fmt.Errorf("%w: interface %d qdisc tree: %v", transaction.ErrConflict, index, err)
			}
			return tree.Fingerprint, nil
		}
	}
	if len(qs) != 1 {
		return "", fmt.Errorf("%w: interface %d has unsupported qdisc tree with %d entries", transaction.ErrConflict, index, len(qs))
	}
	if err := tc.ValidateBridgeRoot(qs[0], index); err != nil {
		return "", fmt.Errorf("%w: interface %d has unsupported %s root qdisc: %v", transaction.ErrConflict, index, qs[0].Kind, err)
	}
	if err = tc.VerifyNoDeviceFilters(index); err != nil {
		return "", err
	}
	return qs[0].Fingerprint, nil
}

// bridgePortFingerprint keeps all unrecognized link attributes. Only the
// expected master/slave attributes are split out of the baseline.
func bridgePortFingerprint(link netlink.Link) (string, string, error) {
	return portFingerprintWithCost(link, 0)
}
func portFingerprintWithCost(link netlink.Link, cost uint32) (string, string, error) {
	a := link.Attrs()
	if a == nil {
		return "", "", errors.New("port attributes missing")
	}
	req := nl.NewNetlinkRequest(unix.RTM_GETLINK, unix.NLM_F_REQUEST)
	msg := nl.NewIfInfomsg(unix.AF_UNSPEC)
	msg.Index = int32(a.Index)
	req.AddData(msg)
	messages, err := req.Execute(unix.NETLINK_ROUTE, unix.RTM_NEWLINK)
	if err != nil {
		return "", "", err
	}
	if len(messages) != 1 || len(messages[0]) < unix.SizeofIfInfomsg {
		return "", "", errors.New("unexpected port response")
	}
	header := nl.DeserializeIfInfomsg(messages[0])
	if header.Index != int32(a.Index) {
		return "", "", transaction.ErrConflict
	}
	attrs, err := nl.ParseRouteAttr(messages[0][unix.SizeofIfInfomsg:])
	if err != nil {
		return "", "", err
	}
	var base, details []string
	nameSeen, macSeen, promiscSeen, allmultiSeen := false, false, false, false
	var promiscuity, allmulti uint32
	for _, attr := range attrs {
		kind := attr.Attr.Type & 0x3fff
		switch kind {
		case unix.IFLA_IFNAME:
			if nameSeen || string(bytes.TrimRight(attr.Value, "\x00")) != a.Name {
				return "", "", transaction.ErrConflict
			}
			nameSeen = true
		case unix.IFLA_ADDRESS:
			if macSeen || !bytes.Equal(attr.Value, a.HardwareAddr) {
				return "", "", transaction.ErrConflict
			}
			macSeen = true
		case unix.IFLA_PROMISCUITY:
			if promiscSeen || len(attr.Value) != 4 {
				return "", "", transaction.ErrConflict
			}
			promiscSeen = true
			promiscuity = binary.NativeEndian.Uint32(attr.Value)
		case unix.IFLA_ALLMULTI:
			if allmultiSeen || len(attr.Value) != 4 {
				return "", "", transaction.ErrConflict
			}
			allmultiSeen = true
			allmulti = binary.NativeEndian.Uint32(attr.Value)
		}
		switch kind {
		case unix.IFLA_STATS, unix.IFLA_STATS64, unix.IFLA_MASTER, unix.IFLA_QDISC, unix.IFLA_PROMISCUITY, unix.IFLA_ALLMULTI:
			continue
		case unix.IFLA_PROTINFO:
			details = append(details, fmt.Sprintf("%04x:%x", attr.Attr.Type, attr.Value))
			continue
		case unix.IFLA_AF_SPEC:
			stable, e := stableAFSpec(attr.Value)
			if e != nil {
				return "", "", e
			}
			base = append(base, fmt.Sprintf("%04x:%s", attr.Attr.Type, stable))
			continue
		case unix.IFLA_LINKINFO:
			nested, e := nl.ParseRouteAttr(attr.Value)
			if e != nil {
				return "", "", e
			}
			for _, item := range nested {
				if cost != 0 && item.Attr.Type&0x3fff == nl.IFLA_INFO_SLAVE_DATA {
					attrs, e := nl.ParseRouteAttr(item.Value)
					if e != nil {
						return "", "", e
					}
					found := false
					for _, v := range attrs {
						if v.Attr.Type&0x3fff == unix.IFLA_BRPORT_COST {
							if found || len(v.Value) != 4 {
								return "", "", transaction.ErrConflict
							}
							binary.NativeEndian.PutUint32(v.Value, cost)
							found = true
						}
					}
					if !found {
						return "", "", errors.New("template lacks bridge port cost")
					}
				}
				entry := fmt.Sprintf("%04x:%x", item.Attr.Type, item.Value)
				if item.Attr.Type&0x3fff == nl.IFLA_INFO_SLAVE_KIND || item.Attr.Type&0x3fff == nl.IFLA_INFO_SLAVE_DATA {
					details = append(details, entry)
				} else {
					base = append(base, entry)
				}
			}
			continue
		default:
			base = append(base, fmt.Sprintf("%04x:%x", attr.Attr.Type, attr.Value))
		}
	}
	if !nameSeen || !macSeen || !promiscSeen || !allmultiSeen {
		return "", "", errors.New("port identity attributes missing")
	}
	want := uint32(0)
	if a.MasterIndex != 0 {
		want = 1
	}
	if promiscuity != want || allmulti != want {
		return "", "", fmt.Errorf("%w: port multicast or promiscuity differs", transaction.ErrConflict)
	}
	sort.Strings(base)
	sort.Strings(details)
	data, err := json.Marshal(struct {
		Index      int
		Flags      uint32
		Attributes []string
	}{a.Index, header.Flags &^ (unix.IFF_SLAVE | unix.IFF_PROMISC | unix.IFF_ALLMULTI), base})
	if err != nil {
		return "", "", err
	}
	h := sha256.Sum256(data)
	detailData, err := json.Marshal(details)
	if err != nil {
		return "", "", err
	}
	d := sha256.Sum256(detailData)
	return hex.EncodeToString(h[:]), hex.EncodeToString(d[:]), nil
}

type observedBridgePort struct {
	Attached          bool
	Details           string
	BridgeFingerprint string
}

func (b *LinkSteps) bridgePortState(ctx context.Context, s bridgePortSpec) (observedBridgePort, error) {
	if b == nil || b.PortGuard == nil || s.Bridge.Fingerprint == "" {
		return observedBridgePort{}, errors.New("bridge port dependencies unavailable")
	}
	bridge, err := netlink.LinkByName(s.Bridge.Name)
	if err != nil {
		return observedBridgePort{}, err
	}
	ba := bridge.Attrs()
	if ba == nil || bridge.Type() != "bridge" || ba.Alias != s.Bridge.Alias || ba.HardwareAddr.String() != s.Bridge.MAC {
		return observedBridgePort{}, fmt.Errorf("%w: bridge identity changed", transaction.ErrConflict)
	}
	bridgeFP, err := linkFingerprint(bridge)
	if err != nil {
		return observedBridgePort{}, err
	}
	stableFP, err := bridgeStableFingerprint(bridge, s.Bridge)
	if err != nil {
		return observedBridgePort{}, err
	}
	if s.Bridge.StableFingerprint == "" || stableFP != s.Bridge.StableFingerprint {
		return observedBridgePort{}, fmt.Errorf("%w: bridge configuration changed", transaction.ErrConflict)
	}
	port, err := netlink.LinkByIndex(s.Index)
	if err != nil {
		return observedBridgePort{}, err
	}
	master := port.Attrs().MasterIndex
	if master != 0 && master != ba.Index {
		return observedBridgePort{}, fmt.Errorf("%w: port master changed", transaction.ErrConflict)
	}
	if master == 0 && (s.BridgeBefore == "" || bridgeFP != s.BridgeBefore) {
		return observedBridgePort{}, fmt.Errorf("%w: bridge before state changed", transaction.ErrConflict)
	}
	if master != 0 && s.BridgeAfter != "" && bridgeFP != s.BridgeAfter {
		return observedBridgePort{}, fmt.Errorf("%w: bridge after state changed", transaction.ErrConflict)
	}
	id, err := b.PortGuard(ctx, s.Target, master)
	if err != nil {
		return observedBridgePort{}, err
	}
	if id.ID != s.Target || id.Index != s.Index || id.Physical != s.Physical || id.Provenance != s.Provenance {
		return observedBridgePort{}, fmt.Errorf("%w: port identity changed", transaction.ErrConflict)
	}
	if s.DefaultQdisc != "" {
		current, e := tc.CurrentDefaultQdisc()
		if e != nil || current != s.DefaultQdisc {
			return observedBridgePort{}, fmt.Errorf("%w: default qdisc changed", transaction.ErrConflict)
		}
	}
	base, details, err := bridgePortFingerprint(port)
	if err != nil {
		return observedBridgePort{}, err
	}
	if base != s.Baseline {
		return observedBridgePort{}, fmt.Errorf("%w: port fingerprint changed", transaction.ErrConflict)
	}
	neighbors, err := netlink.NeighList(s.Index, unix.AF_BRIDGE)
	if err != nil {
		return observedBridgePort{}, err
	}
	if !onlyExpectedBridgePortNeighbors(neighbors, s.Index, master, port.Attrs().HardwareAddr, port.Attrs().Flags&net.FlagUp != 0, false, s.LocalFDB) {
		return observedBridgePort{}, fmt.Errorf("%w: port forwarding entries changed", transaction.ErrConflict)
	}
	qdisc, err := portQdiscFingerprint(s.Index)
	if err != nil {
		return observedBridgePort{}, err
	}
	if qdisc != s.RootQdisc {
		return observedBridgePort{}, fmt.Errorf("%w: port qdisc changed", transaction.ErrConflict)
	}
	return observedBridgePort{Attached: master == ba.Index, Details: details, BridgeFingerprint: bridgeFP}, nil
}
func (b *LinkSteps) inspectBridgePortStep(ctx context.Context, step transaction.Step) (transaction.StepState, error) {
	s, err := parseBridgePortStep(step)
	if err != nil {
		return transaction.StepConflict, err
	}
	observed, err := b.bridgePortState(ctx, s)
	if err != nil {
		return transaction.StepConflict, err
	}
	if !observed.Attached {
		return transaction.StepBefore, nil
	}
	if s.Attached == "" && s.BridgeAfter == "" && s.Expected != "" && s.Bridge.PlannedIndex != 0 {
		if observed.Details != s.Expected {
			return transaction.StepConflict, fmt.Errorf("%w: unexpected bridge port attributes", transaction.ErrConflict)
		}
		if err = b.verifyPlannedMembers(ctx, s); err != nil {
			return transaction.StepConflict, err
		}
		return transaction.StepAfter, nil
	}
	if s.Attached == "" || s.BridgeAfter == "" {
		return transaction.StepConflict, fmt.Errorf("%w: bridge port attachment result was not recorded", transaction.ErrConflict)
	}
	if s.Attached != observed.Details {
		return transaction.StepConflict, nil
	}
	return transaction.StepAfter, nil
}

// VerifyBridgePortBaseline verifies a detached original port even after the
// scenario-owned bridge itself has been removed.
func (b *LinkSteps) VerifyBridgePortBaseline(ctx context.Context, step transaction.Step) error {
	s, err := parseBridgePortStep(step)
	if err != nil {
		return err
	}
	if b == nil || b.PortGuard == nil {
		return errors.New("inline port guard required")
	}
	id, err := b.PortGuard(ctx, s.Target, 0)
	if err != nil {
		return err
	}
	if id.ID != s.Target || id.Index != s.Index || id.Physical != s.Physical || id.Provenance != s.Provenance {
		return transaction.ErrConflict
	}
	port, err := netlink.LinkByIndex(s.Index)
	if err != nil {
		return err
	}
	if port.Attrs() == nil || port.Attrs().MasterIndex != 0 {
		return transaction.ErrConflict
	}
	if s.DefaultQdisc != "" {
		current, e := tc.CurrentDefaultQdisc()
		if e != nil || current != s.DefaultQdisc {
			return transaction.ErrConflict
		}
	}
	base, _, err := bridgePortFingerprint(port)
	if err != nil {
		return err
	}
	if base != s.Baseline {
		return transaction.ErrConflict
	}
	neighbors, err := netlink.NeighList(s.Index, unix.AF_BRIDGE)
	if err != nil {
		return err
	}
	if !onlyExpectedBridgePortNeighbors(neighbors, s.Index, 0, port.Attrs().HardwareAddr, port.Attrs().Flags&net.FlagUp != 0, false, s.LocalFDB) {
		return transaction.ErrConflict
	}
	qdisc, err := portQdiscFingerprint(s.Index)
	if err != nil {
		return err
	}
	if qdisc != s.RootQdisc {
		return transaction.ErrConflict
	}
	return nil
}
func (b *LinkSteps) applyBridgePortStep(ctx context.Context, step transaction.Step) error {
	s, err := parseBridgePortStep(step)
	if err != nil {
		return err
	}
	state, err := b.inspectBridgePortStep(ctx, step)
	if err != nil {
		return err
	}
	if state != transaction.StepBefore {
		return transaction.ErrConflict
	}
	port, err := netlink.LinkByIndex(s.Index)
	if err != nil {
		return err
	}
	bridge, err := netlink.LinkByName(s.Bridge.Name)
	if err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	return netlink.LinkSetMaster(port, bridge)
}
func (b *LinkSteps) captureBridgePortStep(ctx context.Context, step transaction.Step) (transaction.Step, error) {
	s, err := parseBridgePortStep(step)
	if err != nil {
		return step, err
	}
	if s.Attached != "" {
		return step, errors.New("bridge port already captured")
	}
	observed, err := b.bridgePortState(ctx, s)
	if err != nil {
		return step, err
	}
	if !observed.Attached {
		return step, transaction.ErrConflict
	}
	s.Attached = observed.Details
	s.BridgeAfter = observed.BridgeFingerprint
	step.Data, err = json.Marshal(s)
	return step, err
}

func bindBridgePortSteps(index int, steps []transaction.Step) ([]transaction.Step, error) {
	if steps[index].Kind != bridgePortKind {
		return steps, nil
	}
	current, err := parseBridgePortStep(steps[index])
	if err != nil {
		return nil, err
	}
	if current.Attached == "" || current.BridgeAfter == "" {
		return nil, errors.New("captured bridge port state missing")
	}
	for i := index + 1; i < len(steps); i++ {
		if steps[i].Kind != bridgePortKind {
			continue
		}
		next, e := parseBridgePortStep(steps[i])
		if e != nil {
			return nil, e
		}
		if next.Bridge.Alias != current.Bridge.Alias {
			continue
		}
		if next.Bridge != current.Bridge || next.BridgeBefore != current.BridgeBefore || next.BridgeAfter != "" || next.Attached != "" {
			return nil, transaction.ErrConflict
		}
		next.BridgeBefore = current.BridgeAfter
		steps[i].Data, e = json.Marshal(next)
		if e != nil {
			return nil, e
		}
	}
	return steps, nil
}

// Port removal can change bridge-derived TSO limits. Record the new observed
// bridge state before continuing, but only if its configuration is unchanged.
func (b *LinkSteps) captureBridgePortUndo(ctx context.Context, index int, steps []transaction.Step) ([]transaction.Step, error) {
	s, err := parseBridgePortStep(steps[index])
	if err != nil {
		return nil, err
	}
	bridge, err := netlink.LinkByName(s.Bridge.Name)
	if err != nil {
		return nil, err
	}
	if bridge.Attrs() == nil || bridge.Type() != "bridge" || bridge.Attrs().Alias != s.Bridge.Alias || bridge.Attrs().HardwareAddr.String() != s.Bridge.MAC {
		return nil, transaction.ErrConflict
	}
	stable, err := bridgeStableFingerprint(bridge, s.Bridge)
	if err != nil {
		return nil, err
	}
	if stable != s.Bridge.StableFingerprint {
		return nil, transaction.ErrConflict
	}
	current, err := linkFingerprint(bridge)
	if err != nil {
		return nil, err
	}
	updated := s
	updated.BridgeBefore = current
	observed, err := b.bridgePortState(ctx, updated)
	if err != nil {
		return nil, err
	}
	if observed.Attached {
		return nil, transaction.ErrConflict
	}
	found := false
	for i := index - 1; i >= 0; i-- {
		switch steps[i].Kind {
		case bridgePortKind:
			prev, e := parseBridgePortStep(steps[i])
			if e != nil {
				return nil, e
			}
			if prev.Bridge.Alias != s.Bridge.Alias {
				continue
			}
			if prev.Bridge != s.Bridge || prev.Attached == "" || prev.BridgeAfter == "" {
				return nil, transaction.ErrConflict
			}
			prev.BridgeAfter = current
			steps[i].Data, e = json.Marshal(prev)
			if e != nil {
				return nil, e
			}
			found = true
		case createLinkKind:
			br, e := parseLinkStep(steps[i])
			if e != nil {
				return nil, e
			}
			if br.Alias != s.Bridge.Alias {
				continue
			}
			if br != s.Bridge {
				return nil, transaction.ErrConflict
			}
			br.Fingerprint = current
			steps[i].Data, e = json.Marshal(br)
			if e != nil {
				return nil, e
			}
			found = true
		}
		if found {
			break
		}
	}
	if !found {
		return nil, errors.New("bridge creation record missing")
	}
	steps[index].Data, err = json.Marshal(updated)
	if err != nil {
		return nil, err
	}
	return steps, nil
}
func (b *LinkSteps) undoBridgePortStep(ctx context.Context, step transaction.Step) error {
	s, err := parseBridgePortStep(step)
	if err != nil {
		return err
	}
	state, err := b.inspectBridgePortStep(ctx, step)
	if err != nil {
		return err
	}
	if state != transaction.StepAfter {
		return transaction.ErrConflict
	}
	port, err := netlink.LinkByIndex(s.Index)
	if err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	if err = netlink.LinkSetNoMaster(port); err != nil {
		return err
	}
	// Some drivers and network managers briefly remove local multicast
	// memberships during detach and restore them asynchronously. Do not
	// advance recovery until the exact recorded local entries reappear.
	timer := time.NewTimer(3 * time.Second)
	defer timer.Stop()
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		neighbors, e := netlink.NeighList(s.Index, unix.AF_BRIDGE)
		if e != nil {
			return e
		}
		if onlyExpectedBridgePortNeighbors(neighbors, s.Index, 0, port.Attrs().HardwareAddr, port.Attrs().Flags&net.FlagUp != 0, false, s.LocalFDB) {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			return fmt.Errorf("%w: port multicast entries did not restore", transaction.ErrConflict)
		case <-ticker.C:
		}
	}
}
