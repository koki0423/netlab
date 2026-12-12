package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"time"

	"golang.org/x/term"
	"netlab/internal/agent"
	"netlab/internal/auth"
	"netlab/internal/config"
)

func main() {
	if len(os.Args) < 2 || (os.Args[1] != "init-admin" && os.Args[1] != "create-viewer" && os.Args[1] != "reset-admin-password" && os.Args[1] != "recover" && os.Args[1] != "forget" && os.Args[1] != "status" && os.Args[1] != "restore-ingress" && os.Args[1] != "restore-bridge" && os.Args[1] != "restore-duplex" && os.Args[1] != "scenario-status" && os.Args[1] != "recover-scenario") {
		log.Fatal("usage: netlabctl {init-admin|create-viewer|reset-admin-password|status|recover|forget|restore-ingress|restore-bridge|restore-duplex|scenario-status|recover-scenario} -config FILE [-username NAME] [-target ID] [-operation ID]")
	}
	command := os.Args[1]
	flags := flag.NewFlagSet(command, flag.ExitOnError)
	path := flags.String("config", "configs/netlab.example.yaml", "configuration file")
	name := flags.String("username", "", "username")
	target := flags.String("target", "", "interface ID for local ownership reconciliation")
	operation := flags.String("operation", "", "operation ID")
	afterReboot := flags.Bool("after-reboot", false, "verify a confirmed physical egress baseline from a previous OS boot")
	previousBoot := flags.String("previous-boot-id", "", "recorded boot ID for a legacy ownership record")
	if err := flags.Parse(os.Args[2:]); err != nil {
		log.Fatal(err)
	}
	if (*afterReboot && command != "forget") || (*previousBoot != "" && !*afterReboot) {
		log.Fatal("boot options require forget -after-reboot")
	}
	c, err := config.Load(*path)
	if err != nil {
		log.Fatal(err)
	}
	if command == "recover" || command == "forget" || command == "status" || command == "restore-ingress" || command == "restore-bridge" || command == "restore-duplex" || command == "scenario-status" || command == "recover-scenario" {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if command == "scenario-status" || command == "recover-scenario" {
			method := "scenario_status"
			if command == "recover-scenario" {
				if *operation == "" {
					log.Fatal("operation is required")
				}
				method = "scenario_recover"
			}
			response, err := agent.Call(ctx, c.AgentSocket, *c.AgentUID, agent.Request{Method: method, User: "local-operator", RunID: *operation})
			if err != nil {
				log.Fatal(err)
			}
			if response.ScenarioRun == nil {
				log.Fatal("invalid agent response")
			}
			fmt.Printf("Scenario %s: %s\n", response.ScenarioRun.ID, response.ScenarioRun.Status)
			return
		}
		if command == "status" {
			summary, err := agent.Call(ctx, c.AgentSocket, *c.AgentUID, agent.Request{Method: "tc_revision", User: "local-operator"})
			if err != nil {
				log.Fatal(err)
			}
			history, err := agent.Call(ctx, c.AgentSocket, *c.AgentUID, agent.Request{Method: "tc_history", User: "local-operator"})
			if err != nil {
				log.Fatal(err)
			}
			if summary.Revision == nil || summary.Degraded == nil {
				log.Fatal("invalid agent response")
			}
			fmt.Printf("Revision: %d; degraded: %t\n", *summary.Revision, *summary.Degraded)
			for _, op := range history.Operations {
				fmt.Printf("%s  %s  %s  %s\n", op.ID, op.Before.Target, op.User, op.Status)
			}
			all, allErr := agent.Call(ctx, c.AgentSocket, *c.AgentUID, agent.Request{Method: "step_local_status_all", User: "local-operator"})
			if allErr == nil {
				for _, op := range all.StepOperations {
					switch op.Kind {
					case "bridge":
						fmt.Printf("Bridge %s  %s  %s  %s  %s\n", op.ID, op.Target, op.SecondaryTarget, op.User, op.Status)
					case "duplex":
						fmt.Printf("Duplex %s  %s  %s  %s", op.ID, op.Target, op.User, op.Status)
						if op.DisabledDirection != "" {
							fmt.Printf("  disabled=%s", op.DisabledDirection)
						}
						fmt.Println()
					default:
						fmt.Printf("Ingress %s  %s  %s  %s\n", op.ID, op.Target, op.User, op.Status)
					}
				}
				return
			}
			var controlErr *agent.ControlError
			if !errors.As(allErr, &controlErr) || controlErr.Code != "INVALID_REQUEST" {
				log.Fatal(allErr)
			}
			step, err := agent.Call(ctx, c.AgentSocket, *c.AgentUID, agent.Request{Method: "ingress_local_status", User: "local-operator"})
			if err != nil {
				log.Fatal(err)
			}
			if step.StepOperation != nil {
				op := step.StepOperation
				fmt.Printf("Ingress %s  %s  %s  %s\n", op.ID, op.Target, op.User, op.Status)
			}
			bridge, err := agent.Call(ctx, c.AgentSocket, *c.AgentUID, agent.Request{Method: "bridge_local_status", User: "local-operator"})
			if err != nil {
				log.Fatal(err)
			}
			if bridge.StepOperation != nil {
				op := bridge.StepOperation
				fmt.Printf("Bridge %s  %s  %s  %s  %s\n", op.ID, op.Target, op.SecondaryTarget, op.User, op.Status)
			}
			duplex, err := agent.Call(ctx, c.AgentSocket, *c.AgentUID, agent.Request{Method: "duplex_local_status", User: "local-operator"})
			if err != nil {
				log.Fatal(err)
			}
			if duplex.StepOperation != nil {
				op := duplex.StepOperation
				fmt.Printf("Duplex %s  %s  %s  %s", op.ID, op.Target, op.User, op.Status)
				if op.DisabledDirection != "" {
					fmt.Printf("  disabled=%s", op.DisabledDirection)
				}
				fmt.Println()
			}
			return
		}
		if command == "restore-ingress" || command == "restore-bridge" || command == "restore-duplex" {
			if *operation == "" {
				log.Fatal("operation is required")
			}
			method := "ingress_local_restore"
			if command == "restore-bridge" {
				method = "bridge_local_restore"
			} else if command == "restore-duplex" {
				method = "duplex_local_restore"
			}
			response, err := agent.Call(ctx, c.AgentSocket, *c.AgentUID, agent.Request{Method: method, User: "local-operator", OperationID: *operation})
			if err != nil {
				log.Fatal(err)
			}
			if response.StepOperation == nil {
				log.Fatal("invalid agent response")
			}
			fmt.Printf("Operation %s: %s\n", response.StepOperation.ID, response.StepOperation.Status)
			return
		}
		method := "tc_local_recover"
		if command == "forget" {
			if *target == "" {
				log.Fatal("target is required")
			}
			method = "tc_local_forget"
			if *afterReboot {
				method = "tc_local_forget_after_reboot"
			}
		}
		response, err := agent.Call(ctx, c.AgentSocket, *c.AgentUID, agent.Request{Method: method, User: "local-operator", Target: *target, PreviousBootID: *previousBoot})
		if err != nil {
			log.Fatal(err)
		}
		if command == "forget" {
			if *afterReboot && response.Degraded == nil {
				log.Fatal("invalid reboot reconciliation response")
			}
			fmt.Println("Ownership metadata reconciled; no kernel configuration was changed.")
			if response.Degraded != nil && *response.Degraded {
				fmt.Println("Other ownership records still require recovery.")
			}
		} else if response.Operation == nil {
			fmt.Println("No pending operation remains.")
		} else {
			fmt.Printf("Operation %s: %s\n", response.Operation.ID, response.Operation.Status)
		}
		return
	}
	if *name == "" || !term.IsTerminal(int(os.Stdin.Fd())) {
		log.Fatal("username and interactive terminal are required")
	}
	if command == "reset-admin-password" {
		info, err := os.Stat(c.Database)
		if err != nil {
			log.Fatalf("authentication database: %v", err)
		}
		if !info.Mode().IsRegular() {
			log.Fatal("authentication database must be a regular file")
		}
	}
	store, err := auth.Open(c.Database)
	if err != nil {
		log.Fatal(err)
	}
	defer store.Close()
	fmt.Fprint(os.Stderr, "Password (12-72 bytes): ")
	first, err := term.ReadPassword(int(os.Stdin.Fd()))
	fmt.Fprintln(os.Stderr)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Fprint(os.Stderr, "Repeat password: ")
	second, err := term.ReadPassword(int(os.Stdin.Fd()))
	fmt.Fprintln(os.Stderr)
	if err != nil {
		log.Fatal(err)
	}
	if !bytes.Equal(first, second) {
		log.Fatal("passwords do not match")
	}
	if command == "init-admin" {
		err = store.InitAdmin(*name, string(first))
	} else if command == "create-viewer" {
		err = store.CreateViewer(*name, string(first))
	} else {
		err = store.ResetAdminPassword(*name, string(first))
	}
	if err != nil {
		log.Fatal(err)
	}
	if command == "reset-admin-password" {
		fmt.Println("Administrator password reset; existing sessions revoked.")
	} else {
		fmt.Println("User created.")
	}
}
