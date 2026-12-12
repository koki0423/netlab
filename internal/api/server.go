package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"
	"netlab/internal/agent"
	"netlab/internal/auth"
	"netlab/internal/domain"
	"netlab/internal/experiment"
	"netlab/internal/monitor"
	"netlab/internal/webui"
)

type Server struct {
	auth           *auth.Store
	collector      *monitor.Collector
	connections    chan struct{}
	mu             sync.Mutex
	attempts       map[string][]time.Time
	watching       map[string]struct{}
	callAgent      func(context.Context, agent.Request) (agent.Response, error)
	experiments    *experiment.Store
	recorder       *experiment.Recorder
	scenarioLimits domain.Limits
	lifecycle      context.Context
	watchMu        sync.Mutex
	runWatch       map[string]bool
	system         *monitor.SystemObserver
}

func New(store *auth.Store, collector *monitor.Collector) http.Handler {
	return NewWithAgent(store, collector, nil)
}
func NewWithAgent(store *auth.Store, collector *monitor.Collector, call func(context.Context, agent.Request) (agent.Response, error)) http.Handler {
	return NewWithExperiments(store, collector, call, nil, nil)
}
func NewWithExperiments(store *auth.Store, collector *monitor.Collector, call func(context.Context, agent.Request) (agent.Response, error), experiments *experiment.Store, recorder *experiment.Recorder) http.Handler {
	return NewWithScenarioLimits(store, collector, call, experiments, recorder, domain.Limits{MaxDelayMS: 10000, MaxLimitPackets: 1000000})
}
func NewWithScenarioLimits(store *auth.Store, collector *monitor.Collector, call func(context.Context, agent.Request) (agent.Response, error), experiments *experiment.Store, recorder *experiment.Recorder, limits domain.Limits) http.Handler {
	return NewWithLifecycle(context.Background(), store, collector, call, experiments, recorder, limits, false)
}
func NewWithLifecycle(lifecycle context.Context, store *auth.Store, collector *monitor.Collector, call func(context.Context, agent.Request) (agent.Response, error), experiments *experiment.Store, recorder *experiment.Recorder, limits domain.Limits, reconcile bool) http.Handler {
	if lifecycle == nil {
		lifecycle = context.Background()
	}
	s := &Server{auth: store, collector: collector, connections: make(chan struct{}, 32), attempts: map[string][]time.Time{}, watching: map[string]struct{}{}, callAgent: call, experiments: experiments, recorder: recorder, scenarioLimits: limits, lifecycle: lifecycle, runWatch: map[string]bool{}, system: &monitor.SystemObserver{}}
	if reconcile && experiments != nil && call != nil {
		go s.reconcileScenarioRuns()
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/health", s.health)
	mux.HandleFunc("POST /api/v1/auth/login", s.login)
	mux.HandleFunc("GET /api/v1/auth/session", s.session)
	mux.HandleFunc("POST /api/v1/auth/logout", s.logout)
	mux.HandleFunc("POST /api/v1/auth/password", s.changePassword)
	mux.HandleFunc("GET /api/v1/users", s.listUsers)
	mux.HandleFunc("POST /api/v1/users", s.createViewer)
	mux.HandleFunc("GET /api/v1/interfaces", s.interfaces)
	mux.HandleFunc("GET /api/v1/interfaces/{id}", s.interfaceDetail)
	mux.HandleFunc("GET /api/v1/topology/peers", s.listTopologyPeers)
	mux.HandleFunc("POST /api/v1/topology/peers", s.createTopologyPeer)
	mux.HandleFunc("PUT /api/v1/topology/peers/{id}", s.updateTopologyPeer)
	mux.HandleFunc("DELETE /api/v1/topology/peers/{id}", s.deleteTopologyPeer)
	mux.HandleFunc("GET /api/v1/metrics", s.history)
	mux.HandleFunc("GET /api/v1/system", s.systemStatus)
	mux.HandleFunc("GET /api/v1/flows", s.flowStatus)
	mux.HandleFunc("GET /api/v1/tcp", s.tcpStatus)
	mux.HandleFunc("POST /api/v1/flows/start", s.flowStart)
	mux.HandleFunc("POST /api/v1/flows/stop", s.flowStop)
	mux.HandleFunc("GET /api/v1/stream", s.stream)
	mux.HandleFunc("GET /api/v1/capabilities", s.capabilities)
	mux.HandleFunc("GET /api/v1/tc/{id}", s.targetStatus)
	mux.HandleFunc("POST /api/v1/plans", s.createPlan)
	mux.HandleFunc("POST /api/v1/plans/{id}/apply", s.applyPlan)
	mux.HandleFunc("GET /api/v1/operations/{id}", s.getOperation)
	mux.HandleFunc("GET /api/v1/operations", s.operationHistory)
	mux.HandleFunc("GET /api/v1/operations/active", s.activeOperation)
	mux.HandleFunc("POST /api/v1/operations/{id}/confirm", s.confirmOperation)
	mux.HandleFunc("POST /api/v1/operations/{id}/rollback", s.rollbackOperation)
	mux.HandleFunc("GET /api/v1/audit", s.auditHistory)
	mux.HandleFunc("GET /api/v1/experiments", s.listExperiments)
	mux.HandleFunc("POST /api/v1/experiments", s.startExperiment)
	mux.HandleFunc("POST /api/v1/experiments/integrated", s.startIntegratedExperiment)
	mux.HandleFunc("GET /api/v1/experiments/{id}", s.getExperiment)
	mux.HandleFunc("GET /api/v1/experiments/{id}/events", s.experimentEvents)
	mux.HandleFunc("POST /api/v1/experiments/{id}/stop", s.stopExperiment)
	mux.HandleFunc("POST /api/v1/experiments/{id}/integrated-stop", s.stopIntegratedExperiment)
	mux.HandleFunc("POST /api/v1/experiments/{id}/pin", s.pinExperiment)
	mux.HandleFunc("GET /api/v1/experiments/{id}/export", s.exportExperiment)
	mux.HandleFunc("GET /api/v1/experiments/{id}/export/{kind}", s.exportExperimentTable)
	mux.HandleFunc("GET /api/v1/experiments/{id}/scenario.yaml", s.exportExperimentYAML)
	mux.HandleFunc("GET /api/v1/scenarios", s.listScenarios)
	mux.HandleFunc("POST /api/v1/scenarios", s.createScenario)
	mux.HandleFunc("POST /api/v1/scenarios/validate", s.validateScenario)
	mux.HandleFunc("GET /api/v1/scenarios/{id}", s.getScenario)
	mux.HandleFunc("PUT /api/v1/scenarios/{id}", s.updateScenario)
	mux.HandleFunc("DELETE /api/v1/scenarios/{id}", s.deleteScenario)
	mux.HandleFunc("GET /api/v1/scenarios/{id}/runs", s.listScenarioRuns)
	mux.HandleFunc("POST /api/v1/scenarios/{id}/runs", s.startScenarioRun)
	mux.HandleFunc("GET /api/v1/runs/{id}", s.getScenarioRun)
	mux.HandleFunc("GET /api/v1/runs/{id}/events", s.getScenarioRunEvents)
	mux.HandleFunc("GET /api/v1/runs/{id}/samples", s.getScenarioRunSamples)
	mux.HandleFunc("POST /api/v1/runs/{id}/stop", s.stopScenarioRun)
	mux.HandleFunc("POST /api/v1/ingress/plans", s.ingressPlan)
	mux.HandleFunc("POST /api/v1/ingress/promote-plans", s.ingressPromotePlan)
	mux.HandleFunc("POST /api/v1/ingress/plans/{id}/apply", s.ingressApply)
	mux.HandleFunc("GET /api/v1/ingress/operations/active", s.ingressActive)
	mux.HandleFunc("GET /api/v1/ingress/operations/{id}", s.ingressOperation)
	mux.HandleFunc("POST /api/v1/ingress/operations/{id}/confirm", s.ingressConfirm)
	mux.HandleFunc("POST /api/v1/ingress/operations/{id}/rollback", s.ingressRollback)
	mux.HandleFunc("POST /api/v1/ingress/operations/{id}/restore", s.ingressRestore)
	mux.HandleFunc("GET /api/v1/ingress/targets/{id}", s.ingressOwned)
	mux.HandleFunc("POST /api/v1/bridge/plans", s.bridgePlan)
	mux.HandleFunc("POST /api/v1/bridge/plans/{id}/apply", s.bridgeApply)
	mux.HandleFunc("GET /api/v1/bridge/operations/active", s.bridgeActive)
	mux.HandleFunc("GET /api/v1/bridge/operations/{id}", s.bridgeOperation)
	mux.HandleFunc("POST /api/v1/bridge/operations/{id}/confirm", s.bridgeConfirm)
	mux.HandleFunc("POST /api/v1/bridge/operations/{id}/rollback", s.bridgeRollback)
	mux.HandleFunc("POST /api/v1/bridge/operations/{id}/restore", s.bridgeRestore)
	mux.HandleFunc("GET /api/v1/bridge/targets/{id}", s.bridgeOwned)
	mux.HandleFunc("POST /api/v1/duplex/plans", s.duplexPlan)
	mux.HandleFunc("POST /api/v1/duplex/disable-plans", s.duplexDisablePlan)
	mux.HandleFunc("POST /api/v1/duplex/enable-plans", s.duplexEnablePlan)
	mux.HandleFunc("POST /api/v1/duplex/plans/{id}/apply", s.duplexApply)
	mux.HandleFunc("GET /api/v1/duplex/operations/active", s.duplexActive)
	mux.HandleFunc("GET /api/v1/duplex/operations/{id}", s.duplexOperation)
	mux.HandleFunc("POST /api/v1/duplex/operations/{id}/confirm", s.duplexConfirm)
	mux.HandleFunc("POST /api/v1/duplex/operations/{id}/rollback", s.duplexRollback)
	mux.HandleFunc("POST /api/v1/duplex/operations/{id}/restore", s.duplexRestore)
	mux.HandleFunc("GET /api/v1/duplex/targets/{id}", s.duplexOwned)
	mux.HandleFunc("/api", func(w http.ResponseWriter, _ *http.Request) {
		apiError(w, http.StatusNotFound, "NOT_FOUND", "Endpoint not found")
	})
	mux.HandleFunc("/api/", func(w http.ResponseWriter, _ *http.Request) {
		apiError(w, http.StatusNotFound, "NOT_FOUND", "Endpoint not found")
	})
	mux.Handle("/", webui.Handler())
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		if !localHost(r.Host) {
			apiError(w, http.StatusBadRequest, "INVALID_HOST", "Invalid host")
			return
		}
		mux.ServeHTTP(w, r)
	})
}
func localHost(hostport string) bool {
	host, _, err := net.SplitHostPort(hostport)
	if err != nil {
		host = hostport
	}
	host = strings.Trim(host, "[]")
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
func sameOrigin(r *http.Request) bool {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	return r.Header.Get("Origin") == scheme+"://"+r.Host
}
func jsonReply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		log.Printf("response encoding: %v", err)
	}
}
func apiError(w http.ResponseWriter, status int, code, message string) {
	jsonReply(w, status, map[string]any{"error": map[string]string{"code": code, "message": message, "request_id": uuid.NewString()}})
}
func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	result := map[string]string{"web": "ok"}
	if _, _, err := s.authorized(r); err == nil {
		if s.collector.Current().Available {
			result["agent"] = "ok"
		} else {
			result["agent"] = "unavailable"
		}
	}
	jsonReply(w, http.StatusOK, result)
}

