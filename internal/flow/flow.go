// Package flow provides bounded, payload-free flow accounting.
package flow

import (
	"encoding/binary"
	"errors"
	"net/netip"
	"sort"
	"sync"
)

type Key struct {
	Interface       string `json:"interface"`
	Source          string `json:"source"`
	Destination     string `json:"destination"`
	SourcePort      uint16 `json:"source_port"`
	DestinationPort uint16 `json:"destination_port"`
	Protocol        string `json:"protocol"`
	Direction       string `json:"direction"`
}
type Entry struct {
	Key     Key    `json:"key"`
	Packets uint64 `json:"packets,string"`
	Bytes   uint64 `json:"bytes,string"`
}
type Counters struct {
	Observed              uint64 `json:"observed,string"`
	Accounted             uint64 `json:"accounted,string"`
	Unsupported           uint64 `json:"unsupported,string"`
	Truncated             uint64 `json:"truncated,string"`
	CapacityDrops         uint64 `json:"capacity_drops,string"`
	IgnoredOutgoing       uint64 `json:"ignored_outgoing,string"`
	CapturePackets        uint64 `json:"capture_packets,string"`
	CaptureDrops          uint64 `json:"capture_drops,string"`
	CaptureStatsAvailable bool   `json:"capture_stats_available"`
}
type Snapshot struct {
	Status          string   `json:"status"`
	Target          string   `json:"target"`
	SecondaryTarget string   `json:"secondary_target,omitempty"`
	Mode            string   `json:"mode"`
	StartedMS       int64    `json:"started_ms"`
	EndedMS         int64    `json:"ended_ms,omitempty"`
	ExpiresMS       int64    `json:"expires_ms"`
	Error           string   `json:"error,omitempty"`
	Counters        Counters `json:"counters"`
	Flows           []Entry  `json:"flows"`
	TrackedFlows    int      `json:"tracked_flows"`
}

var ErrUnsupported = errors.New("unsupported packet")
var ErrTruncated = errors.New("truncated packet header")

// ParseFrame parses only headers; payload is neither returned nor retained.
// Noninitial fragments and unsupported extension headers are not attributed.
func ParseFrame(frame []byte, direction string) (Key, error) {
	var k Key
	k.Direction = direction
	if len(frame) < 14 {
		return k, ErrTruncated
	}
	ether := binary.BigEndian.Uint16(frame[12:14])
	off := 14
	for n := 0; ether == 0x8100 || ether == 0x88a8; n++ {
		if n >= 2 {
			return k, ErrUnsupported
		}
		if len(frame) < off+4 {
			return k, ErrTruncated
		}
		ether = binary.BigEndian.Uint16(frame[off+2 : off+4])
		off += 4
	}
	var proto byte
	switch ether {
	case 0x0800:
		if len(frame) < off+20 {
			return k, ErrTruncated
		}
		if frame[off]>>4 != 4 {
			return k, ErrUnsupported
		}
		ihl := int(frame[off]&15) * 4
		if ihl < 20 {
			return k, ErrUnsupported
		}
		if len(frame) < off+ihl {
			return k, ErrTruncated
		}
		total := int(binary.BigEndian.Uint16(frame[off+2 : off+4]))
		if total < ihl {
			return k, ErrUnsupported
		}
		if binary.BigEndian.Uint16(frame[off+6:off+8])&0x1fff != 0 {
			return k, ErrUnsupported
		}
		proto = frame[off+9]
		k.Source = netip.AddrFrom4([4]byte(frame[off+12 : off+16])).String()
		k.Destination = netip.AddrFrom4([4]byte(frame[off+16 : off+20])).String()
		off += ihl
		if total-ihl < 4 {
			return k, ErrUnsupported
		}
	case 0x86dd:
		if len(frame) < off+40 {
			return k, ErrTruncated
		}
		if frame[off]>>4 != 6 {
			return k, ErrUnsupported
		}
		payload := int(binary.BigEndian.Uint16(frame[off+4 : off+6]))
		if payload == 0 {
			return k, ErrUnsupported
		}
		proto = frame[off+6]
		var src, dst [16]byte
		copy(src[:], frame[off+8:off+24])
		copy(dst[:], frame[off+24:off+40])
		k.Source = netip.AddrFrom16(src).String()
		k.Destination = netip.AddrFrom16(dst).String()
		off += 40
		for n := 0; proto == 0 || proto == 43 || proto == 60 || proto == 44; n++ {
			if n >= 8 {
				return k, ErrUnsupported
			}
			if len(frame) < off+8 {
				return k, ErrTruncated
			}
			next := frame[off]
			size := 8
			if proto == 44 {
				if binary.BigEndian.Uint16(frame[off+2:off+4])&0xfff8 != 0 {
					return k, ErrUnsupported
				}
			} else {
				size = (int(frame[off+1]) + 1) * 8
			}
			if size > payload {
				return k, ErrUnsupported
			}
			if len(frame) < off+size {
				return k, ErrTruncated
			}
			off += size
			payload -= size
			proto = next
		}
		if payload < 4 {
			return k, ErrUnsupported
		}
	default:
		return k, ErrUnsupported
	}
	if proto == 6 {
		k.Protocol = "tcp"
	} else if proto == 17 {
		k.Protocol = "udp"
	} else {
		return k, ErrUnsupported
	}
	if len(frame) < off+4 {
		return k, ErrTruncated
	}
	k.SourcePort = binary.BigEndian.Uint16(frame[off : off+2])
	k.DestinationPort = binary.BigEndian.Uint16(frame[off+2 : off+4])
	return k, nil
}

// Aggregator bounds memory by rejecting previously unseen keys at capacity.
type Aggregator struct {
	mu       sync.Mutex
	max      int
	entries  map[Key]Entry
	counters Counters
}

func NewAggregator(max int) (*Aggregator, error) {
	if max < 1 || max > 100000 {
		return nil, errors.New("invalid flow capacity")
	}
	return &Aggregator{max: max, entries: make(map[Key]Entry)}, nil
}
func (a *Aggregator) Add(frame []byte, wireBytes int, target, direction string, ignore bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if ignore {
		a.counters.IgnoredOutgoing++
		return
	}
	a.counters.Observed++
	key, err := ParseFrame(frame, direction)
	if err != nil {
		if errors.Is(err, ErrTruncated) {
			a.counters.Truncated++
		} else {
			a.counters.Unsupported++
		}
		return
	}
	key.Interface = target
	entry, ok := a.entries[key]
	if !ok && len(a.entries) >= a.max {
		a.counters.CapacityDrops++
		return
	}
	if wireBytes < len(frame) {
		wireBytes = len(frame)
	}
	entry.Key = key
	entry.Packets++
	entry.Bytes += uint64(wireBytes)
	a.entries[key] = entry
	a.counters.Accounted++
}
func (a *Aggregator) AddCaptureStats(packets, drops uint64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.counters.CaptureStatsAvailable = true
	a.counters.CapturePackets += packets
	a.counters.CaptureDrops += drops
}
func (a *Aggregator) Snapshot(top int) (Counters, []Entry, int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]Entry, 0, len(a.entries))
	for _, v := range a.entries {
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Bytes != out[j].Bytes {
			return out[i].Bytes > out[j].Bytes
		}
		return out[i].Key.Source < out[j].Key.Source
	})
	count := len(out)
	if top >= 0 && len(out) > top {
		out = out[:top]
	}
	return a.counters, out, count
}
