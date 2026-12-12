package api

import (
	"net/http"

	"netlab/internal/agent"
	"netlab/internal/domain"
)

type ingressPlanInput struct {
	Target           string          `json:"target"`
	ExpectedRevision *uint64         `json:"expected_revision"`
	Profile          *domain.Profile `json:"profile"`
}

func (s *Server) ingressPromotePlan(w http.ResponseWriter, r *http.Request) {
	u, ok := s.admin(w, r, true)
	if !ok {
		return
	}
	var in ingressPlanInput
	if !decodeJSON(w, r, &in) {
		return
	}
	if in.Target == "" || len(in.Target) > 256 || in.ExpectedRevision == nil || in.Profile == nil {
		apiError(w, 400, "INVALID_REQUEST", "Invalid request")
		return
	}
	if !s.audit(w, u, "ingress_promote_plan", in.Target, "requested") {
		return
	}
	response, err := s.invoke(r.Context(), agent.Request{Method: "ingress_promote_plan", User: u.Name, Target: in.Target, Revision: in.ExpectedRevision, Profile: in.Profile})
	if err != nil {
		s.controlFailure(w, u, "ingress_promote_plan", in.Target, response, err)
		return
	}
	if response.StepPlan == nil || response.StepPlan.Kind != "" || response.StepPlan.PromotionDesired == nil {
		apiError(w, 503, "AGENT_UNAVAILABLE", "Agent response invalid")
		return
	}
	if !s.audit(w, u, "ingress_promote_plan", response.StepPlan.ID, "created") {
		return
	}
	jsonReply(w, 200, response.StepPlan)
}

func (s *Server) ingressPlan(w http.ResponseWriter, r *http.Request) {
	u, ok := s.admin(w, r, true)
	if !ok {
		return
	}
	var in ingressPlanInput
	if !decodeJSON(w, r, &in) {
		return
	}
	if in.Target == "" || len(in.Target) > 256 || in.ExpectedRevision == nil || in.Profile == nil {
		apiError(w, 400, "INVALID_REQUEST", "Invalid request")
		return
	}
	if !s.audit(w, u, "ingress_plan", in.Target, "requested") {
		return
	}
	response, err := s.invoke(r.Context(), agent.Request{Method: "ingress_plan", User: u.Name, Target: in.Target, Revision: in.ExpectedRevision, Profile: in.Profile})
	if err != nil {
		s.controlFailure(w, u, "ingress_plan", in.Target, response, err)
		return
	}
	if response.StepPlan == nil {
		apiError(w, 503, "AGENT_UNAVAILABLE", "Agent response invalid")
		return
	}
	if !s.audit(w, u, "ingress_plan", response.StepPlan.ID, "created") {
		return
	}
	jsonReply(w, 200, response.StepPlan)
}
func (s *Server) ingressApply(w http.ResponseWriter, r *http.Request) {
	u, ok := s.admin(w, r, true)
	if !ok {
		return
	}
	id, key := r.PathValue("id"), r.Header.Get("Idempotency-Key")
	if !validID(id) || key == "" || len(key) > 128 {
		apiError(w, 400, "INVALID_REQUEST", "Invalid request")
		return
	}
	if !s.audit(w, u, "ingress_apply", id, "requested") {
		return
	}
	response, err := s.invoke(r.Context(), agent.Request{Method: "ingress_apply", User: u.Name, PlanID: id, IdempotencyKey: key})
	if err != nil {
		s.controlFailure(w, u, "ingress_apply", id, response, err)
		return
	}
	if response.StepOperation == nil {
		apiError(w, 503, "AGENT_UNAVAILABLE", "Agent response invalid")
		return
	}
	if !s.audit(w, u, "ingress_apply", response.StepOperation.ID, response.StepOperation.Status) {
		return
	}
	jsonReply(w, 200, response.StepOperation)
}
func (s *Server) ingressActive(w http.ResponseWriter, r *http.Request) {
	u, ok := s.admin(w, r, false)
	if !ok {
		return
	}
	response, err := s.invoke(r.Context(), agent.Request{Method: "ingress_active", User: u.Name})
	if err != nil {
		controlError(w, err)
		return
	}
	jsonReply(w, 200, response.StepOperation)
}
func (s *Server) ingressOwned(w http.ResponseWriter, r *http.Request) {
	u, ok := s.admin(w, r, false)
	if !ok {
		return
	}
	target := r.PathValue("id")
	if target == "" || len(target) > 256 {
		apiError(w, 400, "INVALID_REQUEST", "Invalid target")
		return
	}
	response, err := s.invoke(r.Context(), agent.Request{Method: "ingress_owned", User: u.Name, Target: target})
	if err != nil {
		controlError(w, err)
		return
	}
	jsonReply(w, 200, response.StepOperation)
}
func (s *Server) ingressOperation(w http.ResponseWriter, r *http.Request) {
	u, ok := s.admin(w, r, false)
	if !ok {
		return
	}
	id := r.PathValue("id")
	if !validID(id) {
		apiError(w, 404, "NOT_FOUND", "Operation not found")
		return
	}
	response, err := s.invoke(r.Context(), agent.Request{Method: "ingress_operation", User: u.Name, OperationID: id})
	if err != nil {
		controlError(w, err)
		return
	}
	if response.StepOperation == nil {
		apiError(w, 503, "AGENT_UNAVAILABLE", "Agent response invalid")
		return
	}
	jsonReply(w, 200, response.StepOperation)
}
func (s *Server) ingressConfirm(w http.ResponseWriter, r *http.Request) {
	s.mutateIngress(w, r, "ingress_confirm")
}
func (s *Server) ingressRollback(w http.ResponseWriter, r *http.Request) {
	s.mutateIngress(w, r, "ingress_rollback")
}
func (s *Server) ingressRestore(w http.ResponseWriter, r *http.Request) {
	s.mutateIngress(w, r, "ingress_restore")
}
func (s *Server) mutateIngress(w http.ResponseWriter, r *http.Request, method string) {
	u, ok := s.admin(w, r, true)
	if !ok {
		return
	}
	id := r.PathValue("id")
	if !validID(id) {
		apiError(w, 404, "NOT_FOUND", "Operation not found")
		return
	}
	if !s.audit(w, u, method, id, "requested") {
		return
	}
	response, err := s.invoke(r.Context(), agent.Request{Method: method, User: u.Name, OperationID: id})
	if err != nil {
		s.controlFailure(w, u, method, id, response, err)
		return
	}
	if response.StepOperation == nil {
		apiError(w, 503, "AGENT_UNAVAILABLE", "Agent response invalid")
		return
	}
	if !s.audit(w, u, method, id, response.StepOperation.Status) {
		return
	}
	jsonReply(w, 200, response.StepOperation)
}
