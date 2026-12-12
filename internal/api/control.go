package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"netlab/internal/agent"
	"netlab/internal/auth"
	"netlab/internal/domain"
	"netlab/internal/transaction"
)

func (s *Server) admin(w http.ResponseWriter, r *http.Request, change bool) (auth.User, bool) {
	u, _, ok := s.require(w, r)
	if !ok {
		return auth.User{}, false
	}
	if u.Role != "admin" {
		apiError(w, 403, "FORBIDDEN", "Administrator required")
		return auth.User{}, false
	}
	if change && (!sameOrigin(r) || !s.auth.CheckCSRF(u, r.Header.Get("X-CSRF-Token"))) {
		apiError(w, 403, "CSRF_REJECTED", "Request rejected")
		return auth.User{}, false
	}
	return u, true
}
func (s *Server) invoke(ctx context.Context, req agent.Request) (agent.Response, error) {
	if s.callAgent == nil {
		return agent.Response{}, errors.New("agent unavailable")
	}
	response, err := s.callAgent(ctx, req)
	if s.recorder != nil && (strings.HasSuffix(req.Method, "_apply") || strings.HasSuffix(req.Method, "_confirm") || strings.HasSuffix(req.Method, "_rollback") || strings.HasSuffix(req.Method, "_restore")) {
		target, other := req.Target, req.SecondaryTarget
		payload := map[string]any{"method": req.Method, "user": req.User, "operation_id": req.OperationID, "success": err == nil}
		if response.Operation != nil {
			o := response.Operation
			target = o.Before.Target
			payload["operation_id"] = o.ID
			payload["status"] = o.Status
			payload["desired"] = o.Desired
			payload["disable"] = o.Disable
			payload["preflight"] = o.Preflight
			if strings.HasSuffix(req.Method, "_apply") && o.Status == "pending" {
				s.watchExperimentOperation("tc_operation", o.ID, req.User, target, "", o.Deadline)
			}
		}
		if response.StepOperation != nil {
			o := response.StepOperation
			target = o.Target
			other = o.SecondaryTarget
			payload["operation"] = o
			if strings.HasSuffix(req.Method, "_apply") && o.Status == "pending" {
				prefix := strings.TrimSuffix(req.Method, "_apply")
				s.watchExperimentOperation(prefix+"_operation", o.ID, req.User, target, other, o.Deadline)
			}
		}
		if err != nil {
			payload["error"] = "agent operation failed"
		}
		s.recorder.SubmitEvent(target, other, req.Method, payload)
	}
	return response, err
}

