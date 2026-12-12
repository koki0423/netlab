//go:build linux

package agent

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
	"netlab/internal/scenario"
	"netlab/internal/transaction"
)

const maxMessage = 4 << 20

// RemoveStaleAgentSocket may be called only after the journal proves a previous
// Agent session ended abnormally and the journal lock is held. It never removes
// a live socket, a different owner's file, or anything in a shared directory.
func RemoveStaleAgentSocket(path string) (result error) {
	name := filepath.Base(path)
	if name == "." || name == string(os.PathSeparator) {
		return errors.New("invalid socket filename")
	}
	fd, err := unix.Open(filepath.Dir(path), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("open socket directory: %w", err)
	}
	dir := os.NewFile(uintptr(fd), "agent-socket-directory")
	defer func() {
		if e := dir.Close(); e != nil {
			result = errors.Join(result, fmt.Errorf("close socket directory: %w", e))
		}
	}()
	parent, err := dir.Stat()
	if err != nil {
		return fmt.Errorf("inspect socket directory: %w", err)
	}
	stat, ok := parent.Sys().(*syscall.Stat_t)
	if !ok || !parent.IsDir() || stat.Uid != uint32(os.Geteuid()) || parent.Mode().Perm()&0022 != 0 {
		return errors.New("socket directory is not exclusively controlled by the agent")
	}
	// Resolve every later lookup relative to the open directory. Renaming an
	// ancestor cannot redirect our probe or removal to a different directory.
	anchored := fmt.Sprintf("/proc/self/fd/%d/%s", fd, name)
	before, err := os.Lstat(anchored)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect existing socket: %w", err)
	}
	stat, ok = before.Sys().(*syscall.Stat_t)
	if !ok || before.Mode()&os.ModeSocket == 0 || stat.Uid != uint32(os.Geteuid()) {
		return errors.New("existing socket path is not owned by the agent")
	}
	conn, err := net.DialTimeout("unix", anchored, time.Second)
	if err == nil {
		if closeErr := conn.Close(); closeErr != nil {
			return fmt.Errorf("close live socket probe: %w", closeErr)
		}
		return errors.New("existing agent socket is still listening")
	}
	if !errors.Is(err, syscall.ECONNREFUSED) {
		return fmt.Errorf("verify stale socket: %w", err)
	}
	after, err := os.Lstat(anchored)
	if err != nil {
		return fmt.Errorf("reinspect socket path: %w", err)
	}
	if !os.SameFile(before, after) {
		return errors.New("socket path changed during verification")
	}
	if err = unix.Unlinkat(fd, name, 0); err != nil {
		return fmt.Errorf("remove verified stale socket: %w", err)
	}
	return nil
}

func peerUID(c *net.UnixConn) (uint32, error) {
	raw, err := c.SyscallConn()
	if err != nil {
		return 0, err
	}
	var cred *unix.Ucred
	var opErr error
	if err = raw.Control(func(fd uintptr) { cred, opErr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED) }); err != nil {
		return 0, err
	}
	if opErr != nil {
		return 0, opErr
	}
	return cred.Uid, nil
}

// Serve creates a new socket and rejects peers other than the configured UID.
// A pre-existing path is never removed; operators must inspect stale sockets.
func Serve(ctx context.Context, path string, allowedUID uint32, groupID int, management string) error {
	return serve(ctx, path, allowedUID, groupID, management, nil, nil, nil, nil, "disabled")
}

func ServeWithControl(ctx context.Context, path string, allowedUID uint32, groupID int, management string, manager *transaction.Manager) error {
	if manager == nil {
		return errors.New("transaction manager is required")
	}
	if manager.ScenarioFence() != "" {
		return errors.New("scenario recovery must be completed before serving control")
	}
	return serve(ctx, path, allowedUID, groupID, management, manager, nil, nil, nil, "")
}

// ServeWithControlGate enables scenario reservations for all mutation requests.
func ServeWithControlGate(ctx context.Context, path string, allowedUID uint32, groupID int, management string, manager *transaction.Manager, gate *scenario.ControlGate) error {
	if manager == nil || gate == nil {
		return errors.New("transaction manager and control gate are required")
	}
	if fence := manager.ScenarioFence(); fence != "" && gate.Owner() != fence {
		return errors.New("scenario recovery gate is not reserved")
	}
	return serve(ctx, path, allowedUID, groupID, management, manager, gate, nil, nil, "")
}
func ServeWithScenarioControl(ctx context.Context, path string, allowedUID uint32, groupID int, management string, manager *transaction.Manager, control *ScenarioControl) error {
	if manager == nil || control == nil || control.Engine == nil || control.Gate == nil {
		return errors.New("scenario controller is required")
	}
	if fence := manager.ScenarioFence(); fence != "" && control.Gate.Owner() != fence {
		return errors.New("scenario recovery gate is not reserved")
	}
	return serve(ctx, path, allowedUID, groupID, management, manager, control.Gate, control, nil, "")
}

