package topology

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netlink/nl"
	"golang.org/x/sys/unix"
	"netlab/internal/agent"
	"netlab/internal/tc"
	"netlab/internal/transaction"
)

type bridgeProbeRequest struct {
	Bridge linkSpec
	Temp   int32
	Costs  [2]uint32
}
type bridgeProof struct {
	Stages [3]string
	Ports  [2]string
}

// Only modify the disposable template's netlink reply. The host observation
// always includes the complete unmodified configuration.
func templateIPv6(data []byte, temp int32) error {
	families, err := nl.ParseRouteAttr(data)
	if err != nil {
		return err
	}
	for _, f := range families {
		if f.Attr.Type&0x3fff != unix.AF_INET6 {
			continue
		}
		attrs, e := nl.ParseRouteAttr(f.Value)
		if e != nil {
			return e
		}
		for _, v := range attrs {
			if v.Attr.Type&0x3fff == unix.IFLA_INET6_CONF {
				const offset = 10 * 4 // Linux DEVCONF_USE_TEMPADDR
				if len(v.Value) < offset+4 {
					return errors.New("short IPv6 configuration")
				}
				binary.NativeEndian.PutUint32(v.Value[offset:], uint32(temp))
				return nil
			}
		}
	}
	return errors.New("missing IPv6 configuration")
}

func plannedCost(l netlink.Link) (uint32, error) {
	if l.Attrs().RawFlags&unix.IFF_LOWER_UP == 0 {
		return 100, nil
	}
	if l.Type() == "veth" {
		return 2, nil
	}
	raw, err := os.ReadFile("/sys/class/net/" + l.Attrs().Name + "/speed")
	if err != nil {
		return 0, err
	}
	switch strings.TrimSpace(string(raw)) {
	case "10":
		return 100, nil
	case "100":
		return 19, nil
	case "1000":
		return 5, nil
	case "2500":
		return 4, nil
	case "5000":
		return 3, nil
	case "10000":
		return 2, nil
	}
	return 0, fmt.Errorf("unsupported bridge port speed %q", strings.TrimSpace(string(raw)))
}

func planBridgeProof(ctx context.Context, s *linkSpec, a, z *bridgePortSpec, first, second netlink.Link) error {
	var costs [2]uint32
	for i, l := range []netlink.Link{first, second} {
		v, err := plannedCost(l)
		if err != nil {
			return err
		}
		costs[i] = v
	}
	var proof bridgeProof
	if err := planLinkProof(ctx, s, costs, &proof); err != nil {
		return err
	}
	a.Expected, z.Expected = proof.Ports[0], proof.Ports[1]
	z.PreviousIndex, z.PreviousDetails, z.PreviousBase = a.Index, a.Expected, a.Baseline
	z.PreviousTarget, z.PreviousProvenance, z.PreviousPhysical, z.PreviousRoot = a.Target, a.Provenance, a.Physical, a.RootQdisc
	return nil
}
func planIFBProof(ctx context.Context, s *linkSpec) error {
	if s.Kind != "ifb" {
		return errors.New("IFB required")
	}
	return planLinkProof(ctx, s, [2]uint32{}, &bridgeProof{})
}
func planLinkProof(ctx context.Context, s *linkSpec, costs [2]uint32, proof *bridgeProof) error {
	var token [4]byte
	if _, err := rand.Read(token[:]); err != nil {
		return err
	}
	s.PlannedIndex = 65536 + int(binary.NativeEndian.Uint32(token[:])&0x3fffffff)
	if _, err := netlink.LinkByIndex(s.PlannedIndex); err == nil {
		return transaction.ErrConflict
	} else {
		var missing netlink.LinkNotFoundError
		if !errors.As(err, &missing) {
			return err
		}
	}
	raw, err := os.ReadFile("/proc/sys/net/ipv6/conf/default/use_tempaddr")
	if err != nil {
		return err
	}
	temp, err := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 32)
	if err != nil {
		return err
	}
	req := bridgeProbeRequest{Bridge: *s, Temp: int32(temp), Costs: costs}
	data, err := json.Marshal(req)
	if err != nil {
		return err
	}
	parent, err := os.Open("/proc/self/ns/net")
	if err != nil {
		return err
	}
	defer parent.Close()
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, exe, "--probe-bridge")
	cmd.ExtraFiles = []*os.File{parent}
	cmd.SysProcAttr = &syscall.SysProcAttr{Cloneflags: unix.CLONE_NEWNET}
	if os.Geteuid() != 0 {
		cmd.SysProcAttr = &syscall.SysProcAttr{Cloneflags: unix.CLONE_NEWUSER | unix.CLONE_NEWNET, UidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getuid(), Size: 1}}, GidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getgid(), Size: 1}}, GidMappingsEnableSetgroups: false}
	}
	cmd.Stdin = bytes.NewReader(data)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("isolated link probe: %w (%s)", err, stderr.String())
	}
	if err = json.Unmarshal(out, proof); err != nil {
		return err
	}
	s.Created, s.Marked, s.Configured = proof.Stages[0], proof.Stages[1], proof.Stages[2]
	return nil
}

