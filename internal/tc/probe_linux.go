//go:build linux

package tc

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
	"netlab/internal/domain"
)

// ProbeSeedSupport starts the supplied agent executable in a new user and
// network namespace. A failed probe must prevent real-device mutations.
func ProbeSeedSupport(ctx context.Context, executable string) error {
	parent, err := os.Open("/proc/self/ns/net")
	if err != nil {
		return err
	}
	defer parent.Close()
	cmd := exec.CommandContext(ctx, executable, "--probe-netem")
	cmd.ExtraFiles = []*os.File{parent}
	cmd.SysProcAttr = &syscall.SysProcAttr{Cloneflags: unix.CLONE_NEWUSER | unix.CLONE_NEWNET, UidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getuid(), Size: 1}}, GidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getgid(), Size: 1}}, GidMappingsEnableSetgroups: false}
	var output boundedBuffer
	cmd.Stdout = &output
	cmd.Stderr = &output
	if err = cmd.Run(); err != nil {
		return fmt.Errorf("isolated netem capability probe failed: %w (%s)", err, output.String())
	}
	return nil
}

type boundedBuffer struct{ bytes.Buffer }

func (b *boundedBuffer) Write(p []byte) (int, error) {
	original := len(p)
	if b.Len() < 4096 {
		remaining := 4096 - b.Len()
		if len(p) > remaining {
			p = p[:remaining]
		}
		_, _ = b.Buffer.Write(p)
	}
	return original, nil
}

// RunSeedProbe is only safe when fd 3 refers to the parent's distinct network
// namespace; the temporary devices disappear when this child exits.
func RunSeedProbe() (result error) {
	parent := os.NewFile(3, "parent-netns")
	if parent == nil {
		return errors.New("parent namespace descriptor missing")
	}
	defer parent.Close()
	parentLink, err := os.Readlink("/proc/self/fd/3")
	if err != nil {
		return fmt.Errorf("read parent namespace descriptor: %w", err)
	}
	selfLink, err := os.Readlink("/proc/self/ns/net")
	if err != nil {
		return fmt.Errorf("read probe namespace identity: %w", err)
	}
	if err = verifyDistinctNetNamespaces(parentLink, selfLink); err != nil {
		return err
	}
	v := &netlink.Veth{LinkAttrs: netlink.LinkAttrs{Name: "nlprobe0"}, PeerName: "nlprobe1"}
	if err = netlink.LinkAdd(v); err != nil {
		return fmt.Errorf("create isolated probe veth: %w", err)
	}
	defer func() {
		if err := netlink.LinkDel(v); err != nil && result == nil {
			result = fmt.Errorf("probe cleanup: %w", err)
		}
	}()
	link, err := netlink.LinkByName("nlprobe0")
	if err != nil {
		return fmt.Errorf("find isolated probe veth: %w", err)
	}
	if err = netlink.LinkSetUp(link); err != nil {
		return fmt.Errorf("activate isolated probe veth: %w", err)
	}
	const seed uint64 = 0xc1723a1fa3028b91
	q, err := BuildNetem(link.Attrs().Index, netlink.MakeHandle(0xca01, 0), domain.Profile{DelayMS: 1, LimitPackets: 100}, domain.Limits{MaxDelayMS: 1000, MaxLimitPackets: 1000})
	if err != nil {
		return err
	}
	if err = addSeeded(q, seed); err != nil {
		return fmt.Errorf("apply isolated seeded netem: %w", err)
	}
	observed, err := ObserveQdiscs(link.Attrs().Index)
	if err != nil {
		return fmt.Errorf("observe isolated probe qdisc: %w", err)
	}
	if len(observed) != 1 || observed[0].Kind != "netem" || len(observed[0].Unsupported) != 0 {
		return errors.New("unexpected probe qdisc")
	}
	return verifySeededOptions(observed[0].Options, q, seed)
}

// nsfs rejects fstat of a parent-user-namespace descriptor on some kernels.
// proc exposes the kernel's namespace inode in both symlink targets instead.
// Accept only the exact nsfs net:[inode] form and reject equality or malformed
// descriptors before creating any test devices.
func verifyDistinctNetNamespaces(parent, self string) error {
	parse := func(s string) (uint64, error) {
		if !strings.HasPrefix(s, "net:[") || !strings.HasSuffix(s, "]") {
			return 0, errors.New("invalid network namespace identity")
		}
		digits := s[5 : len(s)-1]
		for _, c := range digits {
			if c < '0' || c > '9' {
				return 0, errors.New("invalid network namespace inode")
			}
		}
		n, err := strconv.ParseUint(digits, 10, 64)
		if err != nil || n == 0 {
			return 0, errors.New("invalid network namespace inode")
		}
		return n, nil
	}
	a, err := parse(parent)
	if err != nil {
		return fmt.Errorf("parent namespace: %w", err)
	}
	b, err := parse(self)
	if err != nil {
		return fmt.Errorf("probe namespace: %w", err)
	}
	if a == b {
		return errors.New("refusing probe in parent network namespace")
	}
	return nil
}

func VerifyProbeNamespaces(parent, self string) error {
	return verifyDistinctNetNamespaces(parent, self)
}

var _ io.Writer = (*boundedBuffer)(nil)

func ConfigureNetlinkTimeout() error { return netlink.SetSocketTimeout(2 * time.Second) }

func HasNetAdmin() (bool, error) {
	header := unix.CapUserHeader{Version: unix.LINUX_CAPABILITY_VERSION_3}
	var data [2]unix.CapUserData
	if err := unix.Capget(&header, &data[0]); err != nil {
		return false, err
	}
	return data[unix.CAP_NET_ADMIN/32].Effective&(uint32(1)<<(unix.CAP_NET_ADMIN%32)) != 0, nil
}
