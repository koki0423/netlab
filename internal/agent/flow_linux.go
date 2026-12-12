//go:build linux

package agent

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"strings"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
	"netlab/internal/config"
	"netlab/internal/flow"
)

const flowCapacity = 10000
const flowTop = 100
const flowSocketBuffer = 1 << 20

type FlowControl struct {
	cfg       config.Config
	mu        sync.Mutex
	snapshot  flow.Snapshot
	aggregate *flow.Aggregator
	cancel    context.CancelFunc
	done      chan struct{}
}

func NewFlowControl(cfg config.Config) *FlowControl {
	return &FlowControl{cfg: cfg, snapshot: flow.Snapshot{Status: "idle", Flows: []flow.Entry{}}}
}

func flowTarget(cfg config.Config, links []Interface, id, mode string) (Interface, error) {
	if !cfg.Flow.Enabled || !cfg.Control.ManagementPhysicallySeparated {
		return Interface{}, errors.New("flow monitoring disabled")
	}
	for _, item := range links {
		if item.ID != id {
			continue
		}
		allowed := false
		for _, entry := range cfg.Control.AllowedInterfaces {
			mac, e := net.ParseMAC(entry.MAC)
			if e != nil {
				return Interface{}, e
			}
			if entry.Name == item.Name && mac.String() == item.MAC {
				allowed = true
				break
			}
		}
		if !allowed || item.Name == cfg.ManagementInterface || (item.Kind != "device" && item.Kind != "veth") || (item.Kind == "device" && item.PhysicalPath == "") || item.EncapType != "ether" || item.Wireless || item.XDPAttached {
			return Interface{}, errors.New("flow target protected")
		}
		if mode != "endpoint" && mode != "inline_ingress" {
			return Interface{}, errors.New("invalid flow mode")
		}
		if mode == "endpoint" && item.MasterIndex != nil {
			return Interface{}, errors.New("endpoint target has a master")
		}
		for _, reason := range item.ProtectedReasons {
			if reason != "management_connection_unverified" {
				return Interface{}, fmt.Errorf("flow target protected: %s", reason)
			}
		}
		return item, nil
	}
	return Interface{}, errors.New("flow target not found")
}
func htons(value uint16) uint16 {
	var b [2]byte
	*(*uint16)(unsafe.Pointer(&b[0])) = value
	return uint16(b[0])<<8 | uint16(b[1])
}

func setFlowDirection(fd int, mode string, setOption func(int, int, int, int) error) error {
	if mode != "inline_ingress" {
		return nil
	}
	err := setOption(fd, unix.SOL_PACKET, unix.PACKET_IGNORE_OUTGOING, 1)
	if errors.Is(err, unix.ENOPROTOOPT) {
		log.Printf("inline flow capture: PACKET_IGNORE_OUTGOING unavailable, filtering outgoing frames after receive")
		return nil
	}
	if err != nil {
		return fmt.Errorf("set packet direction: %w", err)
	}
	return nil
}

func openFlowSocket(ifindex int, mode string) (int, error) {
	// Protocol zero delays delivery until bind, so both the direction filter
	// and the interface selection apply to the very first queued frame.
	fd, err := unix.Socket(unix.AF_PACKET, unix.SOCK_RAW|unix.SOCK_NONBLOCK|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return -1, fmt.Errorf("open packet socket: %w", err)
	}
	if err := setFlowDirection(fd, mode, unix.SetsockoptInt); err != nil {
		_ = unix.Close(fd)
		return -1, err
	}
	if err := unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_RCVBUF, flowSocketBuffer); err != nil {
		_ = unix.Close(fd)
		return -1, fmt.Errorf("set packet receive buffer: %w", err)
	}
	if err := unix.Bind(fd, &unix.SockaddrLinklayer{Protocol: htons(unix.ETH_P_ALL), Ifindex: ifindex}); err != nil {
		_ = unix.Close(fd)
		return -1, fmt.Errorf("bind packet socket: %w", err)
	}
	return fd, nil
}

