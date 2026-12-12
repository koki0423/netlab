//go:build linux

package agent

import (
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

type tcpObserver struct {
	mu       sync.Mutex
	sampled  time.Time
	snapshot TCPSnapshot
}

func (o *tcpObserver) Snapshot() TCPSnapshot {
	o.mu.Lock()
	defer o.mu.Unlock()
	if time.Since(o.sampled) < time.Second {
		return o.snapshot
	}
	now := time.Now()
	out := TCPSnapshot{TimestampMS: now.UnixMilli(), Scope: "host", Status: "available", Connections: []TCPConnection{}}
	failed := 0
	for _, family := range []uint8{unix.AF_INET, unix.AF_INET6} {
		rows, err := netlink.SocketDiagTCPInfo(family)
		if err != nil {
			failed++
			continue
		}
		for _, row := range rows {
			if row == nil || row.InetDiagMsg == nil || row.InetDiagMsg.State != netlink.TCP_ESTABLISHED {
				continue
			}
			item := row.InetDiagMsg
			out.Total++
			if len(out.Connections) >= 100 {
				out.Truncated = true
				continue
			}
			entry := TCPConnection{Local: net.JoinHostPort(item.ID.Source.String(), fmt.Sprint(item.ID.SourcePort)), Remote: net.JoinHostPort(item.ID.Destination.String(), fmt.Sprint(item.ID.DestinationPort)), InterfaceIndex: item.ID.Interface, State: item.State}
			if row.TCPInfo != nil {
				v := row.TCPInfo.Total_retrans
				entry.TotalRetrans = &v
				if row.TCPInfo.Rtt > 0 {
					rtt := float64(row.TCPInfo.Rtt) / 1000
					entry.RTTMS = &rtt
				}
			}
			out.Connections = append(out.Connections, entry)
		}
	}
	if failed == 2 {
		out.Status = "unavailable"
		out.Error = "TCP observation unavailable"
	} else if failed > 0 {
		out.Status = "partial"
		out.Error = "Some address families could not be observed"
	}
	o.sampled = now
	o.snapshot = out
	return out
}
