package agent

import (
	"errors"
	"fmt"
	"net"

	"netlab/internal/config"
)

// CheckControlTarget applies the explicit operator declaration and known
// management protections. Kernel-specific checks are additionally required.
func CheckControlTarget(c config.Config, links []Interface, id string) (Interface, error) {
	if !c.Control.Enabled || !c.Control.ManagementPhysicallySeparated {
		return Interface{}, errors.New("traffic control is disabled or physical separation is not declared")
	}
	var found *Interface
	for i := range links {
		if links[i].ID == id {
			v := links[i]
			found = &v
			break
		}
	}
	if found == nil {
		return Interface{}, errors.New("interface identity not found")
	}
	allowed := false
	for _, entry := range c.Control.AllowedInterfaces {
		mac, err := net.ParseMAC(entry.MAC)
		if err != nil {
			return Interface{}, err
		}
		if entry.Name == found.Name && mac.String() == found.MAC {
			allowed = true
			break
		}
	}
	if !allowed {
		return Interface{}, errors.New("interface name and MAC are not explicitly allowed")
	}
	if found.Name == c.ManagementInterface || found.MasterIndex != nil || found.XDPAttached || found.Wireless || found.EncapType != "ether" || (found.Kind != "device" && found.Kind != "veth") {
		return Interface{}, errors.New("unsupported or protected interface")
	}
	if found.Kind=="device"&&found.PhysicalPath==""{return Interface{},errors.New("physical device identity is unavailable")}
	for _, reason := range found.ProtectedReasons {
		if reason != "management_connection_unverified" {
			return Interface{}, fmt.Errorf("interface protected: %s", reason)
		}
	}
	return *found, nil
}
