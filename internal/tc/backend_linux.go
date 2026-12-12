//go:build linux

package tc

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/vishvananda/netlink"
	"netlab/internal/domain"
	"netlab/internal/transaction"
)

type Identity struct {
	ID         string
	Index      int
	Physical   bool
	Provenance string
}

// Guard must re-evaluate the configured allowlist, management path and link identity.
type Guard func(context.Context, string) (Identity, error)
type Backend struct {
	guard         Guard
	limits        domain.Limits
	bootID        string
	probe         func(context.Context) error
	probeMu       sync.Mutex
	probeVerified bool
}

func NewBackend(guard Guard, limits domain.Limits, probe func(context.Context) error) (*Backend, error) {
	if guard == nil || probe == nil {
		return nil, errors.New("target guard and isolated capability probe are required")
	}
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return nil, fmt.Errorf("read boot identity: %w", err)
	}
	id := strings.TrimSpace(string(boot))
	if id == "" {
		return nil, errors.New("empty boot identity")
	}
	return &Backend{guard: guard, limits: limits, bootID: id, probe: probe}, nil
}
func (b *Backend) ensureCapability(ctx context.Context) error {
	b.probeMu.Lock()
	defer b.probeMu.Unlock()
	if b.probeVerified {
		return nil
	}
	if err := b.probe(ctx); err != nil {
		return fmt.Errorf("kernel capability unavailable: %w", err)
	}
	b.probeVerified = true
	return nil
}
func (b *Backend) observe(ctx context.Context, target string) (Identity, ObservedQdisc, transaction.Snapshot, error) {
	if err := ctx.Err(); err != nil {
		return Identity{}, ObservedQdisc{}, transaction.Snapshot{}, err
	}
	identity, err := b.guard(ctx, target)
	if err != nil {
		return Identity{}, ObservedQdisc{}, transaction.Snapshot{}, err
	}
	if identity.ID != target || identity.Index <= 0 {
		return Identity{}, ObservedQdisc{}, transaction.Snapshot{}, errors.New("target identity mismatch")
	}
	if identity.Physical && identity.Provenance == "" {
		return Identity{}, ObservedQdisc{}, transaction.Snapshot{}, errors.New("physical device identity unavailable")
	}
	qs, err := EndpointQdiscs(identity.Index)
	if err != nil {
		return Identity{}, ObservedQdisc{}, transaction.Snapshot{}, err
	}
	var q ObservedQdisc
	if len(qs) == 1 {
		q = qs[0]
	} else if isRootWithIngress(qs) {
		q, err = compatibleLegacyRoot(ctx, identity.Index, qs)
		if err != nil {
			return Identity{}, ObservedQdisc{}, transaction.Snapshot{}, fmt.Errorf("target %s: %w", target, err)
		}
	} else {
		kinds := make([]string, 0, len(qs))
		for _, item := range qs {
			kinds = append(kinds, item.Kind)
		}
		return Identity{}, ObservedQdisc{}, transaction.Snapshot{}, fmt.Errorf("target %s: unsupported qdisc tree (%s)", target, strings.Join(kinds, ", "))
	}
	if q.Parent != netlink.HANDLE_ROOT || len(q.Unsupported) > 0 {
		return Identity{}, ObservedQdisc{}, transaction.Snapshot{}, errors.New("unsupported qdisc attributes or parent")
	}
	// With ingress, compatibleLegacyRoot has already checked all parents
	// and the exact redirect. A standalone root must be filter-free, including
	// on rollback after a pending operation.
	if len(qs) == 1 && (q.Kind == "netem" || q.Kind == "fq_codel") {
		if err = VerifyNoDeviceFilters(identity.Index); err != nil {
			return Identity{}, ObservedQdisc{}, transaction.Snapshot{}, err
		}
		if q.Handle != 0 {
			if err = VerifyNoQdiscFilters(identity.Index, q.Handle); err != nil {
				return Identity{}, ObservedQdisc{}, transaction.Snapshot{}, err
			}
		}
	}
	s := transaction.Snapshot{Target: target, Fingerprint: b.digest(identity)(q.Fingerprint), QdiscKind: q.Kind, QdiscHandle: q.Handle, CanForget: treeKind(q.Kind) || q.Kind == "noqueue" && q.Handle == 0 && len(q.Options) == 0, Physical: identity.Physical}
	if q.Kind == "fq_codel" && q.Handle == 0 {
		s.Tree = transaction.RootTree{Kind: "fq_codel", Default: "fq_codel"}
		s.CanForget = ValidateRestorableRoot(q, identity.Index) == nil
	}
	if treeKind(q.Kind) {
		t, e := recordedTree(identity.Index, q.Fingerprint, rawDigest)
		if e != nil {
			return Identity{}, ObservedQdisc{}, transaction.Snapshot{}, e
		}
		if t.Kind != q.Kind {
			return Identity{}, ObservedQdisc{}, transaction.Snapshot{}, transaction.ErrConflict
		}
		k, e := treeDefault(t.Kind)
		if e != nil {
			return Identity{}, ObservedQdisc{}, transaction.Snapshot{}, e
		}
		s.Tree = transaction.RootTree{Kind: t.Kind, Queues: t.Queues, Default: k}
	}
	if err = ctx.Err(); err != nil {
		return Identity{}, ObservedQdisc{}, transaction.Snapshot{}, err
	}
	return identity, q, s, nil
}

