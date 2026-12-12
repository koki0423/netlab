//go:build linux

package topology

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"

	"netlab/internal/tc"
	"netlab/internal/transaction"
)

type legacyProofKey struct{}

func (b *LinkSteps) WithLegacyOwned(ctx context.Context, proofs []transaction.LegacyStepProof) (context.Context, error) {
	if b == nil || b.Guard == nil {
		return nil, errors.New("legacy target guard unavailable")
	}
	copyProofs := make([]transaction.LegacyStepProof, len(proofs))
	for i, p := range proofs {
		if p.Target == "" || p.Seed == 0 || p.Profile.Validate(b.Limits) != nil {
			return nil, transaction.ErrConflict
		}
		if p.Fingerprint != "" {
			if len(p.Fingerprint) != 64 {
				return nil, transaction.ErrConflict
			}
			if _, err := hex.DecodeString(p.Fingerprint); err != nil {
				return nil, transaction.ErrConflict
			}
		}
		if p.BaselineFingerprint != "" {
			if len(p.BaselineFingerprint) != 64 {
				return nil, transaction.ErrConflict
			}
			if _, err := hex.DecodeString(p.BaselineFingerprint); err != nil {
				return nil, transaction.ErrConflict
			}
		}
		copyProofs[i] = p
		if p.Profile.RateBPS != nil {
			v := *p.Profile.RateBPS
			copyProofs[i].Profile.RateBPS = &v
		}
	}
	return context.WithValue(ctx, legacyProofKey{}, copyProofs), nil
}

func (b *LinkSteps) matchesLegacyRoot(ctx context.Context, target string, index int, q tc.ObservedQdisc) (bool, error) {
	proofs, _ := ctx.Value(legacyProofKey{}).([]transaction.LegacyStepProof)
	identity, err := b.Guard(ctx, target)
	if err != nil {
		return false, err
	}
	if identity.ID != target || identity.Index != index || (identity.Physical && identity.Provenance == "") {
		return false, transaction.ErrConflict
	}
	boot, err := currentBootID()
	if err != nil {
		return false, err
	}
	digest := sha256.Sum256([]byte(boot + "\x00" + target + "\x00" + identity.Provenance + "\x00" + q.Fingerprint))
	salted := hex.EncodeToString(digest[:])
	for _, candidate := range proofs {
		if candidate.Target != target {
			continue
		}
		if supportedIngressRoot(q) && candidate.BaselineFingerprint != "" && candidate.BaselineFingerprint == salted {
			return true, nil
		}
		if q.Kind != "netem" {
			continue
		}
		raw, e := tc.VerifyLegacyRoot(index, candidate.Profile, b.Limits, candidate.Seed)
		if e != nil || raw != q.Fingerprint {
			continue
		}
		if candidate.Fingerprint == "" || candidate.Fingerprint == salted {
			return true, nil
		}
	}
	return false, nil
}

// Only a currently observed, seeded netem with no filters is exempted from
// the IFB reference scan. Pending operations can supply both before and after
// candidates because either may be present following an interrupted call.
func (b *LinkSteps) verifiedLegacyRoots(ctx context.Context) (map[int]bool, error) {
	proofs, _ := ctx.Value(legacyProofKey{}).([]transaction.LegacyStepProof)
	byTarget := map[string][]transaction.LegacyStepProof{}
	for _, proof := range proofs {
		byTarget[proof.Target] = append(byTarget[proof.Target], proof)
	}
	result := map[int]bool{}
	boot, err := currentBootID()
	if err != nil {
		return nil, err
	}
	for target, candidates := range byTarget {
		identity, e := b.Guard(ctx, target)
		if e != nil {
			return nil, e
		}
		if identity.ID != target || identity.Index <= 0 || (identity.Physical && identity.Provenance == "") || result[identity.Index] {
			return nil, transaction.ErrConflict
		}
		qs, e := tc.ObserveQdiscs(identity.Index)
		if e != nil {
			return nil, e
		}
		var root *tc.ObservedQdisc
		for i := range qs {
			if qs[i].Parent == 0xffffffff {
				if root != nil {
					return nil, transaction.ErrConflict
				}
				root = &qs[i]
			}
		}
		if root == nil || root.Kind != "netem" {
			continue
		}
		matched := false
		for _, candidate := range candidates {
			raw, e := tc.VerifyLegacyRoot(identity.Index, candidate.Profile, b.Limits, candidate.Seed)
			if e != nil {
				continue
			}
			digest := sha256.Sum256([]byte(boot + "\x00" + target + "\x00" + identity.Provenance + "\x00" + raw))
			if candidate.Fingerprint != "" && candidate.Fingerprint != hex.EncodeToString(digest[:]) {
				continue
			}
			matched = true
			break
		}
		if !matched {
			return nil, fmt.Errorf("%w: legacy egress identity changed", transaction.ErrConflict)
		}
		if e = tc.VerifyNoDeviceFilters(identity.Index); e != nil {
			if len(qs) == 2 {
				continue
			}
			return nil, e
		}
		result[identity.Index] = true
	}
	return result, nil
}
