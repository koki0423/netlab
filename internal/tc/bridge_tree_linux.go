//go:build linux

package tc

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/vishvananda/netlink"
	"netlab/internal/domain"
)

// The only pfifo_fast configuration currently reproduced is the kernel's
// standard three-band priority map. Never silently normalize custom maps.
var standardPFIFO = func() []byte {
	options := []byte{0, 0, 0, 0, 1, 2, 2, 2, 1, 2, 0, 0, 1, 1, 1, 1, 1, 1, 1, 1}
	binary.NativeEndian.PutUint32(options, 3)
	return options
}()

// BridgeTree describes the semantically restorable part of a qdisc tree.
// Handles, statistics and the kernel qdisc reference count (tcm_info) are
// intentionally excluded from Fingerprint.
type BridgeTree struct {
	Kind        string
	Handle      uint32
	Queues      int
	Fingerprint string
}

func standardPFIFOQdisc(q ObservedQdisc) bool {
	return q.Kind == "pfifo_fast" && len(q.Unsupported) == 0 && bytes.Equal(q.Options, standardPFIFO) && (q.Handle == 0 || (q.Handle&0xffff == 0 && q.Handle != ownedIFBHandle && q.Handle != 0xffff0000))
}

func treeFingerprint(kind string, queues int) string {
	h := sha256.Sum256([]byte(fmt.Sprintf("netlab-bridge-tree-v1:%s:%d", kind, queues)))
	return hex.EncodeToString(h[:])
}

// ClassifyBridgeTree accepts only standard pfifo_fast root or mq with exactly
// one standard leaf per transmit queue. It does not inspect device filters.
func ClassifyBridgeTree(qs []ObservedQdisc, txQueues int) (BridgeTree, error) {
	var tree BridgeTree
	var roots []ObservedQdisc
	for _, q := range qs {
		if q.Parent == netlink.HANDLE_ROOT {
			roots = append(roots, q)
		}
	}
	if len(roots) != 1 {
		return tree, errors.New("expected exactly one qdisc root")
	}
	root := roots[0]
	if root.Kind == "pfifo_fast" {
		if len(qs) != 1 || !standardPFIFOQdisc(root) {
			return tree, errors.New("unsupported pfifo_fast configuration")
		}
		tree = BridgeTree{Kind: root.Kind, Handle: root.Handle}
	} else if root.Kind == "mq" {
		if root.Handle&0xffff != 0 || root.Handle == ownedIFBHandle || root.Handle == 0xffff0000 || len(root.Unsupported) != 0 || len(root.Options) != 0 || txQueues < 1 || txQueues > 1024 || len(qs) != txQueues+1 {
			return tree, errors.New("unsupported mq root or transmit queue count")
		}
		seen := make(map[uint32]bool, txQueues)
		handles := make(map[uint32]bool, txQueues)
		for _, q := range qs {
			if q.Parent == netlink.HANDLE_ROOT {
				continue
			}
			queue := q.Parent & 0xffff
			if q.Parent&0xffff0000 != root.Handle || queue == 0 || int(queue) > txQueues || seen[queue] || !standardPFIFOQdisc(q) || (q.Handle != 0 && (q.Handle == root.Handle || handles[q.Handle])) {
				return tree, errors.New("unsupported mq leaf or queue parent")
			}
			seen[queue] = true
			if q.Handle != 0 {
				handles[q.Handle] = true
			}
		}
		tree = BridgeTree{Kind: root.Kind, Handle: root.Handle, Queues: txQueues}
	} else {
		return tree, errors.New("unsupported bridge tree root")
	}
	tree.Fingerprint = treeFingerprint(tree.Kind, tree.Queues)
	return tree, nil
}

