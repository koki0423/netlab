//go:build linux

// Package topology contains bounded operations for NetLab-owned links.
package topology

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"reflect"
	"sort"
	"strings"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netlink/nl"
	"golang.org/x/sys/unix"
	"netlab/internal/agent"
	"netlab/internal/domain"
	"netlab/internal/tc"
	"netlab/internal/transaction"
)

const createLinkKind = "create_owned_link"
const linkUpKind = "set_owned_ifb_up"
const bridgePortKind = "attach_owned_bridge_port"

// Linux IFLA_HEADROOM is a read-only u16 derived from bridge member devices.
// x/sys versions without this newer UAPI constant still need to recognize it.
const iflaHeadroom = 0x44

type linkSpec struct {
	PlannedIndex      int    `json:"planned_index,omitempty"`
	Created           string `json:"created,omitempty"`
	Marked            string `json:"marked,omitempty"`
	Configured        string `json:"configured,omitempty"`
	Kind              string `json:"kind"`
	Name              string `json:"name"`
	MAC               string `json:"mac"`
	Alias             string `json:"alias"`
	BootID            string `json:"boot_id"`
	Fingerprint       string `json:"fingerprint,omitempty"`
	QdiscFingerprint  string `json:"qdisc_fingerprint,omitempty"`
	StableFingerprint string `json:"stable_fingerprint,omitempty"`
	GSOMaxSize        uint32 `json:"gso_max_size,omitempty"`
	GSOMaxSegs        uint32 `json:"gso_max_segs,omitempty"`
}

// NewLinkStep generates an unpredictable identity before journal persistence.
func NewLinkStep(kind string) (transaction.Step, error) {
	if kind != "bridge" && kind != "ifb" {
		return transaction.Step{}, errors.New("unsupported link kind")
	}
	var token [16]byte
	if _, err := rand.Read(token[:]); err != nil {
		return transaction.Step{}, err
	}
	boot, err := currentBootID()
	if err != nil {
		return transaction.Step{}, err
	}
	mac := net.HardwareAddr{0x02, token[0], token[1], token[2], token[3], token[4]}
	spec := linkSpec{Kind: kind, Name: "nl" + hex.EncodeToString(token[5:11]), MAC: mac.String(), Alias: "netlab:" + hex.EncodeToString(token[:]), BootID: boot}
	data, err := json.Marshal(spec)
	if err != nil {
		return transaction.Step{}, err
	}
	return transaction.Step{Kind: createLinkKind, Data: data}, nil
}

// LinkSteps implements bounded, reversible operations on owned links and
// guarded ports. Bridge activation is not exposed through an API yet.
// Deletion requires strong proof that the link is still empty and owned.
type LinkSteps struct {
	ManagementInterface string
	Limits              domain.Limits
	Guard               tc.Guard
	PortGuard           func(context.Context, string, int) (tc.Identity, error)
	SeedProbe           func(context.Context) error
}

func currentBootID() (string, error) {
	b, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return "", err
	}
	id := strings.TrimSpace(string(b))
	if id == "" {
		return "", errors.New("empty boot ID")
	}
	return id, nil
}