// An ownership proof is meaningful only for a single root plus ingress qdisc.
// In particular, an mq root with multiple leaves is not an ingress setup.
func isRootWithIngress(qs []ObservedQdisc) bool {
	if len(qs) != 2 {
		return false
	}
	root, ingress := 0, 0
	for _, q := range qs {
		if q.Parent == netlink.HANDLE_ROOT {
			root++
		}
		if q.Parent == netlink.HANDLE_INGRESS && q.Kind == "ingress" && q.Handle == netlink.MakeHandle(0xffff, 0) {
			ingress++
		}
	}
	return root == 1 && ingress == 1
}
func (b *Backend) Inspect(ctx context.Context, target string) (transaction.Snapshot, error) {
	_, _, s, err := b.observe(ctx, target)
	return s, err
}
func (b *Backend) Validate(ctx context.Context, s transaction.Snapshot, p domain.Profile, disable bool) error {
	if err := b.ensureCapability(ctx); err != nil {
		return err
	}
	identity, q, current, err := b.observe(ctx, s.Target)
	if err != nil {
		return err
	}
	if current.Fingerprint != s.Fingerprint || (s.Profile == nil && current.Tree != s.Tree) {
		return transaction.ErrConflict
	}
	if !disable {
		if _, err = BuildNetem(identity.Index, netlink.MakeHandle(0xca01, 0), p, b.limits); err != nil {
			return err
		}
	}
	if s.Profile == nil {
		if disable {
			return errors.New("no owned profile to disable")
		}
		if treeKind(q.Kind) || q.Kind == "fq_codel" {
			return ValidateEndpointRoot(q, identity.Index)
		}
		if q.Kind != "noqueue" || q.Handle != 0 || len(q.Options) != 0 {
			return errors.New("existing qdisc is not a verified implicit noqueue")
		}
		return nil
	}
	if s.OwnershipSeed == 0 || q.Kind != "netem" || q.Handle != netlink.MakeHandle(0xca01, 0) {
		return errors.New("existing qdisc is not owned")
	}
	if s.BaselineFingerprint == "" {
		return errors.New("original baseline is missing")
	}
	fingerprint, err := b.Verify(ctx, s, *s.Profile, s.OwnershipSeed, false)
	if err != nil {
		return err
	}
	if fingerprint != s.Fingerprint {
		return transaction.ErrConflict
	}
	return nil
}
func (b *Backend) Apply(ctx context.Context, before transaction.Snapshot, p domain.Profile, seed uint64, disable bool) error {
	if err := b.Validate(ctx, before, p, disable); err != nil {
		return err
	}
	identity, _, observed, err := b.observe(ctx, before.Target)
	if err != nil {
		return err
	}
	if observed.Fingerprint != before.Fingerprint || (before.Profile == nil && observed.Tree != before.Tree) {
		return transaction.ErrConflict
	}
	if disable {
		if err = ctx.Err(); err != nil {
			return err
		}
		if ok, e := b.restoreRecordedTree(ctx, identity, before.Tree, before.BaselineFingerprint, *before.Profile, before.OwnershipSeed); ok || e != nil {
			return e
		}
		q := &netlink.GenericQdisc{QdiscAttrs: netlink.QdiscAttrs{LinkIndex: identity.Index, Handle: netlink.MakeHandle(0xca01, 0), Parent: netlink.HANDLE_ROOT}, QdiscType: "netem"}
		return netlink.QdiscDel(q)
	}
	q, err := BuildNetem(identity.Index, netlink.MakeHandle(0xca01, 0), p, b.limits)
	if err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	if before.Profile == nil {
		if treeKind(observed.QdiscKind) || observed.QdiscKind == "fq_codel" {
			return replaceSeeded(q, seed)
		}
		return addSeeded(q, seed)
	}
	return changeSeeded(q, seed)
}
func (b *Backend) Verify(ctx context.Context, before transaction.Snapshot, p domain.Profile, seed uint64, disable bool) (string, error) {
	identity, q, s, err := b.observe(ctx, before.Target)
	if err != nil {
		return "", err
	}
	if disable {
		if before.BaselineFingerprint == "" || ValidateEndpointRoot(q, identity.Index) != nil || s.Fingerprint != before.BaselineFingerprint {
			return "", transaction.ErrConflict
		}
		return s.Fingerprint, nil
	}
	if q.Kind != "netem" || q.Handle != netlink.MakeHandle(0xca01, 0) {
		return "", transaction.ErrConflict
	}
	want, err := BuildNetem(identity.Index, q.Handle, p, b.limits)
	if err != nil {
		return "", err
	}
	if err = verifySeededOptions(q.Options, want, seed); err != nil {
		return "", err
	}
	return s.Fingerprint, nil
}
func (b *Backend) Rollback(ctx context.Context, before transaction.Snapshot, p domain.Profile, seed uint64, disable, applied bool) error {
	identity, _, current, err := b.observe(ctx, before.Target)
	if err != nil && before.Profile == nil && before.Tree.Kind == "mq" { // Resume only the exact journaled intermediate root and leaves.
		id, e := b.guard(ctx, before.Target)
		if e != nil {
			return e
		}
		if id.ID != before.Target || id.Physical != before.Physical {
			return transaction.ErrConflict
		}
		ok, e := b.restoreRecordedTree(ctx, id, before.Tree, before.Fingerprint, p, seed)
		if !ok && e == nil {
			return transaction.ErrConflict
		}
		return e
	}
	if err != nil {
		return err
	}
	if current.Fingerprint == before.Fingerprint {
		return nil
	}
	if disable && !applied {
		return errors.New("disable outcome is ambiguous; manual recovery is required")
	}
	verified, err := b.Verify(ctx, before, p, seed, disable)
	if err != nil {
		return err
	}
	if verified != current.Fingerprint {
		return transaction.ErrConflict
	}
	identityAgain, _, again, err := b.observe(ctx, before.Target)
	if err != nil {
		return err
	}
	if identityAgain.Index != identity.Index || again.Fingerprint != current.Fingerprint {
		return transaction.ErrConflict
	}
	if before.Profile == nil {
		if ok, e := b.restoreRecordedTree(ctx, identity, before.Tree, before.Fingerprint, p, seed); ok || e != nil {
			return e
		}
		q := &netlink.GenericQdisc{QdiscAttrs: netlink.QdiscAttrs{LinkIndex: identity.Index, Handle: netlink.MakeHandle(0xca01, 0), Parent: netlink.HANDLE_ROOT}, QdiscType: "netem"}
		if err = netlink.QdiscDel(q); err != nil {
			return err
		}
	} else {
		old, err := BuildNetem(identity.Index, netlink.MakeHandle(0xca01, 0), *before.Profile, b.limits)
		if err != nil {
			return err
		}
		if disable {
			if treeKind(current.QdiscKind) || current.QdiscKind == "fq_codel" {
				err = replaceSeeded(old, before.OwnershipSeed)
			} else {
				err = addSeeded(old, before.OwnershipSeed)
			}
		} else {
			err = changeSeeded(old, before.OwnershipSeed)
		}
		if err != nil {
			return err
		}
	}
	_, _, restored, err := b.observe(ctx, before.Target)
	if err != nil {
		return err
	}
	if restored.Fingerprint != before.Fingerprint {
		return errors.New("restored qdisc differs from recovery record")
	}
	return nil
}
func (b *Backend) digest(id Identity) func(string) string {
	return func(fp string) string {
		return deviceDigest(b.bootID, id, fp)
	}
}
func deviceDigest(boot string, id Identity, fp string) string {
	h := sha256.Sum256([]byte(boot + "\x00" + id.ID + "\x00" + id.Provenance + "\x00" + fp))
	return hex.EncodeToString(h[:])
}

