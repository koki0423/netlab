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

	"github.com/vishvananda/netlink"
	"netlab/internal/agent"
	"netlab/internal/tc"
	"netlab/internal/transaction"
)

type linkUpSpec struct {
	Link                     linkSpec `json:"link"`
	UpFingerprint            string   `json:"up_fingerprint,omitempty"`
	ActiveLinkFingerprint    string   `json:"active_link_fingerprint,omitempty"`
	BaselineQdiscFingerprint string   `json:"baseline_qdisc_fingerprint,omitempty"`
}

// NewLinkUpStep prepares a dependent IFB activation. The creation step's
// captured identity is bound and persisted before activation begins.
func NewLinkUpStep(create transaction.Step) (transaction.Step, error) {
	s, err := parseLinkStep(create)
	if err != nil {
		return transaction.Step{}, err
	}
	if s.Kind != "ifb" {
		return transaction.Step{}, errors.New("only owned IFB links can be activated")
	}
	data, err := json.Marshal(linkUpSpec{Link: s})
	if err != nil {
		return transaction.Step{}, err
	}
	return transaction.Step{Kind: linkUpKind, Data: data}, nil
}

func parseUpStep(step transaction.Step) (linkUpSpec, error) {
	var up linkUpSpec
	if step.Kind != linkUpKind {
		return up, errors.New("unsupported link-up step")
	}
	dec := json.NewDecoder(bytes.NewReader(step.Data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&up); err != nil {
		return up, err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		if err == nil {
			return up, errors.New("trailing link-up data")
		}
		return up, err
	}
	data, err := json.Marshal(up.Link)
	if err != nil {
		return up, err
	}
	if _, err = parseLinkStep(transaction.Step{Kind: createLinkKind, Data: data}); err != nil {
		return up, err
	}
	if up.Link.Kind != "ifb" {
		return up, errors.New("link-up requires an IFB")
	}
	if up.UpFingerprint != "" {
		if len(up.UpFingerprint) != 64 {
			return up, errors.New("invalid up fingerprint")
		}
		if _, err = hex.DecodeString(up.UpFingerprint); err != nil {
			return up, err
		}
	}
	for _, fp := range []string{up.ActiveLinkFingerprint, up.BaselineQdiscFingerprint} {
		if fp != "" {
			if len(fp) != 64 {
				return up, errors.New("invalid IFB baseline fingerprint")
			}
			if _, err = hex.DecodeString(fp); err != nil {
				return up, err
			}
		}
	}
	return up, nil
}

func (b *LinkSteps) BindCapturedStep(ctx context.Context, index int, steps []transaction.Step) ([]transaction.Step, error) {
	if index < 0 || index >= len(steps) {
		return nil, errors.New("invalid captured step index")
	}
	var bindErr error
	steps, bindErr = bindRedirectSteps(index, steps)
	if bindErr != nil {
		return nil, bindErr
	}
	steps, bindErr = bindBridgePortSteps(index, steps)
	if bindErr != nil {
		return nil, bindErr
	}
	steps, bindErr = b.bindBridgeActivationStep(ctx, index, steps)
	if bindErr != nil {
		return nil, bindErr
	}
	steps, bindErr = bindBridgeNetemSteps(index, steps)
	if bindErr != nil {
		return nil, bindErr
	}
	steps, bindErr = bindDuplexSteps(index, steps)
	if bindErr != nil {
		return nil, bindErr
	}
	if steps[index].Kind == linkUpKind {
		up, err := parseUpStep(steps[index])
		if err != nil {
			return nil, err
		}
		if up.UpFingerprint == "" || up.ActiveLinkFingerprint == "" || up.BaselineQdiscFingerprint == "" {
			return nil, errors.New("captured IFB baseline missing")
		}
		for i := index + 1; i < len(steps); i++ {
			if steps[i].Kind != ifbNetemKind {
				continue
			}
			n, e := parseNetemStep(steps[i])
			if e != nil {
				return nil, e
			}
			if n.Link.Alias != up.Link.Alias {
				continue
			}
			if n.Link != up.Link || n.UpFingerprint != "" || n.ActiveLinkFingerprint != "" || n.BaselineQdiscFingerprint != "" {
				return nil, errors.New("dependent IFB baseline differs")
			}
			n.UpFingerprint = up.UpFingerprint
			n.ActiveLinkFingerprint = up.ActiveLinkFingerprint
			n.BaselineQdiscFingerprint = up.BaselineQdiscFingerprint
			steps[i].Data, e = json.Marshal(n)
			if e != nil {
				return nil, e
			}
		}
		return steps, nil
	}
	if steps[index].Kind != createLinkKind {
		return steps, nil
	}
	created, err := parseLinkStep(steps[index])
	if err != nil {
		return nil, err
	}
	if created.Fingerprint == "" {
		return nil, errors.New("captured identity missing")
	}
	for i := index + 1; i < len(steps); i++ {
		switch steps[i].Kind {
		case linkUpKind:
			up, e := parseUpStep(steps[i])
			if e != nil {
				return nil, e
			}
			if up.Link.Alias != created.Alias {
				continue
			}
			if !unboundLinkMatches(up.Link, created) {
				return nil, errors.New("dependent link identity differs")
			}
			up.Link = created
			steps[i].Data, e = json.Marshal(up)
			if e != nil {
				return nil, e
			}
		case ifbNetemKind:
			n, e := parseNetemStep(steps[i])
			if e != nil {
				return nil, e
			}
			if n.Link.Alias != created.Alias {
				continue
			}
			if !unboundLinkMatches(n.Link, created) {
				return nil, errors.New("dependent link identity differs")
			}
			n.Link = created
			steps[i].Data, e = json.Marshal(n)
			if e != nil {
				return nil, e
			}
		case bridgePortKind:
			port, e := parseBridgePortStep(steps[i])
			if e != nil {
				return nil, e
			}
			if port.Bridge.Alias != created.Alias {
				continue
			}
			if !unboundLinkMatches(port.Bridge, created) {
				return nil, errors.New("dependent bridge identity differs")
			}
			port.Bridge = created
			port.BridgeBefore = created.Fingerprint
			steps[i].Data, e = json.Marshal(port)
			if e != nil {
				return nil, e
			}
		}
	}
	return steps, nil
}

func unboundLinkMatches(before, after linkSpec) bool {
	return before.Name == after.Name && before.MAC == after.MAC && before.Alias == after.Alias && before.BootID == after.BootID && before.Kind == after.Kind && before.Fingerprint == "" && before.QdiscFingerprint == "" && before.StableFingerprint == ""
}

func (b *LinkSteps) inspectUpStep(ctx context.Context, step transaction.Step) (transaction.StepState, error) {
	if b == nil || b.ManagementInterface == "" {
		return transaction.StepConflict, errors.New("management interface required")
	}
	up, err := parseUpStep(step)
	if err != nil {
		return transaction.StepConflict, err
	}
	if up.Link.Fingerprint == "" {
		return transaction.StepConflict, errors.New("initial IFB identity not captured")
	}
	link, err := netlink.LinkByName(up.Link.Name)
	if err != nil {
		return transaction.StepConflict, err
	}
	if link.Attrs().Flags&net.FlagUp == 0 {
		fp, e := b.inspectOwned(ctx, up.Link, link)
		if e != nil {
			return transaction.StepConflict, e
		}
		if fp != up.Link.Fingerprint {
			return transaction.StepConflict, nil
		}
		return transaction.StepBefore, nil
	}
	if up.UpFingerprint == "" {
		return transaction.StepConflict, nil
	}
	fp, err := b.inspectActiveIFB(ctx, up.Link, link)
	if err != nil {
		return transaction.StepConflict, err
	}
	if fp != up.UpFingerprint {
		return transaction.StepConflict, nil
	}
	return transaction.StepAfter, nil
}

func (b *LinkSteps) inspectActiveIFB(ctx context.Context, s linkSpec, link netlink.Link) (string, error) {
	linkFP, err := b.inspectActiveIFBBase(ctx, s, link)
	if err != nil {
		return "", err
	}
	qs, err := tc.ObserveQdiscs(link.Attrs().Index)
	if err != nil {
		return "", err
	}
	if len(qs) != 1 {
		return "", fmt.Errorf("%w: IFB root qdisc unavailable or ambiguous", transaction.ErrConflict)
	}
	if err = tc.ValidateImplicitIFBQdisc(qs[0]); err != nil {
		return "", fmt.Errorf("%w: %v", transaction.ErrConflict, err)
	}
	combined := sha256.Sum256([]byte(linkFP + "\x00" + qs[0].Fingerprint))
	return hex.EncodeToString(combined[:]), nil
}

func (b *LinkSteps) inspectActiveIFBBase(ctx context.Context, s linkSpec, link netlink.Link) (string, error) {
	a := link.Attrs()
	if a == nil || link.Type() != "ifb" || a.Name != s.Name || a.HardwareAddr.String() != s.MAC || a.Alias != s.Alias || a.Flags&net.FlagUp == 0 || a.MasterIndex != 0 || a.ParentIndex != 0 || a.MTU != 1500 || a.Promisc != 0 || a.Allmulti != 0 || (a.Xdp != nil && a.Xdp.Attached) {
		return "", fmt.Errorf("%w: IFB identity or link settings changed", transaction.ErrConflict)
	}
	addresses, err := netlink.AddrList(link, netlink.FAMILY_ALL)
	if err != nil {
		return "", err
	}
	if len(addresses) != 0 {
		return "", fmt.Errorf("%w: IFB has addresses", transaction.ErrConflict)
	}
	facts, err := agent.ReadInlinePortFacts(ctx, b.ManagementInterface)
	if err != nil {
		return "", err
	}
	if facts.RelatedIndexes[a.Index] || facts.RuleNames[a.Name] {
		return "", fmt.Errorf("%w: IFB references related=%t rule=%t", transaction.ErrConflict, facts.RelatedIndexes[a.Index], facts.RuleNames[a.Name])
	}
	if facts.RouteIndexes[a.Index] {
		if err = verifyAutomaticIFBRoutes(a.Index); err != nil {
			return "", err
		}
	}
	return linkFingerprint(link)
}

// Enabling IPv6 may install a kernel multicast route even with address
// generation disabled. No user or otherwise unrecognized route is accepted.
func verifyAutomaticIFBRoutes(index int) error {
	routes, err := netlink.RouteListFiltered(netlink.FAMILY_ALL, &netlink.Route{}, netlink.RT_FILTER_TABLE)
	if err != nil {
		return err
	}
	seen := false
	for _, route := range routes {
		references := route.LinkIndex == index || route.ILinkIndex == index
		for _, hop := range route.MultiPath {
			if hop != nil && hop.LinkIndex == index {
				references = true
			}
		}
		if !references {
			continue
		}
		if seen || !agent.IsAutomaticIPv6MulticastRoute(route, index) {
			return fmt.Errorf("%w: unsupported route references IFB", transaction.ErrConflict)
		}
		seen = true
	}
	return nil
}

func (b *LinkSteps) applyUpStep(ctx context.Context, step transaction.Step) error {
	up, err := parseUpStep(step)
	if err != nil {
		return err
	}
	state, err := b.inspectUpStep(ctx, step)
	if err != nil {
		return err
	}
	if state != transaction.StepBefore {
		return transaction.ErrConflict
	}
	link, err := netlink.LinkByName(up.Link.Name)
	if err != nil {
		return err
	}
	return netlink.LinkSetUp(link)
}
func (b *LinkSteps) captureUpStep(ctx context.Context, step transaction.Step) (transaction.Step, error) {
	up, err := parseUpStep(step)
	if err != nil {
		return step, err
	}
	if up.UpFingerprint != "" {
		return step, errors.New("IFB up state already captured")
	}
	link, err := netlink.LinkByName(up.Link.Name)
	if err != nil {
		return step, err
	}
	up.UpFingerprint, err = b.inspectActiveIFB(ctx, up.Link, link)
	if err != nil {
		return step, err
	}
	up.ActiveLinkFingerprint, err = b.inspectActiveIFBBase(ctx, up.Link, link)
	if err != nil {
		return step, err
	}
	qs, err := tc.ObserveQdiscs(link.Attrs().Index)
	if err != nil {
		return step, err
	}
	if len(qs) != 1 {
		return step, transaction.ErrConflict
	}
	up.BaselineQdiscFingerprint = qs[0].Fingerprint
	combined := sha256.Sum256([]byte(up.ActiveLinkFingerprint + "\x00" + up.BaselineQdiscFingerprint))
	if hex.EncodeToString(combined[:]) != up.UpFingerprint {
		return step, transaction.ErrConflict
	}
	step.Data, err = json.Marshal(up)
	return step, err
}
func (b *LinkSteps) undoUpStep(ctx context.Context, step transaction.Step) error {
	up, err := parseUpStep(step)
	if err != nil {
		return err
	}
	state, err := b.inspectUpStep(ctx, step)
	if err != nil {
		return err
	}
	if state != transaction.StepAfter {
		return transaction.ErrConflict
	}
	link, err := netlink.LinkByName(up.Link.Name)
	if err != nil {
		return err
	}
	fp, err := b.inspectActiveIFB(ctx, up.Link, link)
	if err != nil {
		return err
	}
	if fp != up.UpFingerprint {
		return transaction.ErrConflict
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	return netlink.LinkSetDown(link)
}

// CaptureUndoStep accepts the implicit qdisc retained by the kernel after
// IFB down only when the original owned link configuration still matches.
func (b *LinkSteps) CaptureUndoStep(ctx context.Context, index int, steps []transaction.Step) ([]transaction.Step, error) {
	if index < 0 || index >= len(steps) {
		return nil, errors.New("invalid undo step index")
	}
	if steps[index].Kind == bridgePortKind {
		return b.captureBridgePortUndo(ctx, index, steps)
	}
	if steps[index].Kind != linkUpKind {
		return steps, nil
	}
	up, err := parseUpStep(steps[index])
	if err != nil {
		return nil, err
	}
	link, err := netlink.LinkByName(up.Link.Name)
	if err != nil {
		return nil, err
	}
	if link.Attrs() == nil || link.Attrs().Flags&net.FlagUp != 0 {
		return nil, transaction.ErrConflict
	}
	qs, err := tc.ObserveQdiscs(link.Attrs().Index)
	if err != nil {
		return nil, err
	}
	updated := up.Link
	if len(qs) == 1 {
		if err = tc.ValidateImplicitIFBQdisc(qs[0]); err != nil {
			return nil, err
		}
		updated.QdiscFingerprint = qs[0].Fingerprint
	} else if len(qs) != 0 {
		return nil, transaction.ErrConflict
	}
	fp, err := b.inspectOwned(ctx, updated, link)
	if err != nil {
		return nil, err
	}
	if fp != up.Link.Fingerprint {
		return nil, transaction.ErrConflict
	}
	found := false
	for i := 0; i < index; i++ {
		if steps[i].Kind != createLinkKind {
			continue
		}
		original, e := parseLinkStep(steps[i])
		if e != nil {
			return nil, e
		}
		if original.Alias != up.Link.Alias {
			continue
		}
		if found || original != up.Link {
			return nil, transaction.ErrConflict
		}
		found = true
		steps[i].Data, e = json.Marshal(updated)
		if e != nil {
			return nil, e
		}
	}
	if !found {
		return nil, errors.New("dependent creation record missing")
	}
	up.Link = updated
	steps[index].Data, err = json.Marshal(up)
	if err != nil {
		return nil, err
	}
	return steps, nil
}