func parseLinkStep(step transaction.Step) (linkSpec, error) {
	var s linkSpec
	if step.Kind != createLinkKind {
		return s, errors.New("unsupported topology step")
	}
	dec := json.NewDecoder(bytes.NewReader(step.Data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&s); err != nil {
		return s, err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		if err == nil {
			return s, errors.New("trailing topology data")
		}
		return s, err
	}
	mac, err := net.ParseMAC(s.MAC)
	if err != nil || len(mac) != 6 || mac[0] != 0x02 || len(s.Name) != 14 || !strings.HasPrefix(s.Name, "nl") || len(s.Alias) != 39 || !strings.HasPrefix(s.Alias, "netlab:") || (s.Kind != "bridge" && s.Kind != "ifb") {
		return s, errors.New("invalid owned link identity")
	}
	if _, err = hex.DecodeString(s.Name[2:]); err != nil {
		return s, errors.New("invalid link name")
	}
	token, err := hex.DecodeString(s.Alias[7:])
	if err != nil {
		return s, errors.New("invalid ownership token")
	}
	if s.Name != "nl"+hex.EncodeToString(token[5:11]) || !bytes.Equal(mac, net.HardwareAddr{0x02, token[0], token[1], token[2], token[3], token[4]}) {
		return s, errors.New("link identity does not match ownership token")
	}
	if s.PlannedIndex != 0 || s.Created != "" || s.Marked != "" || s.Configured != "" {
		if s.PlannedIndex < 2 || s.PlannedIndex > 2147483647 {
			return s, errors.New("invalid planned link identity")
		}
		for _, v := range []string{s.Created, s.Marked, s.Configured} {
			if _, e := hex.DecodeString(v); e != nil || len(v) != 64 {
				return s, errors.New("invalid planned link fingerprint")
			}
		}
	}
	if s.Fingerprint != "" {
		if len(s.Fingerprint) != 64 {
			return s, errors.New("invalid link fingerprint")
		}
		if _, err = hex.DecodeString(s.Fingerprint); err != nil {
			return s, errors.New("invalid link fingerprint")
		}
	}
	if s.QdiscFingerprint != "" {
		if len(s.QdiscFingerprint) != 64 {
			return s, errors.New("invalid qdisc fingerprint")
		}
		if _, err = hex.DecodeString(s.QdiscFingerprint); err != nil {
			return s, err
		}
	}
	if s.StableFingerprint != "" {
		if len(s.StableFingerprint) != 64 {
			return s, errors.New("invalid stable link fingerprint")
		}
		if _, err = hex.DecodeString(s.StableFingerprint); err != nil {
			return s, err
		}
	}
	if (s.GSOMaxSize != 0 || s.GSOMaxSegs != 0) && (s.Kind != "bridge" || s.GSOMaxSize < 1500 || s.GSOMaxSize > 65536 || s.GSOMaxSegs == 0 || s.GSOMaxSegs > 65535) {
		return s, errors.New("invalid bridge GSO limits")
	}
	boot, err := currentBootID()
	if err != nil {
		return s, err
	}
	if s.BootID != boot {
		return s, errors.New("link boot identity changed")
	}
	return s, nil
}

func (b *LinkSteps) InspectStep(ctx context.Context, step transaction.Step) (transaction.StepState, error) {
	if step.Kind == ownedPromoteKind {
		return b.inspectOwnedPromote(ctx, step)
	}
	if step.Kind == ownedEnableKind {
		return b.inspectOwnedEnable(ctx, step)
	}
	if step.Kind == ownedDisableKind {
		state, err := b.inspectOwnedDisable(ctx, step)
		if spec, ok := ctx.Value(disabledRestoreKey{}).(ownedDisableSpec); ok && err == nil && state == transaction.StepAfter {
			current, parseErr := parseOwnedDisable(step)
			if parseErr == nil && reflect.DeepEqual(spec, current) {
				return transaction.StepBefore, nil
			}
		}
		return state, err
	}
	if step.Kind == ownedUpdateKind {
		return b.inspectOwnedUpdate(ctx, step)
	}
	if step.Kind == duplexEgressKind {
		return b.inspectDuplexStep(ctx, step)
	}
	if step.Kind == bridgeNetemKind {
		return b.inspectBridgeNetem(ctx, step)
	}
	if step.Kind == bridgeActivationKind {
		return b.inspectBridgeActivation(ctx, step)
	}
	if step.Kind == linkUpKind {
		return b.inspectUpStep(ctx, step)
	}
	if step.Kind == ifbNetemKind {
		return b.inspectNetemStep(ctx, step)
	}
	if step.Kind == ingressQdiscKind {
		return b.inspectIngressQdiscStep(ctx, step)
	}
	if step.Kind == ifbRedirectKind {
		return b.inspectRedirectStep(ctx, step)
	}
	if step.Kind == bridgePortKind {
		return b.inspectBridgePortStep(ctx, step)
	}
	if b == nil || b.ManagementInterface == "" {
		return transaction.StepConflict, errors.New("management interface required")
	}
	s, err := parseLinkStep(step)
	if err != nil {
		return transaction.StepConflict, err
	}
	if err = ctx.Err(); err != nil {
		return transaction.StepConflict, err
	}
	link, err := netlink.LinkByName(s.Name)
	if err != nil {
		var missing netlink.LinkNotFoundError
		if errors.As(err, &missing) {
			return transaction.StepBefore, nil
		}
		return transaction.StepConflict, err
	}
	if s.Fingerprint == "" && s.PlannedIndex != 0 {
		if err = b.verifyInterruptedCreation(ctx, s, link); err != nil {
			return transaction.StepConflict, err
		}
		return transaction.StepAfter, nil
	}
	if s.Fingerprint == "" {
		return transaction.StepConflict, fmt.Errorf("%w: %s creation result was not recorded", transaction.ErrConflict, s.Kind)
	}
	fingerprint, err := b.inspectOwned(ctx, s, link)
	if err != nil {
		return transaction.StepConflict, err
	}
	if fingerprint != s.Fingerprint {
		return transaction.StepConflict, nil
	}
	return transaction.StepAfter, nil
}

func (b *LinkSteps) inspectOwned(ctx context.Context, s linkSpec, link netlink.Link) (string, error) {
	a := link.Attrs()
	if a == nil || link.Type() != s.Kind || a.Name != s.Name || a.HardwareAddr.String() != s.MAC || a.Alias != s.Alias || a.MasterIndex != 0 || a.ParentIndex != 0 || a.MTU != 1500 || a.Promisc != 0 || a.Allmulti != 0 || a.Flags&net.FlagUp != 0 || (a.Xdp != nil && a.Xdp.Attached) {
		return "", transaction.ErrConflict
	}
	addresses, err := netlink.AddrList(link, netlink.FAMILY_ALL)
	if err != nil {
		return "", err
	}
	if len(addresses) != 0 {
		return "", transaction.ErrConflict
	}
	facts, err := agent.ReadInlinePortFacts(ctx, b.ManagementInterface)
	if err != nil {
		return "", err
	}
	if facts.RouteIndexes[a.Index] || facts.RelatedIndexes[a.Index] || facts.RuleNames[a.Name] {
		return "", transaction.ErrConflict
	}
	if err = b.checkLinkReferences(ctx, s, a); err != nil {
		return "", err
	}
	if s.Kind == "bridge" {
		neighbors, e := netlink.NeighList(a.Index, unix.AF_BRIDGE)
		if e != nil {
			return "", e
		}
		if !onlyDefaultBridgeNeighbors(neighbors, a.Index, a.HardwareAddr) {
			return "", transaction.ErrConflict
		}
	}
	return linkFingerprint(link)
}

// CaptureStep runs only after successful creation and persists the actual
// kernel configuration before allowing a subsequent rollback to delete it.
func (b *LinkSteps) CaptureStep(ctx context.Context, step transaction.Step) (transaction.Step, error) {
	if step.Kind == ownedPromoteKind {
		return b.captureOwnedPromote(ctx, step)
	}
	if step.Kind == ownedEnableKind {
		state, err := b.inspectOwnedEnable(ctx, step)
		if err != nil {
			return step, err
		}
		if state != transaction.StepAfter {
			return step, transaction.ErrConflict
		}
		return step, nil
	}
	if step.Kind == ownedDisableKind {
		state, err := b.inspectOwnedDisable(ctx, step)
		if err != nil {
			return step, err
		}
		if state != transaction.StepAfter {
			return step, transaction.ErrConflict
		}
		return step, nil
	}
	if step.Kind == ownedUpdateKind {
		return b.captureOwnedUpdate(ctx, step)
	}
	if step.Kind == duplexEgressKind {
		return b.captureDuplexStep(ctx, step)
	}
	if step.Kind == bridgeNetemKind {
		return b.captureBridgeNetem(ctx, step)
	}
	if step.Kind == bridgeActivationKind {
		return b.captureBridgeActivation(ctx, step)
	}
	if step.Kind == linkUpKind {
		return b.captureUpStep(ctx, step)
	}
	if step.Kind == ifbNetemKind {
		return b.captureNetemStep(ctx, step)
	}
	if step.Kind == ingressQdiscKind {
		return b.captureIngressQdiscStep(ctx, step)
	}
	if step.Kind == ifbRedirectKind {
		return b.captureRedirectStep(ctx, step)
	}
	if step.Kind == bridgePortKind {
		return b.captureBridgePortStep(ctx, step)
	}
	s, err := parseLinkStep(step)
	if err != nil {
		return step, err
	}
	if s.Fingerprint != "" {
		return step, errors.New("step already captured")
	}
	link, err := netlink.LinkByName(s.Name)
	if err != nil {
		return step, err
	}
	s.Fingerprint, err = b.inspectOwned(ctx, s, link)
	if err != nil {
		return step, err
	}
	if s.Kind == "bridge" {
		s.StableFingerprint, err = bridgeStableFingerprint(link, s)
		if err != nil {
			return step, err
		}
	}
	step.Data, err = json.Marshal(s)
	return step, err
}

func linkFingerprint(link netlink.Link) (string, error) {
	return linkFingerprintMode(link, false)
}

func linkFingerprintMode(link netlink.Link, relaxBridgeTSO bool) (string, error) {
	return linkFingerprintWithMode(link, relaxBridgeTSO, false, false)
}

// Older recovery journals used a stable fingerprint that included TSO segment
// limits. Preserve it unless the journal records the new planned GSO limits.
func bridgeStableFingerprint(link netlink.Link, spec linkSpec) (string, error) {
	return linkFingerprintWithMode(link, true, false, spec.GSOMaxSize != 0)
}

// bridgeActivationFingerprint compares bridge configuration across a link
// up/down transition. The caller must separately check the expected up state.
func bridgeActivationFingerprint(link netlink.Link) (string, error) {
	if link == nil || link.Attrs() == nil || link.Type() != "bridge" {
		return "", errors.New("bridge required")
	}
	return linkFingerprintWithMode(link, false, true, false)
}

func linkFingerprintWithMode(link netlink.Link, relaxBridgeTSO, relaxBridgeActivation, relaxBridgeTSOSegs bool) (string, error) {
	return fingerprintWithDefaults(link, relaxBridgeTSO, relaxBridgeActivation, relaxBridgeTSOSegs, nil)
}
func fingerprintWithDefaults(link netlink.Link, relaxBridgeTSO, relaxBridgeActivation, relaxBridgeTSOSegs bool, temp *int32) (string, error) {
	a := link.Attrs()
	req := nl.NewNetlinkRequest(unix.RTM_GETLINK, unix.NLM_F_REQUEST)
	msg := nl.NewIfInfomsg(unix.AF_UNSPEC)
	msg.Index = int32(a.Index)
	req.AddData(msg)
	messages, err := req.Execute(unix.NETLINK_ROUTE, unix.RTM_NEWLINK)
	if err != nil {
		return "", err
	}
	if len(messages) != 1 || len(messages[0]) < unix.SizeofIfInfomsg {
		return "", errors.New("unexpected link response")
	}
	if nl.DeserializeIfInfomsg(messages[0]).Index != int32(a.Index) {
		return "", errors.New("link index changed during inspection")
	}
	attrs, err := nl.ParseRouteAttr(messages[0][unix.SizeofIfInfomsg:])
	if err != nil {
		return "", err
	}
	var infoData []byte
	var dataSeen bool
	var nameSeen, macSeen, aliasSeen bool
	var topLevel []string
	for _, attr := range attrs {
		switch attr.Attr.Type & 0x3fff {
		case unix.IFLA_IFNAME:
			if nameSeen || strings.TrimRight(string(attr.Value), "\x00") != a.Name {
				return "", transaction.ErrConflict
			}
			nameSeen = true
		case unix.IFLA_ADDRESS:
			if macSeen || !bytes.Equal(attr.Value, a.HardwareAddr) {
				return "", transaction.ErrConflict
			}
			macSeen = true
		case unix.IFLA_IFALIAS:
			if aliasSeen || strings.TrimRight(string(attr.Value), "\x00") != a.Alias {
				return "", transaction.ErrConflict
			}
			aliasSeen = true
		}
		// Include unknown configuration attributes and exclude traffic counters.
		switch attr.Attr.Type & 0x3fff {
		case unix.IFLA_STATS, unix.IFLA_STATS64, unix.IFLA_LINKINFO, unix.IFLA_QDISC:
		case unix.IFLA_CARRIER_CHANGES, unix.IFLA_CARRIER_UP_COUNT, unix.IFLA_CARRIER_DOWN_COUNT:
			if link.Type() != "bridge" {
				topLevel = append(topLevel, fmt.Sprintf("%04x:%x", attr.Attr.Type, attr.Value))
			}
		case unix.IFLA_TSO_MAX_SIZE:
			if !relaxBridgeTSO {
				topLevel = append(topLevel, fmt.Sprintf("%04x:%x", attr.Attr.Type, attr.Value))
			}
		case unix.IFLA_TSO_MAX_SEGS:
			if !relaxBridgeTSOSegs {
				topLevel = append(topLevel, fmt.Sprintf("%04x:%x", attr.Attr.Type, attr.Value))
			}
		case iflaHeadroom:
			if relaxBridgeTSO && link.Type() == "bridge" {
				if attr.Attr.Type != iflaHeadroom || len(attr.Value) != 2 {
					return "", errors.New("invalid bridge headroom")
				}
			} else {
				topLevel = append(topLevel, fmt.Sprintf("%04x:%x", attr.Attr.Type, attr.Value))
			}
		case unix.IFLA_OPERSTATE, unix.IFLA_CARRIER:
			if !relaxBridgeActivation {
				topLevel = append(topLevel, fmt.Sprintf("%04x:%x", attr.Attr.Type, attr.Value))
			}
		case unix.IFLA_AF_SPEC:
			if temp != nil {
				if e := templateIPv6(attr.Value, *temp); e != nil {
					return "", e
				}
			}
			stable, e := stableAFSpecMode(attr.Value, relaxBridgeActivation)
			if e != nil {
				return "", e
			}
			topLevel = append(topLevel, fmt.Sprintf("%04x:%s", attr.Attr.Type, stable))
		default:
			topLevel = append(topLevel, fmt.Sprintf("%04x:%x", attr.Attr.Type, attr.Value))
		}
		if attr.Attr.Type&0x3fff != unix.IFLA_LINKINFO {
			continue
		}
		nested, e := nl.ParseRouteAttr(attr.Value)
		if e != nil {
			return "", e
		}
		for _, item := range nested {
			if item.Attr.Type&0x3fff == nl.IFLA_INFO_DATA {
				if dataSeen {
					return "", errors.New("duplicate link info data")
				}
				dataSeen = true
				infoData = item.Value
			}
		}
	}
	if !nameSeen || !macSeen || (!aliasSeen && a.Alias != "") {
		return "", errors.New("link identity attributes unavailable")
	}
	var stable []string
	stpSeen := false
	if len(infoData) > 0 {
		entries, e := nl.ParseRouteAttr(infoData)
		if e != nil {
			return "", e
		}
		for _, item := range entries {
			typ := item.Attr.Type & 0x3fff
			if link.Type() == "bridge" && typ == unix.IFLA_BR_FDB_N_LEARNED {
				continue
			}
			if link.Type() == "bridge" && typ >= nl.IFLA_BR_HELLO_TIMER && typ <= nl.IFLA_BR_GC_TIMER {
				continue
			}
			if link.Type() == "bridge" && typ == nl.IFLA_BR_STP_STATE && (len(item.Value) != 4 || binary.NativeEndian.Uint32(item.Value) != 0) {
				return "", errors.New("bridge STP must be disabled")
			}
			if link.Type() == "bridge" && typ == nl.IFLA_BR_STP_STATE {
				if stpSeen {
					return "", errors.New("duplicate bridge STP state")
				}
				stpSeen = true
			}
			stable = append(stable, fmt.Sprintf("%04x:%x", item.Attr.Type, item.Value))
		}
	}
	if link.Type() == "bridge" && (!dataSeen || !stpSeen) {
		return "", errors.New("bridge STP state unavailable")
	}
	sort.Strings(stable)
	sort.Strings(topLevel)
	flags := a.RawFlags
	if relaxBridgeActivation {
		flags &^= unix.IFF_UP | unix.IFF_RUNNING | unix.IFF_LOWER_UP | unix.IFF_DORMANT
	}
	data, err := json.Marshal(struct {
		Index, MTU, TxQLen, Master, Parent, Group int
		Flags                                     uint32
		Type                                      string
		MAC, Alias                                string
		Alt                                       []string
		Info                                      []string
		TopLevel                                  []string
	}{a.Index, a.MTU, a.TxQLen, a.MasterIndex, a.ParentIndex, int(a.Group), flags, link.Type(), a.HardwareAddr.String(), a.Alias, a.AltNames, stable, topLevel})
	if err != nil {
		return "", err
	}
	h := sha256.Sum256(data)
	return hex.EncodeToString(h[:]), nil
}

// Exclude only counters and volatile IPv6 cache timestamps; preserve all
// configuration and unknown nested attributes in the link fingerprint.
func stableAFSpec(data []byte) (string, error) {
	return stableAFSpecMode(data, false)
}

func stableAFSpecMode(data []byte, relaxBridgeActivation bool) (string, error) {
	families, err := nl.ParseRouteAttr(data)
	if err != nil {
		return "", err
	}
	var out []string
	for _, family := range families {
		if family.Attr.Type&0x3fff != unix.AF_INET6 {
			out = append(out, fmt.Sprintf("%04x:%x", family.Attr.Type, family.Value))
			continue
		}
		attrs, e := nl.ParseRouteAttr(family.Value)
		if e != nil {
			return "", e
		}
		var nested []string
		for _, attr := range attrs {
			switch attr.Attr.Type & 0x3fff {
			case unix.IFLA_INET6_STATS, unix.IFLA_INET6_CACHEINFO, unix.IFLA_INET6_ICMP6STATS:
				continue
			case unix.IFLA_INET6_FLAGS:
				if relaxBridgeActivation {
					if len(attr.Value) != 4 {
						return "", errors.New("invalid IPv6 flags")
					}
					flags := binary.NativeEndian.Uint32(attr.Value) &^ uint32(0x80000000)
					nested = append(nested, fmt.Sprintf("%04x:%08x", attr.Attr.Type, flags))
					continue
				}
			}
			nested = append(nested, fmt.Sprintf("%04x:%x", attr.Attr.Type, attr.Value))
		}
		sort.Strings(nested)
		out = append(out, fmt.Sprintf("%04x:%s", family.Attr.Type, strings.Join(nested, ",")))
	}
	sort.Strings(out)
	return strings.Join(out, ";"), nil
}

func onlyDefaultBridgeNeighbors(neighbors []netlink.Neigh, index int, mac net.HardwareAddr) bool {
	for _, n := range neighbors {
		if n.LinkIndex != index || n.Family != unix.AF_BRIDGE || n.State != unix.NUD_PERMANENT || n.Type != 0 || n.FlagsExt != 0 || n.IP != nil || n.LLIPAddr != nil || n.VNI != 0 {
			return false
		}
		if n.HardwareAddr.String() == "33:33:00:00:00:01" && n.Flags == unix.NTF_SELF && n.MasterIndex == 0 && n.Vlan == 0 {
			continue
		}
		if bytes.Equal(n.HardwareAddr, mac) && n.Flags == 0 && n.MasterIndex == index && (n.Vlan == 0 || n.Vlan == 1) {
			continue
		}
		return false
	}
	return true
}

func (b *LinkSteps) ApplyStep(ctx context.Context, step transaction.Step) error {
	if step.Kind == ownedPromoteKind {
		return b.changeOwnedPromote(ctx, step, false)
	}
	if step.Kind == ownedEnableKind {
		return b.changeOwnedEnable(ctx, step, false)
	}
	if step.Kind == ownedDisableKind {
		return b.changeOwnedDisable(ctx, step, false)
	}
	if step.Kind == ownedUpdateKind {
		return b.changeOwnedUpdate(ctx, step, false)
	}
	if step.Kind == duplexEgressKind {
		return b.applyDuplexStep(ctx, step)
	}
	if step.Kind == bridgeNetemKind {
		return b.applyBridgeNetem(ctx, step)
	}
	if step.Kind == bridgeActivationKind {
		return b.applyBridgeActivation(ctx, step)
	}
	if step.Kind == linkUpKind {
		return b.applyUpStep(ctx, step)
	}
	if step.Kind == ifbNetemKind {
		return b.applyNetemStep(ctx, step)
	}
	if step.Kind == ingressQdiscKind {
		return b.applyIngressQdiscStep(ctx, step)
	}
	if step.Kind == ifbRedirectKind {
		return b.applyRedirectStep(ctx, step)
	}
	if step.Kind == bridgePortKind {
		return b.applyBridgePortStep(ctx, step)
	}
	s, err := parseLinkStep(step)
	if err != nil {
		return err
	}
	state, err := b.InspectStep(ctx, step)
	if err != nil {
		return err
	}
	if state != transaction.StepBefore {
		return transaction.ErrConflict
	}
	if s.Kind == "ifb" {
		if err = b.checkLinkReferences(ctx, s, &netlink.LinkAttrs{}); err != nil {
			return err
		}
	}
	return createPlannedLink(ctx, s, nil)
}
func createPlannedLink(ctx context.Context, s linkSpec, stage func(int) error) error {
	mac, err := net.ParseMAC(s.MAC)
	if err != nil {
		return err
	}
	attrs := netlink.LinkAttrs{Index: s.PlannedIndex, Name: s.Name, HardwareAddr: mac}
	if s.Kind == "bridge" && s.GSOMaxSize != 0 {
		attrs.GSOMaxSize = s.GSOMaxSize
		attrs.GSOIPv4MaxSize = s.GSOMaxSize
		attrs.GSOMaxSegs = s.GSOMaxSegs
	}
	var link netlink.Link
	if s.Kind == "bridge" {
		link = &netlink.Bridge{LinkAttrs: attrs}
	} else {
		link = &netlink.Ifb{LinkAttrs: attrs}
	}
	if err = netlink.LinkAdd(link); err != nil {
		return err
	}
	if stage != nil {
		if err = stage(0); err != nil {
			return err
		}
	}
	observed, err := netlink.LinkByName(s.Name)
	if err != nil {
		return err
	}
	if observed.Attrs() == nil || (s.PlannedIndex != 0 && observed.Attrs().Index != s.PlannedIndex) || observed.Type() != s.Kind || observed.Attrs().HardwareAddr.String() != s.MAC || observed.Attrs().Alias != "" {
		return transaction.ErrConflict
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	if err = netlink.LinkSetAlias(observed, s.Alias); err != nil {
		return err
	}
	if stage != nil {
		if err = stage(1); err != nil {
			return err
		}
	}
	// Neither the redirect target nor the data bridge should acquire an
	// automatic IPv6 address when brought up.
	if err = netlink.LinkSetIP6AddrGenMode(observed, nl.IN6_ADDR_GEN_MODE_NONE); err != nil {
		return err
	}
	if stage != nil {
		return stage(2)
	}
	return nil
}

func (b *LinkSteps) UndoStep(ctx context.Context, step transaction.Step) error {
	if step.Kind == ownedPromoteKind {
		return b.changeOwnedPromote(ctx, step, true)
	}
	if step.Kind == ownedEnableKind {
		return b.changeOwnedEnable(ctx, step, true)
	}
	if step.Kind == ownedDisableKind {
		return b.changeOwnedDisable(ctx, step, true)
	}
	if step.Kind == ownedUpdateKind {
		return b.changeOwnedUpdate(ctx, step, true)
	}
	if step.Kind == duplexEgressKind {
		return b.undoDuplexStep(ctx, step)
	}
	if step.Kind == bridgeNetemKind {
		return b.undoBridgeNetem(ctx, step)
	}
	if step.Kind == bridgeActivationKind {
		return b.undoBridgeActivation(ctx, step)
	}
	if step.Kind == linkUpKind {
		return b.undoUpStep(ctx, step)
	}
	if step.Kind == ifbNetemKind {
		return b.undoNetemStep(ctx, step)
	}
	if step.Kind == ingressQdiscKind {
		return b.undoIngressQdiscStep(ctx, step)
	}
	if step.Kind == ifbRedirectKind {
		return b.undoRedirectStep(ctx, step)
	}
	if step.Kind == bridgePortKind {
		return b.undoBridgePortStep(ctx, step)
	}
	s, err := parseLinkStep(step)
	if err != nil {
		return err
	}
	state, err := b.InspectStep(ctx, step)
	if err != nil {
		return err
	}
	if state != transaction.StepAfter {
		return transaction.ErrConflict
	}
	link, err := netlink.LinkByName(s.Name)
	if err != nil {
		return err
	}
	if s.Fingerprint == "" && s.PlannedIndex != 0 {
		if err = b.verifyInterruptedCreation(ctx, s, link); err != nil {
			return err
		}
		if err = ctx.Err(); err != nil {
			return err
		}
		return netlink.LinkDel(link)
	}
	if link.Attrs() == nil || link.Type() != s.Kind || link.Attrs().HardwareAddr.String() != s.MAC || link.Attrs().Alias != s.Alias {
		return transaction.ErrConflict
	}
	fingerprint, err := b.inspectOwned(ctx, s, link)
	if err != nil {
		return err
	}
	if fingerprint != s.Fingerprint {
		return transaction.ErrConflict
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	if err = netlink.LinkDel(link); err != nil {
		return fmt.Errorf("delete owned link: %w", err)
	}
	return nil
}

// Retry only journaled IFB operations. InspectStep must still prove each
// resource independently before UndoStep can remove it.
func (b *LinkSteps) RetryLinkRecovery(step transaction.Step) bool {
	s, err := parseLinkStep(step)
	return err == nil && s.Kind == "ifb"
}

// An empty index checks every existing interface before creating an IFB.
func (b *LinkSteps) checkLinkReferences(ctx context.Context, s linkSpec, a *netlink.LinkAttrs) error {
	var err error
	// Refuse IFB deletion if another device has an unknown qdisc, any tc
	// filters, or XDP. The recognized implicit roots cannot reference it.
	links, err := netlink.LinkList()
	if err != nil {
		return err
	}
	var otherOwned map[int]bool
	if s.Kind == "ifb" {
		otherOwned, err = b.verifiedOtherIFBs(ctx, s.Name)
		if err != nil {
			return err
		}
		if otherOwned[a.Index] {
			return transaction.ErrConflict
		}
		legacy, e := b.verifiedLegacyRoots(ctx)
		if e != nil {
			return e
		}
		for index := range legacy {
			if index == a.Index || otherOwned[index] {
				return transaction.ErrConflict
			}
			otherOwned[index] = true
		}
	}
	for _, item := range links {
		if item.Attrs() == nil {
			return errors.New("link attributes unavailable")
		}
		if s.Kind == "bridge" && (item.Attrs().MasterIndex == a.Index || item.Attrs().ParentIndex == a.Index) {
			return transaction.ErrConflict
		}
		if s.Kind != "ifb" && item.Attrs().Index != a.Index {
			continue
		}
		if s.Kind == "ifb" && item.Attrs().Xdp != nil && item.Attrs().Xdp.Attached {
			return transaction.ErrConflict
		}
		if otherOwned[item.Attrs().Index] {
			continue
		}
		qs, e := tc.ObserveQdiscs(item.Attrs().Index)
		if e != nil {
			return e
		}
		if item.Attrs().Index == a.Index && s.Kind == "ifb" && s.QdiscFingerprint != "" {
			if len(qs) != 1 || qs[0].Fingerprint != s.QdiscFingerprint {
				return transaction.ErrConflict
			}
			if err = tc.ValidateImplicitIFBQdisc(qs[0]); err != nil {
				return err
			}
			continue
		}
		if s.Kind == "ifb" && item.Attrs().Index != a.Index && len(qs) > 0 {
			if len(qs) == 1 && tc.ValidateUnreferencingRoot(qs[0]) == nil {
				if e = tc.VerifyNoDeviceFilters(item.Attrs().Index); e != nil {
					return fmt.Errorf("IFB references on %s: %w", item.Attrs().Name, e)
				}
			} else if _, e = tc.ObserveBridgeTree(item.Attrs().Index); e != nil {
				return fmt.Errorf("%w: cannot exclude IFB references on %s: %v", transaction.ErrConflict, item.Attrs().Name, e)
			}
			continue
		}
		if len(qs) == 0 {
			if s.Kind == "ifb" {
				if e = tc.VerifyNoDeviceFilters(item.Attrs().Index); e != nil {
					return fmt.Errorf("IFB references on %s: %w", item.Attrs().Name, e)
				}
			}
			continue
		}
		if len(qs) != 1 {
			return transaction.ErrConflict
		}
		if !implicitNoqueue(qs[0]) {
			return transaction.ErrConflict
		}
	}

	return nil
}