func ServeWithFeatures(ctx context.Context, path string, allowedUID uint32, groupID int, management string, manager *transaction.Manager, control *ScenarioControl, flow *FlowControl, unavailable ...string) error {
	if manager != nil && (control == nil || control.Engine == nil || control.Gate == nil) {
		return errors.New("scenario controller is required")
	}
	if manager != nil {
		if fence := manager.ScenarioFence(); fence != "" && control.Gate.Owner() != fence {
			return errors.New("scenario recovery gate is not reserved")
		}
		return serve(ctx, path, allowedUID, groupID, management, manager, control.Gate, control, flow, "")
	}
	reason := "disabled"
	if len(unavailable) > 0 {
		reason = unavailable[0]
	}
	return serve(ctx, path, allowedUID, groupID, management, nil, nil, nil, flow, reason)
}

func serve(ctx context.Context, path string, allowedUID uint32, groupID int, management string, manager *transaction.Manager, gate *scenario.ControlGate, scenarioControl *ScenarioControl, flowControl *FlowControl, unavailable string) error {
	if _, err := os.Lstat(path); err == nil {
		return errors.New("socket path already exists")
	} else if !os.IsNotExist(err) {
		return err
	}
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return err
	}
	l.SetUnlinkOnClose(true)
	defer l.Close()
	if err = os.Chmod(path, 0660); err != nil {
		return err
	}
	if groupID >= 0 {
		if err = os.Chown(path, -1, groupID); err != nil {
			return err
		}
	}
	go func() { <-ctx.Done(); _ = l.Close() }()
	semaphore := make(chan struct{}, 32)
	tcp := &tcpObserver{}
	for {
		c, err := l.AcceptUnix()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		select {
		case semaphore <- struct{}{}:
		default:
			_ = c.Close()
			continue
		}
		go func() {
			defer func() { <-semaphore }()
			defer c.Close()
			_ = c.SetDeadline(time.Now().Add(20 * time.Second))
			uid, err := peerUID(c)
			if err != nil || uid != allowedUID {
				return
			}
			dec := json.NewDecoder(io.LimitReader(c, maxMessage+1))
			dec.DisallowUnknownFields()
			var req Request
			if err = dec.Decode(&req); err != nil {
				return
			}
			if req.Method != "interfaces" {
				var response Response
				if req.Method == "tcp_status" {
					if req.User == "" || len(req.User) > 64 || req.Target != "" || req.SecondaryTarget != "" || req.Revision != nil || req.Profile != nil || req.SecondaryProfile != nil || req.Disable || req.Preflight || req.PlanID != "" || req.OperationID != "" || req.IdempotencyKey != "" || req.Direction != "" || req.Scenario != nil || req.Bindings != nil || req.RunID != "" || req.FlowMode != "" || req.DurationSeconds != 0 {
						response = Response{Code: "INVALID_REQUEST", Error: "invalid TCP request"}
					} else {
						snapshot := tcp.Snapshot()
						response = Response{TCP: &snapshot}
					}
				} else if strings.HasPrefix(req.Method, "flow_") {
					if flowControl == nil {
						response = Response{Code: "CONTROL_DISABLED", Error: "flow monitoring disabled"}
					} else {
						response = flowControl.Request(ctx, req)
					}
				} else if strings.HasPrefix(req.Method, "scenario_") {
					response = scenarioControl.Request(ctx, req)
				} else if req.Method == "tc_revision" && manager == nil {
					response = Response{Code: "CONTROL_DISABLED", Error: unavailable}
				} else {
					response = controlRequestWithGate(ctx, manager, req, gate)
				}
				if err := json.NewEncoder(c).Encode(response); err != nil {
					log.Printf("control response: %v", err)
				}
				return
			}
			links, err := ReadInterfaces(management)
			if err != nil {
				log.Printf("interface observation failed: %v", err)
				_ = json.NewEncoder(c).Encode(Response{Error: "observation failed"})
				return
			}
			_ = json.NewEncoder(c).Encode(Response{Interfaces: links})
		}()
	}
}

func Read(ctx context.Context, path string, expectedUID uint32) ([]Interface, error) {
	response, err := Call(ctx, path, expectedUID, Request{Method: "interfaces"})
	if err != nil {
		return nil, err
	}
	if response.Interfaces == nil {
		return nil, errors.New("agent returned no interface list")
	}
	return response.Interfaces, nil
}

func Call(ctx context.Context, path string, expectedUID uint32, request Request) (Response, error) {
	d := net.Dialer{Timeout: 3 * time.Second}
	raw, err := d.DialContext(ctx, "unix", path)
	if err != nil {
		return Response{}, err
	}
	defer raw.Close()
	c, ok := raw.(*net.UnixConn)
	if !ok {
		return Response{}, errors.New("unexpected connection type")
	}
	uid, err := peerUID(c)
	if err != nil {
		return Response{}, err
	}
	if uid != expectedUID {
		return Response{}, errors.New("agent UID mismatch")
	}
	deadline := time.Now().Add(15 * time.Second)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	if err = c.SetDeadline(deadline); err != nil {
		return Response{}, err
	}
	if err = json.NewEncoder(c).Encode(request); err != nil {
		return Response{}, err
	}
	dec := json.NewDecoder(bufio.NewReader(io.LimitReader(c, maxMessage+1)))
	dec.DisallowUnknownFields()
	var response Response
	if err = dec.Decode(&response); err != nil {
		return Response{}, fmt.Errorf("agent response: %w", err)
	}
	if response.Error != "" {
		return response, &ControlError{Code: response.Code, Message: response.Error}
	}
	return response, nil
}