// Observe pending operations so Agent-driven expiry and rollback are recorded
// even when the browser never sends a subsequent request.
func (s *Server) watchExperimentOperation(method, id, user, target, other string, deadline time.Time) {
	key := method + ":" + id
	s.mu.Lock()
	if _, ok := s.watching[key]; ok {
		s.mu.Unlock()
		return
	}
	if len(s.watching) >= 128 {
		s.mu.Unlock()
		s.recorder.SubmitEvent(target, other, "operation_observation_unavailable", map[string]any{"operation_id": id, "reason": "watch limit"})
		return
	}
	s.watching[key] = struct{}{}
	s.mu.Unlock()
	go func() {
		defer func() { s.mu.Lock(); delete(s.watching, key); s.mu.Unlock() }()
		until := deadline.Add(time.Minute)
		if until.After(time.Now().Add(10 * time.Minute)) {
			until = time.Now().Add(10 * time.Minute)
		}
		ticker := time.NewTicker(500 * time.Millisecond)
		defer ticker.Stop()
		unavailable := false
		for time.Now().Before(until) {
			<-ticker.C
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			response, err := s.callAgent(ctx, agent.Request{Method: method, User: user, OperationID: id})
			cancel()
			if err != nil {
				if !unavailable {
					s.recorder.SubmitEvent(target, other, "operation_observation_unavailable", map[string]any{"operation_id": id})
					unavailable = true
				}
				continue
			}
			unavailable = false
			status := ""
			if response.Operation != nil {
				status = response.Operation.Status
			}
			if response.StepOperation != nil {
				status = response.StepOperation.Status
			}
			if status != "" && status != "pending" && status != "applying" && status != "prepared" && status != "rolling_back" {
				s.recorder.SubmitEvent(target, other, "operation_observed", map[string]any{"operation_id": id, "status": status})
				return
			}
		}
		s.recorder.SubmitEvent(target, other, "operation_observation_unavailable", map[string]any{"operation_id": id, "reason": "observation deadline"})
	}()
}
func controlError(w http.ResponseWriter, err error) {
	var e *agent.ControlError
	if !errors.As(err, &e) {
		apiError(w, 503, "AGENT_UNAVAILABLE", "Agent unavailable")
		return
	}
	switch e.Code {
	case "CONTROL_DISABLED":
		apiError(w, 503, e.Code, "Traffic control is disabled")
	case "TARGET_PROTECTED":
		apiError(w, 403, e.Code, "Target is protected")
	case "REVISION_CONFLICT", "EXPIRED", "DEGRADED":
		apiError(w, 409, e.Code, "State conflict or recovery required")
	case "INVALID_REQUEST":
		apiError(w, 400, e.Code, "Invalid request")
	case "NOT_FOUND":
		apiError(w, 404, e.Code, "Operation not found")
	case "PREFLIGHT_REQUIRED":
		apiError(w, 422, e.Code, "Physical restore preflight required")
	default:
		apiError(w, 422, "CONTROL_REJECTED", "Control request cannot be safely executed")
	}
}
func (s *Server) audit(w http.ResponseWriter, u auth.User, action, target, outcome string) bool {
	if err := s.auth.RecordAudit(u.Name, action, target, outcome); err != nil {
		log.Printf("audit: %v", err)
		apiError(w, 503, "AUDIT_UNAVAILABLE", "Audit unavailable")
		return false
	}
	return true
}
func (s *Server) controlFailure(w http.ResponseWriter, u auth.User, action, target string, response agent.Response, err error) {
	if !s.audit(w, u, action, target, "rejected") {
		return
	}
	if response.Operation != nil && response.Operation.Status == "degraded" && validID(response.Operation.ID) {
		jsonReply(w, 409, map[string]any{"error": map[string]string{"code": "DEGRADED", "message": "Recovery is required", "request_id": uuid.NewString()}, "operation": publicOp(response.Operation)})
		return
	}
	if response.StepOperation != nil && response.StepOperation.Status == "degraded" && validID(response.StepOperation.ID) {
		jsonReply(w, 409, map[string]any{"error": map[string]string{"code": "DEGRADED", "message": "Recovery is required", "request_id": uuid.NewString()}, "operation": response.StepOperation})
		return
	}
	controlError(w, err)
}
func (s *Server) capabilities(w http.ResponseWriter, r *http.Request) {
	u, _, ok := s.require(w, r)
	if !ok {
		return
	}
	response, err := s.invoke(r.Context(), agent.Request{Method: "tc_revision", User: u.Name})
	if err != nil {
		var e *agent.ControlError
		if errors.As(err, &e) && e.Code == "CONTROL_DISABLED" {
			reason := e.Message
			if reason != "disabled" && reason != "configuration_required" && reason != "capability_required" {
				reason = "disabled"
			}
			jsonReply(w, 200, map[string]any{"tc_control_enabled": false, "reason": reason})
			return
		}
		controlError(w, err)
		return
	}
	if response.Revision == nil || response.Degraded == nil {
		apiError(w, 503, "AGENT_UNAVAILABLE", "Agent response invalid")
		return
	}
	jsonReply(w, 200, map[string]any{"tc_control_enabled": true, "revision": response.Revision, "degraded": response.Degraded})
}
func (s *Server) targetStatus(w http.ResponseWriter, r *http.Request) {
	u, _, ok := s.require(w, r)
	if !ok {
		return
	}
	id := r.PathValue("id")
	if id == "" || len(id) > 256 {
		apiError(w, 400, "INVALID_REQUEST", "Invalid target")
		return
	}
	response, err := s.invoke(r.Context(), agent.Request{Method: "tc_status", User: u.Name, Target: id})
	if err != nil {
		controlError(w, err)
		return
	}
	if response.TargetState == nil {
		apiError(w, 503, "AGENT_UNAVAILABLE", "Agent response invalid")
		return
	}
	jsonReply(w, 200, response.TargetState)
}

