package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	"netlab/internal/agent"
	"netlab/internal/config"
	"netlab/internal/domain"
	"netlab/internal/scenario"
	"netlab/internal/tc"
	"netlab/internal/topology"
	"netlab/internal/transaction"
)

func main() {
	if len(os.Args) == 2 && os.Args[1] == "--probe-bridge" {
		if err := topology.RunBridgeProbe(); err != nil {
			log.Fatal(err)
		}
		return
	}
	if len(os.Args) == 2 && os.Args[1] == "--probe-netem" {
		if err := tc.RunSeedProbe(); err != nil {
			log.Fatal(err)
		}
		return
	}
	if err := run(); err != nil {
		log.Print(err)
		os.Exit(1)
	}
}

func run() (runErr error) {
	if err := tc.ConfigureNetlinkTimeout(); err != nil {
		return err
	}
	path := flag.String("config", "configs/netlab.example.yaml", "configuration file")
	flag.Parse()
	c, err := config.Load(*path)
	if err != nil {
		return err
	}
	if os.Geteuid() != int(*c.AgentUID) {
		return fmt.Errorf("agent process UID does not match agent_uid")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	flowControl := agent.NewFlowControl(c)
	unavailable := ""
	if !c.Control.Enabled {
		unavailable = "disabled"
	} else if !c.Control.Ready() {
		unavailable = "configuration_required"
	} else {
		available, err := tc.HasNetAdmin()
		if err != nil {
			return err
		}
		if !available {
			unavailable = "capability_required"
		}
	}
	if unavailable != "" {
		dir := c.Control.JournalDirectory
		if dir == "" {
			dir = "/var/lib/netlab-agent"
		}
		if _, err := os.Lstat(dir); err == nil {
			journal, err := transaction.NewFileJournal(dir)
			if err != nil {
				return fmt.Errorf("inspect recovery journal: %w", err)
			}
			state, loadErr := journal.Load()
			closeErr := journal.Close()
			if loadErr != nil {
				return fmt.Errorf("inspect recovery journal: %w", loadErr)
			}
			if closeErr != nil {
				return closeErr
			}
			if state.Active != nil || state.StepRecovery != nil || state.StepOwned != nil || len(state.StepOwners) != 0 || state.Degraded || state.ScenarioFence != "" {
				return errors.New("unfinished recovery journal: enable control with required privileges to recover")
			}
			runJournal, e := scenario.NewFileRunJournal(dir)
			if e != nil {
				return e
			}
			run, e := runJournal.LoadRun()
			if e != nil {
				return fmt.Errorf("inspect scenario journal: %w", e)
			}
			if run.ID != "" && run.Status != "completed" && run.Status != "failed" && run.Status != "cancelled" {
				return errors.New("unfinished scenario journal: enable control to recover")
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("inspect recovery directory: %w", err)
		}
		log.Printf("starting observation agent on %s; control: %s", c.AgentSocket, unavailable)
		return agent.ServeWithFeatures(ctx, c.AgentSocket, *c.WebUID, int(*c.SocketGID), c.ManagementInterface, nil, nil, flowControl, unavailable)
	}
	journal, err := transaction.NewFileJournal(c.Control.JournalDirectory)
	if err != nil {
		return fmt.Errorf("open recovery journal: %w", err)
	}
	defer func() {
		if e := journal.Close(); e != nil {
			runErr = errors.Join(runErr, fmt.Errorf("close recovery journal: %w", e))
		}
	}()
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	guard := func(ctx context.Context, id string) (tc.Identity, error) {
		links, err := agent.ReadInterfacesContext(ctx, c.ManagementInterface)
		if err != nil {
			return tc.Identity{}, err
		}
		item, err := agent.CheckControlTarget(c, links, id)
		if err != nil {
			return tc.Identity{}, fmt.Errorf("%w: %v", transaction.ErrProtected, err)
		}
		return tc.Identity{ID: item.ID, Index: item.Index, Physical: item.Kind == "device", Provenance: item.PhysicalPath + "\x00" + item.PermanentMAC}, nil
	}
	backend, err := tc.NewBackend(guard, domain.Limits{MaxDelayMS: float64(c.MaxDelayMS), MaxLimitPackets: c.MaxLimitPackets}, func(parent context.Context) error {
		probeCtx, cancel := context.WithTimeout(parent, 10*time.Second)
		defer cancel()
		return tc.ProbeSeedSupport(probeCtx, exe)
	})
	if err != nil {
		return err
	}
	limits := domain.Limits{MaxDelayMS: float64(c.MaxDelayMS), MaxLimitPackets: c.MaxLimitPackets}
	portGuard := func(ctx context.Context, id string, master int) (tc.Identity, error) {
		facts, err := agent.ReadInlinePortFacts(ctx, c.ManagementInterface)
		if err != nil {
			return tc.Identity{}, err
		}
		item, err := agent.CheckInlinePort(c, facts, id, master)
		if err != nil {
			return tc.Identity{}, fmt.Errorf("%w: %v", transaction.ErrProtected, err)
		}
		return tc.Identity{ID: item.ID, Index: item.Index, Physical: item.Kind == "device", Provenance: item.PhysicalPath + "\x00" + item.PermanentMAC}, nil
	}
	seedProbe := func(parent context.Context) error {
		probeCtx, cancel := context.WithTimeout(parent, 10*time.Second)
		defer cancel()
		return tc.ProbeSeedSupport(probeCtx, exe)
	}
	manager, recoveryErr := transaction.OpenWithStepBackend(ctx, backend, &topology.LinkSteps{ManagementInterface: c.ManagementInterface, Limits: limits, Guard: guard, PortGuard: portGuard, SeedProbe: seedProbe}, journal, limits, 30*time.Second, 30*time.Second)
	if manager == nil {
		return fmt.Errorf("open transaction manager: %w", recoveryErr)
	}
	previousCrash, err := manager.BeginAgentSession()
	if err != nil {
		return err
	}
	var scenarioControl *agent.ScenarioControl
	defer func() {
		shutdown, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		defer cancel()
		if scenarioControl != nil {
			if e := scenarioControl.Shutdown(shutdown); e != nil {
				runErr = errors.Join(runErr, fmt.Errorf("scenario shutdown: %w", e))
			}
		}
		if e := manager.Shutdown(shutdown); e != nil {
			runErr = errors.Join(runErr, fmt.Errorf("transaction shutdown: %w", e))
		}
		if runErr == nil {
			if e := manager.FinishAgentSession(); e != nil {
				runErr = fmt.Errorf("complete agent session: %w", e)
			}
		}
	}()
	if recoveryErr != nil {
		log.Printf("startup recovery requires attention: %v", recoveryErr)
	}
	if err := manager.CheckDrift(ctx); err != nil && !errors.Is(err, transaction.ErrDegraded) {
		return fmt.Errorf("startup drift check: %w", err)
	} else if err != nil {
		log.Printf("startup drift check: %v", err)
	}
	var scenarioErr error
	scenarioControl, scenarioErr = agent.NewScenarioControl(ctx, manager, c.Control.JournalDirectory, limits)
	if scenarioControl == nil {
		return fmt.Errorf("initialize scenario recovery: %w", scenarioErr)
	}
	if scenarioErr != nil {
		log.Printf("scenario recovery requires attention: %v", scenarioErr)
	}
	if previousCrash {
		crashErr := errors.Join(recoveryErr, scenarioErr)
		if crashErr == nil {
			crashErr = manager.RecoverCrashedBridges(ctx)
		}
		if crashErr != nil {
			return fmt.Errorf("agent crash recovery: %w", crashErr)
		}
		log.Print("agent crash recovery completed")
		if err = agent.RemoveStaleAgentSocket(c.AgentSocket); err != nil {
			return fmt.Errorf("agent crash socket recovery: %w", err)
		}
	}
	go func() {
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		reported := false
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				err := manager.CheckDrift(ctx)
				if err != nil && !errors.Is(err, context.Canceled) {
					if !reported {
						log.Printf("control drift check: %v", err)
						reported = true
					}
				} else {
					reported = false
				}
			}
		}
	}()
	log.Printf("starting agent with opt-in traffic control on %s", c.AgentSocket)
	return agent.ServeWithFeatures(ctx, c.AgentSocket, *c.WebUID, int(*c.SocketGID), c.ManagementInterface, manager, scenarioControl, flowControl)
}