func (s *Server) authorized(r *http.Request) (auth.User, string, error) {
	cookie, err := r.Cookie("netlab_session")
	if err != nil {
		return auth.User{}, "", auth.ErrCredentials
	}
	u, err := s.auth.Session(cookie.Value)
	if err != nil {
		return auth.User{}, "", err
	}
	return u, cookie.Value, nil
}
func (s *Server) require(w http.ResponseWriter, r *http.Request) (auth.User, string, bool) {
	u, token, err := s.authorized(r)
	if err != nil {
		if errors.Is(err, auth.ErrCredentials) {
			apiError(w, http.StatusUnauthorized, "UNAUTHENTICATED", "Authentication required")
		} else {
			log.Printf("session lookup: %v", err)
			apiError(w, http.StatusServiceUnavailable, "AUTH_UNAVAILABLE", "Authentication unavailable")
		}
	}
	return u, token, err == nil
}

func (s *Server) allowLogin(remote string) bool {
	host, _, err := net.SplitHostPort(remote)
	if err != nil {
		host = remote
	}
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	for key, attempts := range s.attempts {
		if len(attempts) == 0 || now.Sub(attempts[len(attempts)-1]) > time.Minute {
			delete(s.attempts, key)
		}
	}
	if len(s.attempts) >= 1024 {
		if _, ok := s.attempts[host]; !ok {
			return false
		}
	}
	var recent []time.Time
	for _, t := range s.attempts[host] {
		if now.Sub(t) < time.Minute {
			recent = append(recent, t)
		}
	}
	if len(recent) >= 10 {
		s.attempts[host] = recent
		return false
	}
	s.attempts[host] = append(recent, now)
	return true
}
func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	if !sameOrigin(r) {
		apiError(w, 403, "ORIGIN_REJECTED", "Origin rejected")
		return
	}
	if !s.allowLogin(r.RemoteAddr) {
		apiError(w, 429, "RATE_LIMITED", "Please try again later")
		return
	}
	if !strings.HasPrefix(strings.ToLower(r.Header.Get("Content-Type")), "application/json") {
		apiError(w, 400, "INVALID_REQUEST", "JSON required")
		return
	}
	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		apiError(w, 400, "INVALID_REQUEST", "Invalid request")
		return
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		apiError(w, 400, "INVALID_REQUEST", "Invalid request")
		return
	}
	token, csrf, u, err := s.auth.Login(req.Username, req.Password)
	if err != nil {
		if errors.Is(err, auth.ErrCredentials) {
			apiError(w, 401, "INVALID_CREDENTIALS", "Invalid credentials")
		} else {
			log.Printf("login: %v", err)
			apiError(w, 503, "AUTH_UNAVAILABLE", "Authentication unavailable")
		}
		return
	}
	secure := r.TLS != nil
	http.SetCookie(w, &http.Cookie{Name: "netlab_session", Value: token, Path: "/", MaxAge: 43200, HttpOnly: true, Secure: secure, SameSite: http.SameSiteStrictMode})
	http.SetCookie(w, &http.Cookie{Name: "netlab_csrf", Value: csrf, Path: "/", MaxAge: 43200, Secure: secure, SameSite: http.SameSiteStrictMode})
	jsonReply(w, 200, u)
}
func (s *Server) session(w http.ResponseWriter, r *http.Request) {
	u, _, ok := s.require(w, r)
	if ok {
		jsonReply(w, 200, u)
	}
}
func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	u, token, ok := s.require(w, r)
	if !ok {
		return
	}
	if !sameOrigin(r) || !s.auth.CheckCSRF(u, r.Header.Get("X-CSRF-Token")) {
		apiError(w, 403, "CSRF_REJECTED", "Request rejected")
		return
	}
	if err := s.auth.Logout(token); err != nil {
		log.Printf("logout: %v", err)
		apiError(w, 503, "AUTH_UNAVAILABLE", "Authentication unavailable")
		return
	}
	for _, name := range []string{"netlab_session", "netlab_csrf"} {
		http.SetCookie(w, &http.Cookie{Name: name, Path: "/", MaxAge: -1, HttpOnly: name == "netlab_session", Secure: r.TLS != nil, SameSite: http.SameSiteStrictMode})
	}
	w.WriteHeader(http.StatusNoContent)
}
func (s *Server) interfaces(w http.ResponseWriter, r *http.Request) {
	if _, _, ok := s.require(w, r); !ok {
		return
	}
	snap := s.collector.Current()
	if !snap.Available {
		apiError(w, 503, "AGENT_UNAVAILABLE", "Agent unavailable")
		return
	}
	jsonReply(w, 200, snap.Samples)
}
func (s *Server) interfaceDetail(w http.ResponseWriter, r *http.Request) {
	if _, _, ok := s.require(w, r); !ok {
		return
	}
	snap := s.collector.Current()
	if !snap.Available {
		apiError(w, 503, "AGENT_UNAVAILABLE", "Agent unavailable")
		return
	}
	for _, item := range snap.Samples {
		if item.Interface.ID == r.PathValue("id") {
			jsonReply(w, 200, item)
			return
		}
	}
	apiError(w, 404, "NOT_FOUND", "Interface not found")
}
func (s *Server) history(w http.ResponseWriter, r *http.Request) {
	if _, _, ok := s.require(w, r); !ok {
		return
	}
	jsonReply(w, 200, s.collector.History())
}

