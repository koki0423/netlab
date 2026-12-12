package agent

import (
	"errors"
	"fmt"

	"netlab/internal/config"
)

// InlinePortFacts contains observations that must be refreshed immediately
// before each topology mutation. RouteIndexes includes all route tables and
// multipath nexthops. RelatedIndexes contains links participating in an upper
// or lower link relationship.
type InlinePortFacts struct {
	Interfaces   []Interface
	RouteIndexes map[int]bool
	// AutomaticMulticastOnly marks interfaces whose only routes are the
	// validated kernel-created IPv6 multicast route.
	AutomaticMulticastOnly map[int]bool
	RelatedIndexes         map[int]bool
	RuleNames              map[string]bool
	Relations              []LinkRelation
}

type LinkRelation struct {
	Index       int
	ParentIndex int
	MasterIndex int
	Kind        string
}

// CheckInlinePort revalidates an existing data port. A nonzero expectedMaster
// permits only the explicitly identified NetLab bridge, never another master.
func CheckInlinePort(c config.Config, facts InlinePortFacts, id string, expectedMaster int) (Interface, error) {
	if expectedMaster < 0 || facts.RouteIndexes == nil || facts.RuleNames == nil || facts.Relations == nil {
		return Interface{}, errors.New("inline port observations unavailable")
	}
	links := append([]Interface(nil), facts.Interfaces...)
	index := -1
	for i := range links {
		if links[i].ID == id {
			if index != -1 {
				return Interface{}, errors.New("ambiguous port identity")
			}
			index = i
		}
	}
	if index < 0 {
		return Interface{}, errors.New("port identity not found")
	}
	port := links[index]
	actualMaster := 0
	if port.MasterIndex != nil {
		actualMaster = *port.MasterIndex
	}
	if actualMaster != expectedMaster {
		return Interface{}, errors.New("port master differs")
	}
	links[index].MasterIndex = nil
	checked, err := CheckControlTarget(c, links, id)
	if err != nil {
		return Interface{}, err
	}
	if len(port.Addresses) != 0 || (facts.RouteIndexes[port.Index] && !facts.AutomaticMulticastOnly[port.Index]) || facts.RuleNames[port.Name] {
		return Interface{}, errors.New("port has an address, route, or routing rule")
	}
	seen := false
	for _, r := range facts.Relations {
		if r.Index == port.Index {
			if seen || r.MasterIndex != expectedMaster || (r.ParentIndex > 0 && r.Kind != "veth") {
				return Interface{}, errors.New("port relationship changed")
			}
			seen = true
		}
		if r.Index != port.Index && ((r.ParentIndex == port.Index && r.Kind != "veth") || r.MasterIndex == port.Index) {
			return Interface{}, errors.New("port has dependent links")
		}
	}
	if !seen {
		return Interface{}, errors.New("port relationship missing")
	}
	checked.MasterIndex = port.MasterIndex
	return checked, nil
}

// CheckInlinePorts accepts only explicitly allowed, unconfigured Ethernet
// ports. The management path must already be physically separated.
func CheckInlinePorts(c config.Config, facts InlinePortFacts, first, second string) (Interface, Interface, error) {
	if first == "" || second == "" || first == second {
		return Interface{}, Interface{}, errors.New("two different ports are required")
	}
	a, err := CheckControlTarget(c, facts.Interfaces, first)
	if err != nil {
		return Interface{}, Interface{}, fmt.Errorf("first port: %w", err)
	}
	b, err := CheckControlTarget(c, facts.Interfaces, second)
	if err != nil {
		return Interface{}, Interface{}, fmt.Errorf("second port: %w", err)
	}
	if a.Index <= 0 || b.Index <= 0 || a.Index == b.Index || a.MAC == b.MAC {
		return Interface{}, Interface{}, errors.New("port identity is ambiguous")
	}
	for _, port := range []Interface{a, b} {
		if len(port.Addresses) != 0 {
			return Interface{}, Interface{}, fmt.Errorf("port %s has an IP address", port.Name)
		}
		if facts.RouteIndexes == nil || facts.RelatedIndexes == nil || facts.RuleNames == nil {
			return Interface{}, Interface{}, errors.New("route, rule or link relationship observations are unavailable")
		}
		if facts.RouteIndexes[port.Index] && !facts.AutomaticMulticastOnly[port.Index] {
			return Interface{}, Interface{}, fmt.Errorf("port %s has a route", port.Name)
		}
		if facts.RelatedIndexes[port.Index] {
			return Interface{}, Interface{}, fmt.Errorf("port %s has a related link", port.Name)
		}
		if facts.RuleNames[port.Name] {
			return Interface{}, Interface{}, fmt.Errorf("port %s is referenced by a routing rule", port.Name)
		}
	}
	return a, b, nil
}
