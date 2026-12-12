//go:build linux

package topology

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"sort"
	"strings"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netlink/nl"
	"golang.org/x/sys/unix"
	"netlab/internal/agent"
	"netlab/internal/tc"
	"netlab/internal/transaction"
)

const bridgeActivationKind = "set_owned_bridge_up"

type bridgeActivationSpec struct {
	First              bridgePortSpec `json:"first"`
	Second             bridgePortSpec `json:"second"`
	StableFingerprint  string         `json:"stable_fingerprint,omitempty"`
	ActiveFingerprint  string         `json:"active_fingerprint,omitempty"`
	FirstPortStable    string         `json:"first_port_stable,omitempty"`
	SecondPortStable   string         `json:"second_port_stable,omitempty"`
	RecoverInterrupted bool           `json:"recover_interrupted,omitempty"`
}

// NewBridgeActivationStep is internal: forwarding and complete topology
// verification must be implemented before this can be exposed to clients.
func NewBridgeActivationStep(first, second transaction.Step) (transaction.Step, error) {
	a, err := parseBridgePortStep(first)
	if err != nil {
		return transaction.Step{}, err
	}
	b, err := parseBridgePortStep(second)
	if err != nil {
		return transaction.Step{}, err
	}
	if a.Index == b.Index || a.Target == b.Target || a.Bridge.Alias != b.Bridge.Alias {
		return transaction.Step{}, errors.New("two distinct ports on one bridge are required")
	}
	data, err := json.Marshal(bridgeActivationSpec{First: a, Second: b, RecoverInterrupted: true})
	return transaction.Step{Kind: bridgeActivationKind, Data: data}, err
}

