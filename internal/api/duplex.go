package api

import (
	"net/http"

	"netlab/internal/agent"
	"netlab/internal/domain"
)

type duplexPlanInput struct {
	Target           string          `json:"target"`
	ExpectedRevision *uint64         `json:"expected_revision"`
	Ingress          *domain.Profile `json:"ingress"`
	Egress           *domain.Profile `json:"egress"`
}

func (s *Server) duplexDisablePlan(w http.ResponseWriter, r *http.Request) {
	s.duplexDirectionPlan(w, r, false)
}

func (s *Server) duplexEnablePlan(w http.ResponseWriter, r *http.Request) {
	s.duplexDirectionPlan(w, r, true)
}

func (s *Server) duplexDirectionPlan(w http.ResponseWriter, r *http.Request, enable bool) {
	u, ok := s.admin(w, r, true)
	if !ok {
		return
	}
	var in struct {
		Target           string  `json:"target"`
		ExpectedRevision *uint64 `json:"expected_revision"`
		Direction        string  `json:"direction"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	if in.Target == "" || len(in.Target) > 256 || in.ExpectedRevision == nil || (in.Direction != "ingress" && in.Direction != "egress") {
		apiError(w, 400, "INVALID_REQUEST", "Invalid request")
		return
	}
	method := "duplex_disable_plan"
	if enable {
		method = "duplex_enable_plan"
	}
	if !s.audit(w, u, method, in.Target, "requested") {
		return
	}
	response, err := s.invoke(r.Context(), agent.Request{Method: method, User: u.Name, Target: in.Target, Revision: in.ExpectedRevision, Direction: in.Direction})
	if err != nil {
		s.controlFailure(w, u, method, in.Target, response, err)
		return
	}
	if response.StepPlan == nil || response.StepPlan.Kind != "duplex" || (!enable && response.StepPlan.DisabledDirection != in.Direction) || (enable && response.StepPlan.EnableDirection != in.Direction) {
		apiError(w, 503, "AGENT_UNAVAILABLE", "Agent response invalid")
		return
	}
	if !s.audit(w, u, method, response.StepPlan.ID, "created") {
		return
	}
	jsonReply(w, 200, response.StepPlan)
}

func (s *Server) duplexPlan(w http.ResponseWriter, r *http.Request) {
	u, ok := s.admin(w, r, true)
	if !ok {
		return
	}
	var in duplexPlanInput
	if !decodeJSON(w, r, &in) {
		return
	}
	if in.Target == "" || len(in.Target) > 256 || in.ExpectedRevision == nil || in.Ingress == nil || in.Egress == nil {
		apiError(w, 400, "INVALID_REQUEST", "Invalid request")
		return
	}
	if !s.audit(w, u, "duplex_plan", in.Target, "requested") {
		return
	}
	response, err := s.invoke(r.Context(), agent.Request{Method: "duplex_plan", User: u.Name, Target: in.Target, Revision: in.ExpectedRevision, Profile: in.Ingress, SecondaryProfile: in.Egress})
	if err != nil {
		s.controlFailure(w, u, "duplex_plan", in.Target, response, err)
		return
	}
	if response.StepPlan == nil || response.StepPlan.Kind != "duplex" {
		apiError(w, 503, "AGENT_UNAVAILABLE", "Agent response invalid")
		return
	}
	if !s.audit(w, u, "duplex_plan", response.StepPlan.ID, "created") {
		return
	}
	jsonReply(w, 200, response.StepPlan)
}

func (s *Server) duplexApply(w http.ResponseWriter, r *http.Request) {
	u, ok := s.admin(w, r, true)
	if !ok {
		return
	}
	id, key := r.PathValue("id"), r.Header.Get("Idempotency-Key")
	if !validID(id) || key == "" || len(key) > 128 {
		apiError(w, 400, "INVALID_REQUEST", "Invalid request")
		return
	}
	if !s.audit(w, u, "duplex_apply", id, "requested") {
		return
	}
	response, err := s.invoke(r.Context(), agent.Request{Method: "duplex_apply", User: u.Name, PlanID: id, IdempotencyKey: key})
	if err != nil {
		s.controlFailure(w, u, "duplex_apply", id, response, err)
		return
	}
	if response.StepOperation == nil || response.StepOperation.Kind != "duplex" {
		apiError(w, 503, "AGENT_UNAVAILABLE", "Agent response invalid")
		return
	}
	if !s.audit(w, u, "duplex_apply", response.StepOperation.ID, response.StepOperation.Status) {
		return
	}
	jsonReply(w, 200, response.StepOperation)
}

func (s *Server) duplexActive(w http.ResponseWriter, r *http.Request) {
	u, ok := s.admin(w, r, false)
	if !ok {
		return
	}
	response, err := s.invoke(r.Context(), agent.Request{Method: "duplex_active", User: u.Name})
	if err != nil {
		controlError(w, err)
		return
	}
	jsonReply(w, 200, response.StepOperation)
}

func (s *Server) duplexOwned(w http.ResponseWriter, r *http.Request) {
	u, ok := s.admin(w, r, false)
	if !ok {
		return
	}
	target := r.PathValue("id")
	if target == "" || len(target) > 256 {
		apiError(w, 400, "INVALID_REQUEST", "Invalid target")
		return
	}
	response, err := s.invoke(r.Context(), agent.Request{Method: "duplex_owned", User: u.Name, Target: target})
	if err != nil {
		controlError(w, err)
		return
	}
	jsonReply(w, 200, response.StepOperation)
}

func (s *Server) duplexOperation(w http.ResponseWriter, r *http.Request) {
	u, ok := s.admin(w, r, false)
	if !ok {
		return
	}
	id := r.PathValue("id")
	if !validID(id) {
		apiError(w, 404, "NOT_FOUND", "Operation not found")
		return
	}
	response, err := s.invoke(r.Context(), agent.Request{Method: "duplex_operation", User: u.Name, OperationID: id})
	if err != nil {
		controlError(w, err)
		return
	}
	if response.StepOperation == nil || response.StepOperation.Kind != "duplex" {
		apiError(w, 503, "AGENT_UNAVAILABLE", "Agent response invalid")
		return
	}
	jsonReply(w, 200, response.StepOperation)
}

func (s *Server) duplexConfirm(w http.ResponseWriter, r *http.Request) {
	s.mutateIngress(w, r, "duplex_confirm")
}
func (s *Server) duplexRollback(w http.ResponseWriter, r *http.Request) {
	s.mutateIngress(w, r, "duplex_rollback")
}
func (s *Server) duplexRestore(w http.ResponseWriter, r *http.Request) {
	s.mutateIngress(w, r, "duplex_restore")
}