// RunBridgeProbe runs in a short-lived namespace. No host sysctl is written.
func RunBridgeProbe() error {
	parent, err := os.Readlink("/proc/self/fd/3")
	if err != nil {
		return err
	}
	self, err := os.Readlink("/proc/self/ns/net")
	if err != nil {
		return err
	}
	if err = tc.VerifyProbeNamespaces(parent, self); err != nil {
		return err
	}
	var req bridgeProbeRequest
	if err = json.NewDecoder(os.Stdin).Decode(&req); err != nil {
		return err
	}
	s := req.Bridge
	if (s.Kind != "bridge" && s.Kind != "ifb") || s.PlannedIndex < 2 {
		return errors.New("invalid bridge probe")
	}
	var p bridgeProof
	err = createPlannedLink(context.Background(), s, func(i int) error {
		l, e := netlink.LinkByName(s.Name)
		if e != nil {
			return e
		}
		p.Stages[i], e = fingerprintWithDefaults(l, false, false, false, &req.Temp)
		return e
	})
	if err != nil {
		return err
	}
	if s.Kind == "ifb" {
		return json.NewEncoder(os.Stdout).Encode(p)
	}
	br, err := netlink.LinkByName(s.Name)
	if err != nil {
		return err
	}
	for i, cost := range req.Costs {
		d := &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: fmt.Sprintf("nlproof%d", i)}}
		if err = netlink.LinkAdd(d); err != nil {
			return err
		}
		if err = netlink.LinkSetMaster(d, br); err != nil {
			return err
		}
		l, e := netlink.LinkByName(d.Name)
		if e != nil {
			return e
		}
		_, p.Ports[i], e = portFingerprintWithCost(l, cost)
		if e != nil {
			return e
		}
	}
	return json.NewEncoder(os.Stdout).Encode(p)
}

func (b *LinkSteps) verifyInterruptedCreation(ctx context.Context, s linkSpec, l netlink.Link) error {
	a := l.Attrs()
	if a == nil || a.Index != s.PlannedIndex || s.PlannedIndex == 0 {
		return transaction.ErrConflict
	}
	unmarked := a.Alias == ""
	if unmarked {
		s.Alias = ""
	}
	fp, err := b.inspectOwned(ctx, s, l)
	if err != nil {
		return err
	}
	if (unmarked && fp != s.Created) || (!unmarked && fp != s.Marked && fp != s.Configured) {
		return fmt.Errorf("%w: unexpected interrupted link configuration", transaction.ErrConflict)
	}
	return tc.VerifyNoDeviceFilters(a.Index)
}

func (b *LinkSteps) verifyPlannedMembers(ctx context.Context, s bridgePortSpec) error {
	links, err := netlink.LinkList()
	if err != nil {
		return err
	}
	found, previous := false, false
	for _, l := range links {
		a := l.Attrs()
		if a == nil {
			return transaction.ErrConflict
		}
		if a.MasterIndex != s.Bridge.PlannedIndex {
			continue
		}
		switch a.Index {
		case s.Index:
			found = true
		case s.PreviousIndex:
			prior, e := b.bridgePortState(ctx, bridgePortSpec{Bridge: s.Bridge, Index: s.PreviousIndex, Target: s.PreviousTarget, Physical: s.PreviousPhysical, Provenance: s.PreviousProvenance, Baseline: s.PreviousBase, RootQdisc: s.PreviousRoot})
			if e != nil {
				return e
			}
			if !prior.Attached || prior.Details != s.PreviousDetails {
				return transaction.ErrConflict
			}
			previous = true
		default:
			return fmt.Errorf("%w: unexpected bridge member", transaction.ErrConflict)
		}
	}
	if !found || previous != (s.PreviousIndex != 0) {
		return transaction.ErrConflict
	}
	br, err := netlink.LinkByIndex(s.Bridge.PlannedIndex)
	if err != nil {
		return err
	}
	if br.Attrs().Name != s.Bridge.Name || br.Attrs().Flags&net.FlagUp != 0 {
		return transaction.ErrConflict
	}
	addresses, err := netlink.AddrList(br, netlink.FAMILY_ALL)
	if err != nil {
		return err
	}
	if len(addresses) != 0 {
		return transaction.ErrConflict
	}
	facts, err := agent.ReadInlinePortFacts(ctx, b.ManagementInterface)
	if err != nil {
		return err
	}
	if facts.RuleNames[s.Bridge.Name] || facts.RouteIndexes[s.Bridge.PlannedIndex] {
		return transaction.ErrConflict
	}
	neighbors, err := netlink.NeighList(s.Bridge.PlannedIndex, unix.AF_BRIDGE)
	if err != nil {
		return err
	}
	if !onlyDefaultBridgeNeighbors(neighbors, s.Bridge.PlannedIndex, br.Attrs().HardwareAddr) {
		return transaction.ErrConflict
	}
	qs, err := tc.ObserveQdiscs(br.Attrs().Index)
	if err != nil {
		return err
	}
	if len(qs) > 1 || len(qs) == 1 && !implicitNoqueue(qs[0]) {
		return transaction.ErrConflict
	}
	return tc.VerifyNoDeviceFilters(br.Attrs().Index)
}