func parseBridgeActivationStep(step transaction.Step) (bridgeActivationSpec, error) {
	var s bridgeActivationSpec
	if step.Kind != bridgeActivationKind {
		return s, errors.New("unsupported bridge activation")
	}
	dec := json.NewDecoder(bytes.NewReader(step.Data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&s); err != nil {
		return s, err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return s, errors.New("trailing bridge activation data")
	}
	for _, port := range []bridgePortSpec{s.First, s.Second} {
		data, err := json.Marshal(port)
		if err != nil {
			return s, err
		}
		if _, err = parseBridgePortStep(transaction.Step{Kind: bridgePortKind, Data: data}); err != nil {
			return s, err
		}
	}
	if s.First.Index == s.Second.Index || s.First.Target == s.Second.Target || s.First.Bridge.Alias != s.Second.Bridge.Alias {
		return s, errors.New("invalid bridge activation ports")
	}
	for _, fp := range []string{s.StableFingerprint, s.ActiveFingerprint, s.FirstPortStable, s.SecondPortStable} {
		if fp != "" {
			if len(fp) != 64 {
				return s, errors.New("invalid bridge activation fingerprint")
			}
			if _, err := hex.DecodeString(fp); err != nil {
				return s, err
			}
		}
	}
	return s, nil
}

func samePortPlan(a, b bridgePortSpec) bool {
	return a.Target == b.Target && a.Index == b.Index && a.Physical == b.Physical && a.Provenance == b.Provenance && a.BootID == b.BootID && a.Baseline == b.Baseline && a.RootQdisc == b.RootQdisc && a.RootKind == b.RootKind && a.RootHandle == b.RootHandle && a.RootQueues == b.RootQueues && a.DefaultQdisc == b.DefaultQdisc && a.LocalFDB == b.LocalFDB && a.Bridge.Name == b.Bridge.Name && a.Bridge.MAC == b.Bridge.MAC && a.Bridge.Alias == b.Bridge.Alias && a.Bridge.BootID == b.Bridge.BootID && a.Bridge.Kind == b.Bridge.Kind && a.Bridge.GSOMaxSize == b.Bridge.GSOMaxSize && a.Bridge.GSOMaxSegs == b.Bridge.GSOMaxSegs
}

// The forwarding state and timers are kernel-controlled when STP is off.
// Everything else, including unknown slave attributes, remains in the hash.
func bridgePortActivationFingerprint(link netlink.Link) (string, uint8, error) {
	if link == nil || link.Attrs() == nil {
		return "", 0, errors.New("port attributes missing")
	}
	req := nl.NewNetlinkRequest(unix.RTM_GETLINK, unix.NLM_F_REQUEST)
	msg := nl.NewIfInfomsg(unix.AF_UNSPEC)
	msg.Index = int32(link.Attrs().Index)
	req.AddData(msg)
	messages, err := req.Execute(unix.NETLINK_ROUTE, unix.RTM_NEWLINK)
	if err != nil {
		return "", 0, err
	}
	if len(messages) != 1 || len(messages[0]) < unix.SizeofIfInfomsg || nl.DeserializeIfInfomsg(messages[0]).Index != msg.Index {
		return "", 0, transaction.ErrConflict
	}
	attrs, err := nl.ParseRouteAttr(messages[0][unix.SizeofIfInfomsg:])
	if err != nil {
		return "", 0, err
	}
	var entries []string
	var state uint8
	dataSeen, stateSeen, kindSeen := false, false, false
	for _, attr := range attrs {
		if attr.Attr.Type&0x3fff != unix.IFLA_LINKINFO {
			continue
		}
		info, e := nl.ParseRouteAttr(attr.Value)
		if e != nil {
			return "", 0, e
		}
		for _, item := range info {
			if item.Attr.Type&0x3fff == nl.IFLA_INFO_SLAVE_KIND {
				if kindSeen || string(bytes.TrimRight(item.Value, "\x00")) != "bridge" {
					return "", 0, transaction.ErrConflict
				}
				kindSeen = true
				continue
			}
			if item.Attr.Type&0x3fff != nl.IFLA_INFO_SLAVE_DATA {
				continue
			}
			if dataSeen {
				return "", 0, transaction.ErrConflict
			}
			dataSeen = true
			slave, e := nl.ParseRouteAttr(item.Value)
			if e != nil {
				return "", 0, e
			}
			for _, field := range slave {
				switch field.Attr.Type & 0x3fff {
				case nl.IFLA_BRPORT_STATE:
					if stateSeen || len(field.Value) != 1 {
						return "", 0, transaction.ErrConflict
					}
					state, stateSeen = field.Value[0], true
				case nl.IFLA_BRPORT_MESSAGE_AGE_TIMER, nl.IFLA_BRPORT_FORWARD_DELAY_TIMER, nl.IFLA_BRPORT_HOLD_TIMER:
					if len(field.Value) != 8 {
						return "", 0, transaction.ErrConflict
					}
				default:
					entries = append(entries, fmt.Sprintf("%04x:%x", field.Attr.Type, field.Value))
				}
			}
		}
	}
	if !dataSeen || !stateSeen || !kindSeen {
		return "", 0, errors.New("bridge port state unavailable")
	}
	sort.Strings(entries)
	data, err := json.Marshal(entries)
	if err != nil {
		return "", 0, err
	}
	hash := sha256.Sum256(data)
	return hex.EncodeToString(hash[:]), state, nil
}

func (b *LinkSteps) bindBridgeActivationStep(ctx context.Context, index int, steps []transaction.Step) ([]transaction.Step, error) {
	if steps[index].Kind != bridgePortKind {
		return steps, nil
	}
	port, err := parseBridgePortStep(steps[index])
	if err != nil {
		return nil, err
	}
	for i := index + 1; i < len(steps); i++ {
		if steps[i].Kind != bridgeActivationKind {
			continue
		}
		up, e := parseBridgeActivationStep(steps[i])
		if e != nil {
			return nil, e
		}
		if port.Bridge.Alias != up.First.Bridge.Alias {
			continue
		}
		switch port.Target {
		case up.First.Target:
			if up.First.Attached != "" || !samePortPlan(up.First, port) {
				return nil, transaction.ErrConflict
			}
			up.First = port
		case up.Second.Target:
			if up.Second.Attached != "" || !samePortPlan(up.Second, port) {
				return nil, transaction.ErrConflict
			}
			up.Second = port
		default:
			return nil, transaction.ErrConflict
		}
		if up.First.Attached != "" && up.Second.Attached != "" {
			if up.First.Bridge != up.Second.Bridge || up.Second.BridgeAfter == "" {
				return nil, transaction.ErrConflict
			}
			bridge, e := b.checkBridgeActivation(ctx, up, false)
			if e != nil {
				return nil, e
			}
			up.StableFingerprint, e = bridgeActivationFingerprint(bridge)
			if e != nil {
				return nil, e
			}
			for portIndex, port := range []bridgePortSpec{up.First, up.Second} {
				link, lookupErr := netlink.LinkByIndex(port.Index)
				if lookupErr != nil {
					return nil, lookupErr
				}
				stable, state, observeErr := bridgePortActivationFingerprint(link)
				if observeErr != nil || state != 0 {
					return nil, transaction.ErrConflict
				}
				if portIndex == 0 {
					up.FirstPortStable = stable
				} else {
					up.SecondPortStable = stable
				}
			}
		}
		steps[i].Data, e = json.Marshal(up)
		if e != nil {
			return nil, e
		}
	}
	return steps, nil
}

// checkBridgeActivation requires exactly the two recorded ports and rejects
// addresses, unexpected qdiscs, route rules, and changes to either port.
func (b *LinkSteps) checkBridgeActivation(ctx context.Context, s bridgeActivationSpec, active bool) (netlink.Link, error) {
	return b.checkBridgeActivationQdiscs(ctx, s, active, nil)
}

func (b *LinkSteps) checkBridgeActivationQdiscs(ctx context.Context, s bridgeActivationSpec, active bool, owned map[int]bridgeQdiscProof) (netlink.Link, error) {
	return b.checkBridgeActivationRecovery(ctx, s, active, owned, 0)
}

func (b *LinkSteps) checkBridgeActivationRecovery(ctx context.Context, s bridgeActivationSpec, active bool, owned map[int]bridgeQdiscProof, recovering int) (netlink.Link, error) {
	if b == nil || b.PortGuard == nil || b.ManagementInterface == "" || s.First.Attached == "" || s.Second.Attached == "" || s.First.Bridge != s.Second.Bridge || s.Second.BridgeAfter == "" {
		return nil, transaction.ErrConflict
	}
	bridge, err := netlink.LinkByName(s.First.Bridge.Name)
	if err != nil {
		return nil, err
	}
	a := bridge.Attrs()
	if a == nil || bridge.Type() != "bridge" || a.Alias != s.First.Bridge.Alias || a.HardwareAddr.String() != s.First.Bridge.MAC || a.MasterIndex != 0 || a.ParentIndex != 0 || a.MTU != 1500 || (a.Flags&net.FlagUp != 0) != active || (a.Xdp != nil && a.Xdp.Attached) {
		return nil, transaction.ErrConflict
	}
	addresses, err := netlink.AddrList(bridge, netlink.FAMILY_ALL)
	if err != nil {
		return nil, err
	}
	if len(addresses) != 0 {
		return nil, transaction.ErrConflict
	}
	facts, err := agent.ReadInlinePortFacts(ctx, b.ManagementInterface)
	if err != nil {
		return nil, err
	}
	if facts.RuleNames[a.Name] || (!active && facts.RouteIndexes[a.Index]) {
		return nil, transaction.ErrConflict
	}
	if active && facts.RouteIndexes[a.Index] {
		if err = verifyAutomaticIFBRoutes(a.Index); err != nil {
			return nil, err
		}
	}
	qs, err := tc.ObserveQdiscs(a.Index)
	if err != nil {
		return nil, err
	}
	if len(qs) > 1 || (len(qs) == 1 && !implicitNoqueue(qs[0])) || (active && len(qs) != 1) {
		return nil, transaction.ErrConflict
	}
	links, err := netlink.LinkList()
	if err != nil {
		return nil, err
	}
	count := 0
	for _, link := range links {
		if link.Attrs() == nil {
			return nil, transaction.ErrConflict
		}
		if link.Attrs().MasterIndex == a.Index {
			if link.Attrs().Index != s.First.Index && link.Attrs().Index != s.Second.Index {
				return nil, transaction.ErrConflict
			}
			count++
		}
	}
	if count != 2 {
		return nil, transaction.ErrConflict
	}
	neighbors, err := netlink.NeighList(a.Index, unix.AF_BRIDGE)
	if err != nil {
		return nil, err
	}
	if !onlyActivationBridgeNeighbors(neighbors, a.Index, a.HardwareAddr, active) {
		return nil, fmt.Errorf("%w: bridge forwarding entries differ", transaction.ErrConflict)
	}
	for portIndex, port := range []bridgePortSpec{s.First, s.Second} {
		id, e := b.PortGuard(ctx, port.Target, a.Index)
		if e != nil {
			return nil, e
		}
		if id.ID != port.Target || id.Index != port.Index || id.Physical != port.Physical || id.Provenance != port.Provenance {
			return nil, transaction.ErrConflict
		}
		if port.DefaultQdisc != "" {
			current, e := tc.CurrentDefaultQdisc()
			if e != nil || current != port.DefaultQdisc {
				return nil, transaction.ErrConflict
			}
		}
		link, e := netlink.LinkByIndex(port.Index)
		if e != nil {
			return nil, e
		}
		base, details, e := bridgePortFingerprint(link)
		if e != nil {
			return nil, e
		}
		if base != port.Baseline {
			return nil, fmt.Errorf("%w: port configuration changed", transaction.ErrConflict)
		}
		if !active && details != port.Attached {
			return nil, fmt.Errorf("%w: port bridge configuration changed", transaction.ErrConflict)
		}
		if active {
			stable, state, e := bridgePortActivationFingerprint(link)
			if e != nil {
				return nil, e
			}
			wantFingerprint := s.FirstPortStable
			if portIndex == 1 {
				wantFingerprint = s.SecondPortStable
			}
			wantState := uint8(0)
			if link.Attrs().Flags&net.FlagUp != 0 && link.Attrs().RawFlags&unix.IFF_LOWER_UP != 0 {
				wantState = 3 // forwarding, because STP is disabled
			}
			if wantFingerprint == "" || stable != wantFingerprint || state != wantState {
				return nil, fmt.Errorf("%w: active bridge port state changed", transaction.ErrConflict)
			}
		}
		if proof, ok := owned[port.Index]; ok {
			fingerprint, verifyErr := tc.VerifyIFBNetem(port.Index, proof.Profile, b.Limits, proof.Seed)
			if verifyErr != nil {
				return nil, verifyErr
			}
			if proof.Index != port.Index || proof.Fingerprint == "" || fingerprint != proof.Fingerprint {
				return nil, transaction.ErrConflict
			}
		} else if port.Index == recovering {
			if port.RootKind != "mq" {
				return nil, transaction.ErrConflict
			}
			if _, e := tc.BridgeTreeRestoring(port.Index, port.RootQueues, port.DefaultQdisc); e != nil {
				return nil, e
			}
		} else {
			qdisc, e := portQdiscFingerprint(port.Index)
			if e != nil {
				return nil, e
			}
			if qdisc != port.RootQdisc {
				return nil, transaction.ErrConflict
			}
		}
		neighbors, e = netlink.NeighList(port.Index, unix.AF_BRIDGE)
		if e != nil {
			return nil, e
		}
		if !onlyExpectedBridgePortNeighbors(neighbors, port.Index, a.Index, link.Attrs().HardwareAddr, link.Attrs().Flags&net.FlagUp != 0, active, port.LocalFDB) {
			return nil, fmt.Errorf("%w: port forwarding entries differ", transaction.ErrConflict)
		}
	}
	fp, err := linkFingerprint(bridge)
	if err != nil {
		return nil, err
	}
	if !active && fp != s.Second.BridgeAfter || active && s.ActiveFingerprint != "" && fp != s.ActiveFingerprint {
		return nil, fmt.Errorf("%w: bridge fingerprint changed", transaction.ErrConflict)
	}
	stable, err := bridgeActivationFingerprint(bridge)
	if err != nil {
		return nil, err
	}
	if s.StableFingerprint != "" && stable != s.StableFingerprint {
		return nil, fmt.Errorf("%w: bridge configuration changed during activation", transaction.ErrConflict)
	}
	return bridge, nil
}

func onlyActivationBridgeNeighbors(neighbors []netlink.Neigh, index int, mac net.HardwareAddr, active bool) bool {
	var ordinary []netlink.Neigh
	for _, n := range neighbors {
		address := n.HardwareAddr.String()
		if active && (address == "01:00:5e:00:00:6a" || address == "33:33:00:00:00:6a" || address == "01:00:5e:00:00:01") {
			if n.LinkIndex != index || n.Family != unix.AF_BRIDGE || n.State != unix.NUD_PERMANENT || n.Type != 0 || n.FlagsExt != 0 || n.IP != nil || n.LLIPAddr != nil || n.VNI != 0 || n.Flags != unix.NTF_SELF || n.MasterIndex != 0 || n.Vlan != 0 {
				return false
			}
			continue
		}
		ordinary = append(ordinary, n)
	}
	return onlyDefaultBridgeNeighbors(ordinary, index, mac)
}

func onlyExpectedBridgePortNeighbors(neighbors []netlink.Neigh, index, bridge int, mac net.HardwareAddr, up, active bool, baseline string) bool {
	var local []string
	for _, n := range neighbors {
		if n.LinkIndex != index || n.Family != unix.AF_BRIDGE || n.Type != 0 || n.FlagsExt != 0 || n.IP != nil || n.LLIPAddr != nil || n.VNI != 0 {
			return false
		}
		// A live bridge learns ephemeral unicast sources. Static, externally
		// managed entries and entries for another bridge remain conflicts.
		if active && (n.State == unix.NUD_REACHABLE || n.State == unix.NUD_STALE) && n.Flags == 0 && n.MasterIndex == bridge && (n.Vlan == 0 || n.Vlan == 1) && len(n.HardwareAddr) == 6 && n.HardwareAddr[0]&1 == 0 {
			continue
		}
		if n.State != unix.NUD_PERMANENT {
			return false
		}
		address := n.HardwareAddr.String()
		if (address == "33:33:00:00:00:01" || up && address == "01:00:5e:00:00:01") && n.Flags == unix.NTF_SELF && n.MasterIndex == 0 && n.Vlan == 0 {
			continue
		}
		if n.Flags == unix.NTF_SELF && n.MasterIndex == 0 && n.Vlan == 0 && len(n.HardwareAddr) == 6 && n.HardwareAddr[0]&1 != 0 {
			local = append(local, address)
			continue
		}
		if bridge != 0 && bytes.Equal(n.HardwareAddr, mac) && n.Flags == 0 && n.MasterIndex == bridge && (n.Vlan == 0 || n.Vlan == 1) {
			continue
		}
		return false
	}
	sort.Strings(local)
	return strings.Join(local, ",") == baseline
}

func bridgePortLocalFDB(index int) (string, error) {
	neighbors, err := netlink.NeighList(index, unix.AF_BRIDGE)
	if err != nil {
		return "", err
	}
	var local []string
	for _, n := range neighbors {
		if n.LinkIndex != index || n.Family != unix.AF_BRIDGE || n.Type != 0 || n.FlagsExt != 0 || n.IP != nil || n.LLIPAddr != nil || n.VNI != 0 || n.State != unix.NUD_PERMANENT || n.Flags != unix.NTF_SELF || n.MasterIndex != 0 || n.Vlan != 0 || len(n.HardwareAddr) != 6 || n.HardwareAddr[0]&1 == 0 {
			return "", errors.New("unsupported preexisting port forwarding entry")
		}
		address := n.HardwareAddr.String()
		if address != "33:33:00:00:00:01" && address != "01:00:5e:00:00:01" {
			local = append(local, address)
		}
	}
	sort.Strings(local)
	return strings.Join(local, ","), nil
}

func (b *LinkSteps) inspectBridgeActivation(ctx context.Context, step transaction.Step) (transaction.StepState, error) {
	s, err := parseBridgeActivationStep(step)
	if err != nil {
		return transaction.StepConflict, err
	}
	if s.StableFingerprint == "" || s.FirstPortStable == "" || s.SecondPortStable == "" {
		return transaction.StepConflict, transaction.ErrConflict
	}
	bridge, err := netlink.LinkByName(s.First.Bridge.Name)
	if err != nil {
		return transaction.StepConflict, err
	}
	if bridge.Attrs() == nil {
		return transaction.StepConflict, transaction.ErrConflict
	}
	active := bridge.Attrs().Flags&net.FlagUp != 0
	if active && s.ActiveFingerprint == "" && !s.RecoverInterrupted {
		return transaction.StepConflict, nil
	}
	if _, err = b.checkBridgeActivation(ctx, s, active); err != nil {
		return transaction.StepConflict, err
	}
	if active {
		return transaction.StepAfter, nil
	}
	return transaction.StepBefore, nil
}

func (b *LinkSteps) applyBridgeActivation(ctx context.Context, step transaction.Step) error {
	state, err := b.inspectBridgeActivation(ctx, step)
	if err != nil {
		return err
	}
	if state != transaction.StepBefore {
		return transaction.ErrConflict
	}
	s, err := parseBridgeActivationStep(step)
	if err != nil {
		return err
	}
	bridge, err := netlink.LinkByName(s.First.Bridge.Name)
	if err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	return netlink.LinkSetUp(bridge)
}

func (b *LinkSteps) captureBridgeActivation(ctx context.Context, step transaction.Step) (transaction.Step, error) {
	s, err := parseBridgeActivationStep(step)
	if err != nil {
		return step, err
	}
	if s.StableFingerprint == "" || s.ActiveFingerprint != "" {
		return step, transaction.ErrConflict
	}
	bridge, err := b.checkBridgeActivation(ctx, s, true)
	if err != nil {
		return step, err
	}
	s.ActiveFingerprint, err = linkFingerprint(bridge)
	if err != nil {
		return step, err
	}
	step.Data, err = json.Marshal(s)
	return step, err
}

func (b *LinkSteps) undoBridgeActivation(ctx context.Context, step transaction.Step) error {
	state, err := b.inspectBridgeActivation(ctx, step)
	if err != nil {
		return err
	}
	if state != transaction.StepAfter {
		return transaction.ErrConflict
	}
	s, err := parseBridgeActivationStep(step)
	if err != nil {
		return err
	}
	bridge, err := netlink.LinkByName(s.First.Bridge.Name)
	if err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	return netlink.LinkSetDown(bridge)
}