// ObserveBridgeTree also checks every qdisc attachment point for filters.
func ObserveBridgeTree(index int) (BridgeTree, error) {
	return observeTree(index, "")
}
func observeTree(index int, ingress string) (BridgeTree, error) {
	link, err := netlink.LinkByIndex(index)
	if err != nil {
		return BridgeTree{}, err
	}
	if link.Attrs() == nil {
		return BridgeTree{}, errors.New("link attributes unavailable")
	}
	qs, err := rootTreeQdiscs(index, ingress)
	if err != nil {
		return BridgeTree{}, err
	}
	tree, err := ClassifyBridgeTree(qs, link.Attrs().NumTxQueues)
	if err != nil {
		return BridgeTree{}, err
	}
	if err = verifyTreeFilters(index, ingress); err != nil {
		return BridgeTree{}, err
	}
	for _, q := range qs {
		if q.Handle != 0 {
			if err = verifyTreeParent(index, q.Handle, ingress); err != nil {
				return BridgeTree{}, err
			}
		}
	}
	return tree, nil
}

const bridgeRestoreRoot uint32 = 0xf1010000
const bridgeRestoreLeafMajor = 0xf200

// BridgeTreeRestoring identifies only the exact intermediate mq tree created
// by RestoreBridgeTree. Unknown leaves, filters and unexpected handles fail
// closed. The caller must also verify the journal and bridge ownership.
func BridgeTreeRestoring(index, queues int, defaultKind string) (bool, error) {
	return treeRestoring(index, queues, defaultKind, "")
}
func treeRestoring(index, queues int, defaultKind, ingress string) (bool, error) {
	link, err := netlink.LinkByIndex(index)
	if err != nil {
		return false, err
	}
	if link.Attrs() == nil || link.Attrs().NumTxQueues != queues || queues < 1 || queues > 1024 {
		return false, errors.New("transmit queue count changed")
	}
	qs, err := rootTreeQdiscs(index, ingress)
	if err != nil {
		return false, err
	}
	if len(qs) != queues+1 {
		return false, errors.New("unexpected restoring qdisc count")
	}
	if err = verifyTreeFilters(index, ingress); err != nil {
		return false, err
	}
	seen := make(map[uint32]bool, queues)
	root := false
	for _, q := range qs {
		if q.Parent == netlink.HANDLE_ROOT {
			if root || q.Kind != "mq" || q.Handle != bridgeRestoreRoot || len(q.Options) != 0 || len(q.Unsupported) != 0 {
				return false, errors.New("unexpected restoring mq root")
			}
			root = true
		} else {
			n := q.Parent & 0xffff
			if q.Parent&0xffff0000 != bridgeRestoreRoot || n == 0 || int(n) > queues || seen[n] {
				return false, errors.New("unexpected restoring mq parent")
			}
			seen[n] = true
			if q.Handle == netlink.MakeHandle(uint16(bridgeRestoreLeafMajor+int(n)), 0) && standardPFIFOQdisc(q) {
				// A leaf already replaced by this recovery.
			} else if q.Handle == 0 && q.Kind == defaultKind {
				switch defaultKind {
				case "pfifo_fast":
					if !standardPFIFOQdisc(q) {
						return false, errors.New("unexpected default pfifo_fast leaf")
					}
				case "fq_codel":
					q.Parent = netlink.HANDLE_ROOT
					if err = validateDefaultFQCodel(q, link.Attrs().MTU); err != nil {
						return false, err
					}
				default:
					return false, errors.New("unsupported default qdisc during mq restoration")
				}
			} else {
				return false, errors.New("unexpected restoring mq leaf")
			}
		}
		if q.Handle != 0 {
			if err = verifyTreeParent(index, q.Handle, ingress); err != nil {
				return false, err
			}
		}
	}
	if !root || len(seen) != queues {
		return false, errors.New("incomplete restoring mq tree")
	}
	return true, nil
}

// AddBridgeTreeNetem checks the semantic baseline immediately before replacing
// its root. The kernel removes all mq leaves together with the root.
func AddBridgeTreeNetem(index int, p domain.Profile, limits domain.Limits, seed uint64, baseline string) error {
	tree, err := ObserveBridgeTree(index)
	if err != nil {
		return err
	}
	if baseline == "" || tree.Fingerprint != baseline {
		return errors.New("bridge tree baseline changed")
	}
	q, err := BuildNetem(index, ownedIFBHandle, p, limits)
	if err != nil {
		return err
	}
	return replaceSeeded(q, seed)
}