type message struct {
	SchemaVersion int       `json:"schema_version"`
	Type          string    `json:"type"`
	Sequence      uint64    `json:"sequence"`
	Timestamp     time.Time `json:"timestamp"`
	Payload       any       `json:"payload"`
}

func (s *Server) stream(w http.ResponseWriter, r *http.Request) {
	_, token, ok := s.require(w, r)
	if !ok {
		return
	}
	if !sameOrigin(r) {
		apiError(w, 403, "ORIGIN_REJECTED", "Origin rejected")
		return
	}
	select {
	case s.connections <- struct{}{}:
		defer func() { <-s.connections }()
	default:
		apiError(w, 503, "STREAM_LIMIT", "Too many connections")
		return
	}
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer conn.CloseNow()
	ctx := conn.CloseRead(r.Context())
	initial, events, unsubscribe := s.collector.Subscribe()
	defer unsubscribe()
	write := func(typ string, snap monitor.Snapshot, payload any) error {
		raw, err := json.Marshal(message{1, typ, snap.Sequence, snap.Timestamp, payload})
		if err != nil {
			return err
		}
		deadline, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		return conn.Write(deadline, websocket.MessageText, raw)
	}
	filter := r.URL.Query().Get("interface")
	selectSamples := func(snap monitor.Snapshot) monitor.Snapshot {
		if filter != "" {
			matched := make([]monitor.Sample, 0, 1)
			for _, v := range snap.Samples {
				if v.Interface.ID == filter {
					matched = append(matched, v)
				}
			}
			snap.Samples = matched
		}
		return snap
	}
	initial = selectSamples(initial)
	if err = write("snapshot", initial, initial); err != nil {
		return
	}
	last := initial.Sequence
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if _, err := s.auth.Session(token); err != nil {
				_ = conn.Close(websocket.StatusPolicyViolation, "session expired")
				return
			}
			snap := s.collector.Current()
			if err = write("heartbeat", snap, nil); err != nil {
				return
			}
		case snap := <-events:
			if _, err := s.auth.Session(token); err != nil {
				_ = conn.Close(websocket.StatusPolicyViolation, "session expired")
				return
			}
			if snap.Sequence > last+1 {
				if err = write("event", snap, map[string]any{"code": "samples_dropped", "after_sequence": last}); err != nil {
					return
				}
				snap = selectSamples(snap)
				if err = write("snapshot", snap, snap); err != nil {
					return
				}
			} else {
				snap = selectSamples(snap)
				if err = write("metrics", snap, snap); err != nil {
					return
				}
			}
			last = snap.Sequence
		}
	}
}
