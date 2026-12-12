//go:build linux

// Package tc contains typed traffic-control conversions.
package tc

import (
	"errors"
	"fmt"
	"math"

	"github.com/vishvananda/netlink"
	"netlab/internal/domain"
)

// BuildNetem converts a validated API profile into kernel units. It does not
// inspect or modify the network and is not an authorization decision.
func BuildNetem(index int, handle uint32, p domain.Profile, limits domain.Limits) (*netlink.Netem, error) {
	if index <= 0 || handle == 0 {
		return nil, errors.New("interface index and handle are required")
	}
	if err := p.Validate(limits); err != nil {
		return nil, err
	}
	if uint64(p.LimitPackets) > math.MaxUint32 {
		return nil, errors.New("limit exceeds kernel representation")
	}
	tick := netlink.TickInUsec()
	if tick <= 0 || math.IsNaN(tick) || math.IsInf(tick, 0) {
		return nil, errors.New("kernel clock conversion unavailable")
	}
	convert := func(name string, ms float64) (uint32, error) {
		us := ms * 1000
		rounded := math.Round(us)
		if math.Abs(us-rounded) > 1e-6 || rounded > math.MaxUint32 || rounded*tick > math.MaxUint32 || (rounded > 0 && rounded*tick < 1) {
			return 0, fmt.Errorf("%s cannot be represented by kernel clock", name)
		}
		return uint32(rounded), nil
	}
	delay, err := convert("delay_ms", p.DelayMS)
	if err != nil {
		return nil, err
	}
	jitter, err := convert("jitter_ms", p.JitterMS)
	if err != nil {
		return nil, err
	}
	percent := func(name string, v float64) (float32, error) {
		f := float32(v)
		if (v > 0 && netlink.Percentage2u32(f) == 0) || (v < 100 && f >= 100) {
			return 0, fmt.Errorf("%s cannot be represented by kernel", name)
		}
		return f, nil
	}
	loss, err := percent("loss_pct", p.LossPct)
	if err != nil {
		return nil, err
	}
	duplicate, err := percent("duplicate_pct", p.DuplicatePct)
	if err != nil {
		return nil, err
	}
	corrupt, err := percent("corrupt_pct", p.CorruptPct)
	if err != nil {
		return nil, err
	}
	reorder, err := percent("reorder_pct", p.ReorderPct)
	if err != nil {
		return nil, err
	}
	var rate uint64
	if p.RateBPS != nil {
		if *p.RateBPS > 1<<53-1 {
			return nil, errors.New("rate_bps exceeds exact JSON integer range")
		}
		if *p.RateBPS%8 != 0 {
			return nil, errors.New("rate_bps must be divisible by 8 for netem")
		}
		rate = uint64(*p.RateBPS / 8)
	}
	attrs := netlink.QdiscAttrs{LinkIndex: index, Handle: handle, Parent: netlink.HANDLE_ROOT}
	return netlink.NewNetem(attrs, netlink.NetemQdiscAttrs{Latency: delay, Jitter: jitter, Limit: uint32(p.LimitPackets), Loss: loss, Duplicate: duplicate, CorruptProb: corrupt, ReorderProb: reorder, Rate64: rate}), nil
}