func (c *FlowControl) Start(parent context.Context, target, secondary, mode string, seconds int) (flow.Snapshot, error) {
	if target == "" || len(target) > 256 || len(secondary) > 256 || secondary == target || (secondary != "" && mode != "inline_ingress") || seconds < 1 || seconds > 300 {
		return flow.Snapshot{}, errors.New("invalid capture request")
	}
	links, err := ReadInterfacesContext(parent, c.cfg.ManagementInterface)
	if err != nil {
		return flow.Snapshot{}, err
	}
	item, err := flowTarget(c.cfg, links, target, mode)
	if err != nil {
		return flow.Snapshot{}, err
	}
	items := []Interface{item}
	if secondary != "" {
		other, e := flowTarget(c.cfg, links, secondary, mode)
		if e != nil {
			return flow.Snapshot{}, e
		}
		if item.MasterIndex == nil || other.MasterIndex == nil || *item.MasterIndex != *other.MasterIndex {
			return flow.Snapshot{}, errors.New("inline ports must share a bridge")
		}
		items = append(items, other)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.done != nil {
		return flow.Snapshot{}, errors.New("capture already active")
	}
	agg, err := flow.NewAggregator(flowCapacity)
	if err != nil {
		return flow.Snapshot{}, err
	}
	fds := make([]int, 0, len(items))
	for _, item := range items {
		fd, e := openFlowSocket(item.Index, mode)
		if e != nil {
			for _, f := range fds {
				_ = unix.Close(f)
			}
			return flow.Snapshot{}, e
		}
		fds = append(fds, fd)
	}
	ctx, cancel := context.WithCancel(parent)
	now := time.Now()
	c.aggregate = agg
	c.cancel = cancel
	c.done = make(chan struct{})
	c.snapshot = flow.Snapshot{Status: "running", Target: target, SecondaryTarget: secondary, Mode: mode, StartedMS: now.UnixMilli(), ExpiresMS: now.Add(time.Duration(seconds) * time.Second).UnixMilli(), Flows: []flow.Entry{}}
	go c.capture(ctx, fds, items, mode, time.Duration(seconds)*time.Second, c.done)
	return c.snapshot, nil
}
func (c *FlowControl) capture(ctx context.Context, fds []int, items []Interface, mode string, duration time.Duration, done chan struct{}) {
	status, message := "completed", ""
	defer func() {
		for _, fd := range fds {
			_ = unix.Close(fd)
		}
		c.mu.Lock()
		c.snapshot.Status = status
		c.snapshot.Error = message
		c.snapshot.EndedMS = time.Now().UnixMilli()
		c.cancel = nil
		c.done = nil
		close(done)
		c.mu.Unlock()
	}()
	deadline := time.Now().Add(duration)
	nextCheck := time.Now().Add(5 * time.Second)
	batch := newFlowBatch()
	defer batch.clear()
	lastStats := time.Now()
	for {
		if ctx.Err() != nil {
			status = "stopped"
			break
		}
		if !time.Now().Before(deadline) {
			break
		}
		if time.Now().After(nextCheck) {
			links, err := ReadInterfacesContext(ctx, c.cfg.ManagementInterface)
			if err != nil {
				status = "failed"
				message = "target verification failed"
				break
			}
			for _, item := range items {
				current, e := flowTarget(c.cfg, links, item.ID, mode)
				if e != nil || current.Index != item.Index || current.PhysicalPath != item.PhysicalPath || current.PermanentMAC != item.PermanentMAC || (len(items) > 1 && (current.MasterIndex == nil || item.MasterIndex == nil || *current.MasterIndex != *item.MasterIndex)) {
					status = "failed"
					message = "target identity or protection changed"
					break
				}
			}
			if status == "failed" {
				break
			}
			nextCheck = time.Now().Add(5 * time.Second)
		}
		poll := make([]unix.PollFd, len(fds))
		for i, fd := range fds {
			poll[i] = unix.PollFd{Fd: int32(fd), Events: unix.POLLIN}
		}
		_, err := unix.Poll(poll, 200)
		if err != nil && err != unix.EINTR {
			status = "failed"
			message = "packet polling failed"
			break
		}
		for i, p := range poll {
			if p.Revents&(unix.POLLERR|unix.POLLHUP|unix.POLLNVAL) != 0 {
				status = "failed"
				message = "packet socket failed"
				break
			}
			if p.Revents&unix.POLLIN != 0 {
				count, e := batch.receive(fds[i])
				for j := 0; j < count; j++ {
					addr := batch.addresses[j]
					if batch.messages[j].Hdr.Namelen < uint32(unsafe.Sizeof(unix.RawSockaddrLinklayer{})) || addr.Family != unix.AF_PACKET || int(addr.Ifindex) != items[i].Index {
						status = "failed"
						message = "unexpected packet source"
						break
					}
					direction := "ingress"
					outgoing := addr.Pkttype == unix.PACKET_OUTGOING
					if outgoing {
						direction = "egress"
					}
					n := int(batch.messages[j].Len)
					length := n
					if length > flowHeaderSize {
						length = flowHeaderSize
					}
					c.aggregate.Add(batch.buffers[j][:length], n, items[i].ID, direction, mode == "inline_ingress" && outgoing)
					clear(batch.buffers[j][:])
				}
				if e != nil && e != unix.EAGAIN && e != unix.EINTR {
					status = "failed"
					message = "packet receive failed"
				}
			}
		}
		if status == "failed" {
			break
		}
		if time.Since(lastStats) >= time.Second {
			for _, fd := range fds {
				stats, e := unix.GetsockoptTpacketStats(fd, unix.SOL_PACKET, unix.PACKET_STATISTICS)
				if e != nil {
					status = "failed"
					message = "packet loss statistics unavailable"
					break
				}
				c.aggregate.AddCaptureStats(uint64(stats.Packets), uint64(stats.Drops))
			}
			if status == "failed" {
				break
			}
			lastStats = time.Now()
		}
	}
	for _, fd := range fds {
		if stats, err := unix.GetsockoptTpacketStats(fd, unix.SOL_PACKET, unix.PACKET_STATISTICS); err == nil {
			c.aggregate.AddCaptureStats(uint64(stats.Packets), uint64(stats.Drops))
		} else {
			status = "failed"
			message = "packet loss statistics unavailable"
		}
	}
}
func (c *FlowControl) Status() flow.Snapshot {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := c.snapshot
	if c.aggregate != nil {
		out.Counters, out.Flows, out.TrackedFlows = c.aggregate.Snapshot(flowTop)
	}
	return out
}
func (c *FlowControl) Stop(ctx context.Context) (flow.Snapshot, error) {
	c.mu.Lock()
	cancel, done := c.cancel, c.done
	c.mu.Unlock()
	if done == nil {
		return c.Status(), nil
	}
	cancel()
	select {
	case <-done:
		return c.Status(), nil
	case <-ctx.Done():
		return flow.Snapshot{}, ctx.Err()
	}
}
func (c *FlowControl) Request(ctx context.Context, r Request) Response {
	if !c.cfg.Flow.Enabled {
		return Response{Code: "CONTROL_DISABLED", Error: "flow monitoring disabled"}
	}
	if r.User == "" || len(r.User) > 64 || r.Revision != nil || r.Profile != nil || r.SecondaryProfile != nil || r.Disable || r.Preflight || r.PlanID != "" || r.OperationID != "" || r.IdempotencyKey != "" || r.Direction != "" || r.Scenario != nil || r.Bindings != nil || r.RunID != "" {
		return Response{Code: "INVALID_REQUEST", Error: "invalid flow request"}
	}
	var s flow.Snapshot
	var err error
	switch r.Method {
	case "flow_start":
		s, err = c.Start(ctx, r.Target, r.SecondaryTarget, r.FlowMode, r.DurationSeconds)
	case "flow_status":
		if r.Target != "" || r.SecondaryTarget != "" || r.FlowMode != "" || r.DurationSeconds != 0 {
			return Response{Code: "INVALID_REQUEST", Error: "invalid flow request"}
		}
		s = c.Status()
	case "flow_stop":
		if r.Target != "" || r.SecondaryTarget != "" || r.FlowMode != "" || r.DurationSeconds != 0 {
			return Response{Code: "INVALID_REQUEST", Error: "invalid flow request"}
		}
		s, err = c.Stop(ctx)
	default:
		return Response{Code: "INVALID_REQUEST", Error: "unknown flow method"}
	}
	if err != nil {
		log.Printf("flow %s: %v", r.Method, err)
		code := "CONTROL_REJECTED"
		if strings.Contains(err.Error(), "already active") {
			code = "REVISION_CONFLICT"
		}
		return Response{Code: code, Error: "flow monitoring request failed"}
	}
	return Response{Flow: &s}
}
