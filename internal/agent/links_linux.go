//go:build linux

package agent

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/vishvananda/netlink"
)

// ReadInterfaces performs observations only; it never alters kernel state.
func ReadInterfaces(management string) ([]Interface, error) {
	return ReadInterfacesContext(context.Background(), management)
}
func ReadInterfacesContext(ctx context.Context, management string) ([]Interface, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	links, err := netlink.LinkList()
	if err != nil {
		return nil, fmt.Errorf("list links: %w", err)
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	// RT_FILTER_TABLE with an unspecified table includes policy-routing tables.
	routes, err := netlink.RouteListFiltered(netlink.FAMILY_ALL, &netlink.Route{}, netlink.RT_FILTER_TABLE)
	if err != nil {
		return nil, fmt.Errorf("list routes: %w", err)
	}
	defaults := map[int]bool{}
	for _, r := range routes {
		isDefault := r.Dst == nil
		if r.Dst != nil {
			ones, bits := r.Dst.Mask.Size()
			isDefault = bits > 0 && ones == 0
		}
		if isDefault {
			if r.LinkIndex > 0 {
				defaults[r.LinkIndex] = true
			}
			for _, hop := range r.MultiPath {
				if hop != nil && hop.LinkIndex > 0 {
					defaults[hop.LinkIndex] = true
				}
			}
		}
	}
	managementFound := false
	for _, link := range links {
		if link.Attrs() != nil && link.Attrs().Name == management {
			managementFound = true
		}
	}
	result := make([]Interface, 0, len(links))
	for _, link := range links {
		if err = ctx.Err(); err != nil {
			return nil, err
		}
		a := link.Attrs()
		if a == nil {
			return nil, fmt.Errorf("link has no attributes")
		}
		addresses, err := netlink.AddrList(link, netlink.FAMILY_ALL)
		if err != nil {
			return nil, fmt.Errorf("list addresses for %s: %w", a.Name, err)
		}
		item := Interface{ID: fmt.Sprintf("%d:%s:%s", a.Index, a.Name, a.HardwareAddr.String()), Index: a.Index, Name: a.Name, MAC: a.HardwareAddr.String(), Kind: link.Type(), EncapType: a.EncapType, XDPAttached: a.Xdp != nil && a.Xdp.Attached, MTU: a.MTU, State: a.OperState.String(), Addresses: []string{}, ProtectedReasons: []string{}}
		item.PermanentMAC=a.PermHWAddr.String()
		if item.Kind=="device"{resolved,err:=filepath.EvalSymlinks(filepath.Join("/sys/class/net",a.Name,"device"));if err==nil{item.PhysicalPath=resolved}else if !os.IsNotExist(err){return nil,fmt.Errorf("inspect device identity for %s: %w",a.Name,err)}}
		for _, marker := range []string{"wireless", "phy80211"} {
			_, err := os.Lstat(filepath.Join("/sys/class/net", a.Name, marker))
			if err == nil {
				item.Wireless = true
			} else if !os.IsNotExist(err) {
				return nil, fmt.Errorf("inspect wireless status for %s: %w", a.Name, err)
			}
		}
		// A loopback-only web connection (including an SSH tunnel) does not reveal
		// the physical ingress of the management connection. Fail closed until
		// an independent management-path detector is implemented.
		item.ProtectedReasons = append(item.ProtectedReasons, "management_connection_unverified")
		for _, addr := range addresses {
			if addr.IPNet != nil {
				item.Addresses = append(item.Addresses, addr.IPNet.String())
			}
		}
		if a.MasterIndex != 0 {
			v := a.MasterIndex
			item.MasterIndex = &v
		}
		if a.Flags&net.FlagLoopback != 0 {
			item.ProtectedReasons = append(item.ProtectedReasons, "loopback")
		}
		if a.Name == management {
			item.ProtectedReasons = append(item.ProtectedReasons, "management_interface")
		}
		if !managementFound {
			item.ProtectedReasons = append(item.ProtectedReasons, "management_interface_missing")
		}
		if defaults[a.Index] {
			item.ProtectedReasons = append(item.ProtectedReasons, "default_route")
		}
		if stat := a.Statistics; stat != nil {
			item.Counters = &Counters{RXBytes: stat.RxBytes, TXBytes: stat.TxBytes, RXPackets: stat.RxPackets, TXPackets: stat.TxPackets, RXErrors: stat.RxErrors, TXErrors: stat.TxErrors, RXDrops: stat.RxDropped, TXDrops: stat.TxDropped}
		}
		// speed is unavailable for many virtual or disconnected interfaces.
		if raw, err := os.ReadFile(filepath.Join("/sys/class/net", a.Name, "speed")); err == nil {
			if mb, err := strconv.ParseUint(strings.TrimSpace(string(raw)), 10, 32); err == nil && mb > 0 {
				v := mb * 1000000
				item.SpeedBPS = &v
			}
		}
		result = append(result, item)
	}
	return result, nil
}