// RestoreBridgeTree is idempotent across every root/leaf replacement. The
// caller records the intended tree and seed durably before applying netem.
func RestoreBridgeTree(index int, p domain.Profile, limits domain.Limits, seed uint64, applied, baseline, kind, defaultKind string, queues int) error {
	return restoreTree(index, p, limits, seed, applied, baseline, kind, defaultKind, queues, "")
}
func restoreTree(index int, p domain.Profile, limits domain.Limits, seed uint64, applied, baseline, kind, defaultKind string, queues int, ingress string) error {
	if baseline == "" || baseline != treeFingerprint(kind, queues) || (kind != "pfifo_fast" && kind != "mq") || (kind == "pfifo_fast" && queues != 0) || (kind == "mq" && (queues < 1 || queues > 1024)) {
		return errors.New("invalid recorded bridge tree")
	}
	qs, err := rootTreeQdiscs(index, ingress)
	if err != nil {
		return err
	}
	if len(qs) == 1 && qs[0].Kind == "netem" {
		var current string
		var e error
		if ingress == "" {
			current, e = VerifyIFBNetem(index, p, limits, seed)
		} else {
			current, e = VerifyDuplexNetem(index, p, limits, seed, ingress)
		}
		if e != nil {
			return e
		}
		if e = verifyTreeParent(index, ownedIFBHandle, ingress); e != nil {
			return e
		}
		if applied != "" && current != applied {
			return errors.New("bridge netem fingerprint changed")
		}
		if e = verifyTreeFilters(index, ingress); e != nil {
			return e
		}
		if kind == "mq" {
			currentDefault, e := CurrentDefaultQdisc()
			if e != nil {
				return e
			}
			if currentDefault != defaultKind || (defaultKind != "fq_codel" && defaultKind != "pfifo_fast") {
				return errors.New("unsupported or changed default qdisc")
			}
		}
		q := &netlink.GenericQdisc{QdiscAttrs: netlink.QdiscAttrs{LinkIndex: index, Handle: bridgeRestoreRoot, Parent: netlink.HANDLE_ROOT}, QdiscType: kind}
		if e = netlink.QdiscReplace(q); e != nil {
			return fmt.Errorf("restore %s root: %w", kind, e)
		}
	}
	if kind == "mq" {
		if _, err = treeRestoring(index, queues, defaultKind, ingress); err != nil {
			return err
		}
		for n := 1; n <= queues; n++ {
			qs, err = rootTreeQdiscs(index, ingress)
			if err != nil {
				return err
			}
			var leaf *ObservedQdisc
			for i := range qs {
				if qs[i].Parent == bridgeRestoreRoot|uint32(n) {
					leaf = &qs[i]
					break
				}
			}
			if leaf == nil {
				return errors.New("restoring mq leaf disappeared")
			}
			if leaf.Handle == netlink.MakeHandle(uint16(bridgeRestoreLeafMajor+n), 0) && standardPFIFOQdisc(*leaf) {
				continue
			}
			if _, err = treeRestoring(index, queues, defaultKind, ingress); err != nil {
				return err
			}
			q := &netlink.GenericQdisc{QdiscAttrs: netlink.QdiscAttrs{LinkIndex: index, Handle: netlink.MakeHandle(uint16(bridgeRestoreLeafMajor+n), 0), Parent: bridgeRestoreRoot | uint32(n)}, QdiscType: "pfifo_fast"}
			if err = netlink.QdiscReplace(q); err != nil {
				return fmt.Errorf("restore mq queue %d: %w", n, err)
			}
		}
	}
	tree, err := observeTree(index, ingress)
	if err != nil {
		return err
	}
	if tree.Fingerprint != baseline || tree.Handle != bridgeRestoreRoot {
		return errors.New("bridge tree baseline did not restore")
	}
	return nil
}
