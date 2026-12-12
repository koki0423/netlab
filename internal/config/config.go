package config

import (
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

type Config struct {
	Listen              string      `yaml:"listen"`
	ManagementInterface string      `yaml:"management_interface"`
	SamplingIntervalMS  int         `yaml:"sampling_interval_ms"`
	MaxDelayMS          int         `yaml:"max_delay_ms"`
	MaxLimitPackets     int         `yaml:"max_limit_packets"`
	AgentSocket         string      `yaml:"agent_socket"`
	AgentUID            *uint32     `yaml:"agent_uid"`
	WebUID              *uint32     `yaml:"web_uid"`
	SocketGID           *uint32     `yaml:"socket_gid"`
	Database            string      `yaml:"database"`
	Experiments         Experiments `yaml:"experiments"`
	Control             Control     `yaml:"control"`
	Flow                Flow        `yaml:"flow"`
}
type Flow struct {
	Enabled bool `yaml:"enabled"`
}

type Experiments struct {
	Database      string `yaml:"database"`
	RetentionDays int    `yaml:"retention_days"`
	MaxBytes      int64  `yaml:"max_bytes"`
}

func (c Config) ExperimentDatabase() string {
	if c.Experiments.Database != "" {
		return c.Experiments.Database
	}
	return c.Database + ".experiments"
}
func (c Config) ExperimentRetention() time.Duration {
	if c.Experiments.RetentionDays == 0 {
		return 30 * 24 * time.Hour
	}
	return time.Duration(c.Experiments.RetentionDays) * 24 * time.Hour
}
func (c Config) ExperimentMaxBytes() int64 {
	if c.Experiments.MaxBytes == 0 {
		return 1 << 30
	}
	return c.Experiments.MaxBytes
}

// Enablement alone does not bypass runtime safety checks.
type Control struct {
	Enabled                       bool               `yaml:"enabled"`
	ManagementPhysicallySeparated bool               `yaml:"management_physically_separated"`
	AllowedInterfaces             []AllowedInterface `yaml:"allowed_interfaces"`
	JournalDirectory              string             `yaml:"journal_directory"`
}

// Ready reports whether control has the explicit safety configuration it needs.
func (c Control) Ready() bool {
	return c.Enabled && c.ManagementPhysicallySeparated && len(c.AllowedInterfaces) > 0 && c.JournalDirectory != ""
}

type AllowedInterface struct {
	Name string `yaml:"name"`
	MAC  string `yaml:"mac"`
}

func Load(path string) (Config, error) {
	f, err := os.Open(path)
	if err != nil {
		return Config{}, err
	}
	defer f.Close()
	dec := yaml.NewDecoder(io.LimitReader(f, 1<<20))
	dec.KnownFields(true)
	var c Config
	// An explicitly configured false remains false for existing installations.
	c.Control.Enabled = true
	if err = dec.Decode(&c); err != nil {
		return c, fmt.Errorf("decode config: %w", err)
	}
	var extra any
	if err = dec.Decode(&extra); err != io.EOF {
		if err == nil {
			return c, errors.New("multiple YAML documents are not allowed")
		}
		return c, err
	}
	return c, c.Validate()
}
func (c Config) Validate() error {
	if c.Experiments.RetentionDays < 0 || c.Experiments.RetentionDays > 36500 || (c.Experiments.MaxBytes != 0 && c.Experiments.MaxBytes < 1048576) {
		return errors.New("invalid experiment retention or capacity")
	}
	authPath, _ := filepath.Abs(c.Database)
	experimentPath, _ := filepath.Abs(c.ExperimentDatabase())
	authInfo, authErr := os.Stat(authPath)
	experimentInfo, experimentErr := os.Stat(experimentPath)
	if authPath == experimentPath || (authErr == nil && experimentErr == nil && os.SameFile(authInfo, experimentInfo)) {
		return errors.New("experiment database must be separate from authentication database")
	}
	host, _, err := net.SplitHostPort(c.Listen)
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return errors.New("only a loopback IP listen address is supported until TLS and authentication are implemented")
	}
	if c.ManagementInterface == "" {
		return errors.New("management_interface is required")
	}
	if c.AgentSocket == "" || c.AgentUID == nil || c.WebUID == nil || c.SocketGID == nil || c.Database == "" {
		return errors.New("agent_socket, agent_uid, web_uid, socket_gid and database are required")
	}
	if *c.AgentUID == 0 || *c.WebUID == 0 || *c.SocketGID == 0 || *c.AgentUID == *c.WebUID {
		return errors.New("agent and web require different non-root UIDs and a non-root socket group")
	}
	if c.SamplingIntervalMS < 250 || c.SamplingIntervalMS > 10000 {
		return errors.New("sampling_interval_ms must be 250..10000")
	}
	if c.MaxDelayMS <= 0 || c.MaxLimitPackets <= 0 {
		return errors.New("limits must be positive")
	}
	if c.Flow.Enabled && (!c.Control.ManagementPhysicallySeparated || len(c.Control.AllowedInterfaces) == 0) {
		return errors.New("flow requires physical management separation and explicitly allowed interfaces")
	}
	if c.Control.JournalDirectory != "" && !path.IsAbs(c.Control.JournalDirectory) {
		return errors.New("journal_directory must be an absolute Linux path")
	}
	names := map[string]bool{}
	macs := map[string]bool{}
	for _, nic := range c.Control.AllowedInterfaces {
		if nic.Name == "" || strings.TrimSpace(nic.Name) != nic.Name || strings.ContainsAny(nic.Name, "/\\\x00") || nic.Name == c.ManagementInterface || nic.Name == "lo" {
			return errors.New("invalid or protected allowed interface name")
		}
		mac, err := net.ParseMAC(nic.MAC)
		if err != nil || len(mac) != 6 || mac[0]&1 != 0 || mac.String() == "00:00:00:00:00:00" {
			return errors.New("allowed interface requires a valid unicast MAC")
		}
		key := mac.String()
		if names[nic.Name] || macs[key] {
			return errors.New("allowed interfaces must have unique names and MAC addresses")
		}
		names[nic.Name] = true
		macs[key] = true
	}
	return nil
}
func (c Config) SamplingInterval() time.Duration {
	return time.Duration(c.SamplingIntervalMS) * time.Millisecond
}