type planInput struct {
	Kind             string  `json:"kind"`
	ExpectedRevision *uint64 `json:"expected_revision"`
	Target           struct {
		InterfaceID string `json:"interface_id"`
		Direction   string `json:"direction"`
	} `json:"target"`
	Profile *domain.Profile `json:"profile"`
}
type publicPlan struct {
	ID        string          `json:"id"`
	Revision  uint64          `json:"revision"`
	Target    string          `json:"target"`
	Direction string          `json:"direction"`
	Previous  *domain.Profile `json:"previous"`
	Desired   *domain.Profile `json:"desired"`
	Disable   bool            `json:"disable"`
	Preflight bool            `json:"preflight"`
	ExpiresAt time.Time       `json:"expires_at"`
	Warnings  []string        `json:"warnings"`
}
type publicOperation struct {
	ID        string    `json:"id"`
	PlanID    string    `json:"plan_id"`
	Status    string    `json:"status"`
	Deadline  time.Time `json:"deadline"`
	Message   string    `json:"message,omitempty"`
	User      string    `json:"user"`
	Target    string    `json:"target"`
	Disable   bool      `json:"disable"`
	Preflight bool      `json:"preflight"`
	Effects   []string  `json:"effects"`
}

func publicOp(o *transaction.Operation) publicOperation {
	v := publicOperation{ID: o.ID, PlanID: o.PlanID, Status: o.Status, Deadline: o.Deadline.UTC(), User: o.User, Target: o.Before.Target, Disable: o.Disable, Preflight: o.Preflight, Effects: o.Effects}
	if o.Status == "degraded" {
		v.Message = "復旧に失敗したか外部変更を検出しました。管理者による確認が必要です。"
	}
	return v
}
func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	if !strings.HasPrefix(strings.ToLower(r.Header.Get("Content-Type")), "application/json") {
		apiError(w, 400, "INVALID_REQUEST", "JSON required")
		return false
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		apiError(w, 400, "INVALID_REQUEST", "Invalid request")
		return false
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		apiError(w, 400, "INVALID_REQUEST", "Invalid request")
		return false
	}
	return true
}
func (s *Server) createPlan(w http.ResponseWriter, r *http.Request) {
	u, ok := s.admin(w, r, true)
	if !ok {
		return
	}
	var in planInput
	if !decodeJSON(w, r, &in) {
		return
	}
	disable := in.Kind == "tc_disable"
	preflight := in.Kind == "tc_preflight"
	if (in.Kind != "tc_update" && !disable && !preflight) || in.Target.Direction != "egress" || in.Target.InterfaceID == "" || len(in.Target.InterfaceID) > 256 || in.ExpectedRevision == nil || ((disable || preflight) && in.Profile != nil) || (!disable && !preflight && in.Profile == nil) {
		apiError(w, 400, "INVALID_REQUEST", "Invalid request")
		return
	}
	if !s.audit(w, u, "plan", in.Target.InterfaceID, "requested") {
		return
	}
	result, err := s.invoke(r.Context(), agent.Request{Method: "tc_plan", User: u.Name, Target: in.Target.InterfaceID, Revision: in.ExpectedRevision, Profile: in.Profile, Disable: disable, Preflight: preflight})
	if err != nil {
		s.controlFailure(w, u, "plan", in.Target.InterfaceID, result, err)
		return
	}
	if result.Plan == nil {
		apiError(w, 503, "AGENT_UNAVAILABLE", "Agent response invalid")
		return
	}
	p := result.Plan
	if !s.audit(w, u, "plan", p.ID, "created") {
		return
	}
	var desired *domain.Profile
	if !p.Disable {
		v := p.Desired
		desired = &v
	}
	warnings := []string{"管理経路の物理分離は設定された申告に基づきます。", "設定変更・復旧時にキュー内パケットの破棄やカウンターのリセットが発生する場合があります。"}
	if p.Disable {
		warnings = append(warnings, "無効化の適用中に Agent が停止した場合、復旧操作が必要になることがあります。")
	}
	if p.Preflight {
		warnings = append(warnings, "事前検証は対象 NIC に影響を与え得るゼロ設定を一時適用し、自動で元に戻します。")
	}
	if !p.Disable && p.Desired.LossPct == 100 {
		warnings = append(warnings, "100% の損失は対象方向の通信を遮断します。")
	}
	jsonReply(w, 200, publicPlan{ID: p.ID, Revision: p.Revision, Target: p.Before.Target, Direction: "egress", Previous: p.Before.Profile, Desired: desired, Disable: p.Disable, Preflight: p.Preflight, ExpiresAt: p.ExpiresAt.UTC(), Warnings: warnings})
}
func validID(id string) bool { _, err := uuid.Parse(id); return err == nil }
func (s *Server) applyPlan(w http.ResponseWriter, r *http.Request) {
	u, ok := s.admin(w, r, true)
	if !ok {
		return
	}
	id := r.PathValue("id")
	key := r.Header.Get("Idempotency-Key")
	if !validID(id) || key == "" || len(key) > 128 {
		apiError(w, 400, "INVALID_REQUEST", "Invalid operation identifier")
		return
	}
	if !s.audit(w, u, "apply", id, "requested") {
		return
	}
	response, err := s.invoke(r.Context(), agent.Request{Method: "tc_apply", User: u.Name, PlanID: id, IdempotencyKey: key})
	if err != nil {
		s.controlFailure(w, u, "apply", id, response, err)
		return
	}
	if response.Operation == nil {
		apiError(w, 503, "AGENT_UNAVAILABLE", "Agent response invalid")
		return
	}
	if !s.audit(w, u, "apply", response.Operation.ID, response.Operation.Status) {
		return
	}
	jsonReply(w, 200, publicOp(response.Operation))
}
func (s *Server) getOperation(w http.ResponseWriter, r *http.Request) {
	u, ok := s.admin(w, r, false)
	if !ok {
		return
	}
	id := r.PathValue("id")
	if !validID(id) {
		apiError(w, 404, "NOT_FOUND", "Operation not found")
		return
	}
	response, err := s.invoke(r.Context(), agent.Request{Method: "tc_operation", User: u.Name, OperationID: id})
	if err != nil {
		controlError(w, err)
		return
	}
	if response.Operation == nil {
		apiError(w, 503, "AGENT_UNAVAILABLE", "Agent response invalid")
		return
	}
	jsonReply(w, 200, publicOp(response.Operation))
}
func (s *Server) activeOperation(w http.ResponseWriter, r *http.Request) {
	u, ok := s.admin(w, r, false)
	if !ok {
		return
	}
	response, err := s.invoke(r.Context(), agent.Request{Method: "tc_active", User: u.Name})
	if err != nil {
		controlError(w, err)
		return
	}
	if response.Operation == nil {
		jsonReply(w, 200, nil)
		return
	}
	jsonReply(w, 200, publicOp(response.Operation))
}
func (s *Server) operationHistory(w http.ResponseWriter, r *http.Request) {
	u, ok := s.admin(w, r, false)
	if !ok {
		return
	}
	response, err := s.invoke(r.Context(), agent.Request{Method: "tc_history", User: u.Name})
	if err != nil {
		controlError(w, err)
		return
	}
	items := make([]publicOperation, 0, len(response.Operations))
	for i := range response.Operations {
		items = append(items, publicOp(&response.Operations[i]))
	}
	jsonReply(w, 200, items)
}
func (s *Server) confirmOperation(w http.ResponseWriter, r *http.Request) {
	s.mutateOperation(w, r, "tc_confirm", "confirm")
}
func (s *Server) rollbackOperation(w http.ResponseWriter, r *http.Request) {
	s.mutateOperation(w, r, "tc_rollback", "rollback")
}
func (s *Server) mutateOperation(w http.ResponseWriter, r *http.Request, method, action string) {
	u, ok := s.admin(w, r, true)
	if !ok {
		return
	}
	id := r.PathValue("id")
	if !validID(id) {
		apiError(w, 400, "INVALID_REQUEST", "Invalid operation identifier")
		return
	}
	if !s.audit(w, u, action, id, "requested") {
		return
	}
	response, err := s.invoke(r.Context(), agent.Request{Method: method, User: u.Name, OperationID: id})
	if err != nil {
		s.controlFailure(w, u, action, id, response, err)
		return
	}
	if response.Operation == nil {
		apiError(w, 503, "AGENT_UNAVAILABLE", "Agent response invalid")
		return
	}
	if !s.audit(w, u, action, id, response.Operation.Status) {
		return
	}
	jsonReply(w, 200, publicOp(response.Operation))
}
func (s *Server) auditHistory(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.admin(w, r, false); !ok {
		return
	}
	records, err := s.auth.Audit(100)
	if err != nil {
		log.Printf("audit query: %v", err)
		apiError(w, 503, "AUDIT_UNAVAILABLE", "Audit unavailable")
		return
	}
	jsonReply(w, 200, records)
}
