//go:build linux

package topology

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"reflect"

	"github.com/vishvananda/netlink"
	"netlab/internal/tc"
	"netlab/internal/transaction"
)

func (b *LinkSteps) ValidateSharedLegacy(owner transaction.StepTransaction) error {
	if !owner.SharedLegacy || owner.Kind != "" || len(owner.Steps) != 5 {
		return transaction.ErrConflict
	}
	ingress, err := parseIngressQdiscStep(owner.Steps[3])
	if err != nil || !ingress.SharedLegacy || ingress.Target != owner.Target {
		return transaction.ErrConflict
	}
	redirect, err := parseRedirectStep(owner.Steps[4])
	if err != nil || !reflect.DeepEqual(redirect.Ingress, ingress) {
		return transaction.ErrConflict
	}
	return nil
}

func (b *LinkSteps) VerifySharedLegacyRoot(ctx context.Context, target string, owned transaction.Owned) error {
	id, err := b.Guard(ctx, target)
	if err != nil {
		return err
	}
	if id.ID != target || id.Index <= 0 || (id.Physical && id.Provenance == "") {
		return transaction.ErrConflict
	}
	raw, err := tc.VerifyLegacyRoot(id.Index, owned.Profile, b.Limits, owned.OwnershipSeed)
	if err != nil {
		return err
	}
	boot, err := currentBootID()
	if err != nil {
		return err
	}
	h := sha256.Sum256([]byte(boot + "\x00" + target + "\x00" + id.Provenance + "\x00" + raw))
	if hex.EncodeToString(h[:]) != owned.Fingerprint {
		return transaction.ErrConflict
	}
	return nil
}

func (b *LinkSteps) WithSharedEgress(ctx context.Context, owner transaction.StepTransaction) (context.Context, error) {
	if err := b.ValidateSharedLegacy(owner); err != nil {
		return nil, err
	}
	if err := b.VerifyFinalSteps(ctx, owner.Steps); err != nil {
		return nil, err
	}
	r, err := parseRedirectStep(owner.Steps[4])
	if err != nil {
		return nil, err
	}
	ifb, err := netlink.LinkByName(r.Netem.Link.Name)
	if err != nil || ifb.Attrs() == nil {
		return nil, transaction.ErrConflict
	}
	return tc.WithOwnedIngress(ctx, tc.IngressCompatibility{Index: r.Ingress.Index, Fingerprint: r.Ingress.IngressFingerprint, IFBIndex: ifb.Attrs().Index, Handle: r.Handle, Cookie: r.Cookie}), nil
}

func (b *LinkSteps) RebindSharedIngress(ctx context.Context, owner transaction.StepTransaction) (transaction.StepTransaction, error) {
	if err := b.ValidateSharedLegacy(owner); err != nil {
		return owner, err
	}
	if err := b.VerifyFinalSteps(ctx, owner.Steps); err != nil {
		return owner, err
	}
	ingress, err := parseIngressQdiscStep(owner.Steps[3])
	if err != nil {
		return owner, err
	}
	qs, err := tc.EndpointQdiscs(ingress.Index)
	if err != nil {
		return owner, err
	}
	var root *tc.ObservedQdisc
	for i := range qs {
		if qs[i].Parent == netlink.HANDLE_ROOT {
			if root != nil {
				return owner, transaction.ErrConflict
			}
			root = &qs[i]
		}
	}
	if root == nil || !supportedIngressRoot(*root) {
		return owner, transaction.ErrConflict
	}
	valid, err := b.matchesLegacyRoot(ctx, owner.Target, ingress.Index, *root)
	if err != nil || !valid {
		return owner, transaction.ErrConflict
	}
	ingress.RootFingerprint = root.Fingerprint
	ingress.SharedLegacy = false
	owner.Steps[3].Data, err = json.Marshal(ingress)
	if err != nil {
		return owner, err
	}
	r, err := parseRedirectStep(owner.Steps[4])
	if err != nil {
		return owner, err
	}
	r.Ingress = ingress
	owner.Steps[4].Data, err = json.Marshal(r)
	if err != nil {
		return owner, err
	}
	owner.SharedLegacy = false
	if err = b.VerifyFinalSteps(ctx, owner.Steps); err != nil {
		return owner, err
	}
	return owner, nil
}
