//go:build linux

package agent

import (
	"context"
	"fmt"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netlink/nl"
	"golang.org/x/sys/unix"
)

// ReadInlinePortFacts gathers fresh observations, including non-default routes.
// Callers must still revalidate immediately before each kernel mutation.
func ReadInlinePortFacts(ctx context.Context, management string) (InlinePortFacts, error) {
	interfaces, err := ReadInterfacesContext(ctx, management)
	if err != nil {
		return InlinePortFacts{}, err
	}
	if err = ctx.Err(); err != nil {
		return InlinePortFacts{}, err
	}
	links, err := netlink.LinkList()
	if err != nil {
		return InlinePortFacts{}, fmt.Errorf("list related links: %w", err)
	}
	routes, err := netlink.RouteListFiltered(netlink.FAMILY_ALL, &netlink.Route{}, netlink.RT_FILTER_TABLE)
	if err != nil {
		return InlinePortFacts{}, fmt.Errorf("list routes: %w", err)
	}
	if err = rejectOpaqueNexthops(); err != nil {
		return InlinePortFacts{}, err
	}
	rules, err := netlink.RuleList(netlink.FAMILY_ALL)
	if err != nil {
		return InlinePortFacts{}, fmt.Errorf("list routing rules: %w", err)
	}
	facts := InlinePortFacts{Interfaces: interfaces, RouteIndexes: map[int]bool{}, AutomaticMulticastOnly: map[int]bool{}, RelatedIndexes: map[int]bool{}, RuleNames: map[string]bool{}, Relations: []LinkRelation{}}
	automaticRoutes := map[int]bool{}
	otherRoutes := map[int]bool{}
	for _, link := range links {
		if err = ctx.Err(); err != nil {
			return InlinePortFacts{}, err
		}
		a := link.Attrs()
		if a == nil {
			return InlinePortFacts{}, fmt.Errorf("link attributes unavailable")
		}
		facts.Relations = append(facts.Relations, LinkRelation{Index: a.Index, ParentIndex: a.ParentIndex, MasterIndex: a.MasterIndex, Kind: link.Type()})
		// Veth peer indexes are not stacked links and need not be in this
		// namespace. VLAN and other stacked devices do represent a dependency.
		if a.ParentIndex > 0 && link.Type() != "veth" {
			facts.RelatedIndexes[a.Index] = true
			facts.RelatedIndexes[a.ParentIndex] = true
		}
		if a.MasterIndex > 0 {
			facts.RelatedIndexes[a.Index] = true
			facts.RelatedIndexes[a.MasterIndex] = true
		}
	}
	for _, route := range routes {
		automatic := route.LinkIndex > 0 && IsAutomaticIPv6MulticastRoute(route, route.LinkIndex)
		if route.LinkIndex > 0 {
			facts.RouteIndexes[route.LinkIndex] = true
			if automatic && !automaticRoutes[route.LinkIndex] {
				automaticRoutes[route.LinkIndex] = true
			} else {
				otherRoutes[route.LinkIndex] = true
			}
		}
		if route.ILinkIndex > 0 {
			facts.RouteIndexes[route.ILinkIndex] = true
			otherRoutes[route.ILinkIndex] = true
		}
		for _, hop := range route.MultiPath {
			if hop != nil && hop.LinkIndex > 0 {
				facts.RouteIndexes[hop.LinkIndex] = true
				otherRoutes[hop.LinkIndex] = true
			}
		}
	}
	for index := range automaticRoutes {
		if !otherRoutes[index] {
			facts.AutomaticMulticastOnly[index] = true
		}
	}
	for _, rule := range rules {
		if rule.IifName != "" {
			facts.RuleNames[rule.IifName] = true
		}
		if rule.OifName != "" {
			facts.RuleNames[rule.OifName] = true
		}
	}
	if err = ctx.Err(); err != nil {
		return InlinePortFacts{}, err
	}
	return facts, nil
}

// IsAutomaticIPv6MulticastRoute accepts only the kernel's ordinary local
// ff00::/8 multicast route; any additional route attributes are rejected.
func IsAutomaticIPv6MulticastRoute(route netlink.Route, index int) bool {
	return index > 0 && route.LinkIndex == index && route.ILinkIndex == 0 && route.Family == unix.AF_INET6 && route.Dst != nil && route.Dst.String() == "ff00::/8" && route.Table == unix.RT_TABLE_LOCAL && int(route.Protocol) == unix.RTPROT_KERNEL && route.Type == unix.RTN_MULTICAST && route.Scope == netlink.SCOPE_UNIVERSE && route.Priority == 256 && route.Tos == 0 && route.Flags == 0 && route.Realm == 0 && route.Src == nil && route.Gw == nil && len(route.MultiPath) == 0 && route.MPLSDst == nil && route.NewDst == nil && route.Encap == nil && route.Via == nil && route.MTU == 0 && !route.MTULock && route.Window == 0 && route.Rtt == 0 && route.RttVar == 0 && route.Ssthresh == 0 && route.Cwnd == 0 && route.AdvMSS == 0 && route.Reordering == 0 && route.Hoplimit == 0 && route.InitCwnd == 0 && route.Features == 0 && route.RtoMin == 0 && !route.RtoMinLock && route.InitRwnd == 0 && route.QuickACK == 0 && route.Congctl == "" && route.FastOpenNoCookie == 0
}

// The netlink library version in use does not expose RTA_NH_ID. Such routes
// refer to separate nexthop objects, so a route with no visible output index
// cannot be assumed unrelated to a candidate port.
func rejectOpaqueNexthops() error {
	const rtaNexthopID = 30
	req := nl.NewNetlinkRequest(unix.RTM_GETROUTE, unix.NLM_F_DUMP)
	routeMessage := &nl.RtMsg{}
	routeMessage.Family = unix.AF_UNSPEC
	req.AddData(routeMessage)
	messages, err := req.Execute(unix.NETLINK_ROUTE, unix.RTM_NEWROUTE)
	if err != nil {
		return fmt.Errorf("inspect route attributes: %w", err)
	}
	for _, message := range messages {
		if len(message) < unix.SizeofRtMsg {
			return fmt.Errorf("short route message")
		}
		attrs, err := nl.ParseRouteAttr(message[unix.SizeofRtMsg:])
		if err != nil {
			return fmt.Errorf("invalid route attributes: %w", err)
		}
		for _, attr := range attrs {
			if attr.Attr.Type&0x3fff == rtaNexthopID {
				return fmt.Errorf("route uses an unsupported nexthop object")
			}
		}
	}
	return nil
}