func (b *Backend) CurrentBootID() string { return b.bootID }

func (b *Backend) VerifyRebootBaseline(ctx context.Context, target string, owner transaction.Owned, previousBoot string) error {
	id, q, s, err := b.observe(ctx, target)
	if err != nil {
		return err
	}
	if previousBoot == "" || previousBoot == b.bootID || !id.Physical || !s.CanForget || s.Protected || s.Tree != owner.Tree || (!treeKind(q.Kind) && q.Kind != "fq_codel") {
		return transaction.ErrProtected
	}
	link, err := net.InterfaceByIndex(id.Index)
	if err != nil {
		return err
	}
	dir := filepath.Join("/sys/class/net", link.Name)
	device, err := filepath.EvalSymlinks(filepath.Join(dir, "device"))
	if err != nil {
		return err
	}
	physical, permanent, ok := strings.Cut(id.Provenance, "\x00")
	if !ok || physical != device || len(link.HardwareAddr) != 6 || link.HardwareAddr[0]&1 != 0 || id.ID != fmt.Sprintf("%d:%s:%s", link.Index, link.Name, link.HardwareAddr) {
		return transaction.ErrProtected
	}
	if permanent == "" {
		// Linux can omit IFLA_PERM_ADDRESS while the current address is
		// the permanent one (NET_ADDR_PERM). Preserve the original digest.
		kind, err := os.ReadFile(filepath.Join(dir, "addr_assign_type"))
		if err != nil {
			return err
		}
		if strings.TrimSpace(string(kind)) != "0" {
			return transaction.ErrProtected
		}
	} else if permanent != link.HardwareAddr.String() {
		return transaction.ErrProtected
	}
	if deviceDigest(previousBoot, id, q.Fingerprint) != owner.BaselineFingerprint {
		return transaction.ErrProtected
	}
	return ctx.Err()
}
func (b *Backend) restoreRecordedTree(ctx context.Context, id Identity, record transaction.RootTree, baseline string, p domain.Profile, seed uint64) (bool, error) {
	if record.Kind == "fq_codel" {
		return false, RequireDefaultFQCodel()
	}
	t, err := recordedTree(id.Index, baseline, b.digest(id))
	if err != nil {
		return false, err
	}
	if record.Kind != t.Kind || record.Queues != t.Queues {
		return false, transaction.ErrConflict
	}
	if t.Kind == "" {
		return false, nil
	}
	k, err := treeDefault(t.Kind)
	if err != nil {
		return true, err
	}
	if k != record.Default {
		return true, transaction.ErrConflict
	}
	ingress := ""
	if proof, ok := ctx.Value(ingressCompatibilityKey{}).(IngressCompatibility); ok && proof.Index == id.Index {
		if err = VerifyOnlyOwnedIngressFilters(id.Index, proof.IFBIndex, proof.Handle, proof.Cookie); err != nil {
			return true, err
		}
		ingress = proof.Fingerprint
	}
	if err = ctx.Err(); err != nil {
		return true, err
	}
	return true, restoreTree(id.Index, p, b.limits, seed, "", t.Fingerprint, t.Kind, record.Default, t.Queues, ingress)
}
