package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"netlab/internal/agent"
	"netlab/internal/api"
	"netlab/internal/auth"
	"netlab/internal/config"
	"netlab/internal/domain"
	"netlab/internal/experiment"
	"netlab/internal/monitor"
)

func main() {
	configPath := flag.String("config", "configs/netlab.example.yaml", "configuration file")
	flag.Parse()
	c, err := config.Load(*configPath)
	if err != nil {
		log.Fatal(err)
	}
	if os.Geteuid() != int(*c.WebUID) {
		log.Fatal("web process UID does not match web_uid")
	}
	store, err := auth.Open(c.Database)
	if err != nil {
		log.Fatal(err)
	}
	defer store.Close()
	collector := monitor.New(func(ctx context.Context) ([]agent.Interface, error) {
		return agent.Read(ctx, c.AgentSocket, *c.AgentUID)
	}, c.SamplingInterval())
	var recording *experiment.Store
	var recorder *experiment.Recorder
	recording, err = experiment.Open(c.ExperimentDatabase(), c.ExperimentMaxBytes())
	if err != nil {
		log.Printf("experiment storage unavailable: %v", err)
	} else {
		defer recording.Close()
		recorder = experiment.NewRecorder(recording, collector)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	s := &http.Server{Addr: c.Listen, Handler: api.NewWithLifecycle(ctx, store, collector, func(ctx context.Context, request agent.Request) (agent.Response, error) {
		return agent.Call(ctx, c.AgentSocket, *c.AgentUID, request)
	}, recording, recorder, domain.Limits{MaxDelayMS: float64(c.MaxDelayMS), MaxLimitPackets: c.MaxLimitPackets}, true), ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 60 * time.Second}
	var workers sync.WaitGroup
	defer func() { stop(); workers.Wait() }()
	if recorder != nil {
		workers.Add(2)
		go func() { defer workers.Done(); recorder.Run(ctx) }()
		go func() {
			defer workers.Done()
			ticker := time.NewTicker(24 * time.Hour)
			defer ticker.Stop()
			for {
				if _, err := recording.Prune(time.Now().Add(-c.ExperimentRetention())); err != nil {
					log.Printf("experiment retention: %v", err)
				}
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
				}
			}
		}()
	}
	go collector.Run(ctx)
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := s.Shutdown(shutdown); err != nil {
			log.Printf("shutdown: %v", err)
		}
	}()
	log.Printf("NetLab development UI listening on %s", c.Listen)
	if err := s.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
}
