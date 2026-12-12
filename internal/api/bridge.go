package api

import (
	"net/http"

	"netlab/internal/agent"
	"netlab/internal/domain"
)

type bridgePlanInput struct {
	Target           string          `json:"target"`
	SecondaryTarget  string          `json:"secondary_target"`
	ExpectedRevision *uint64         `json:"expected_revision"`
	Profile          *domain.Profile `json:"profile"`
	SecondaryProfile *domain.Profile `json:"secondary_profile"`
}

func (s *Server) bridgePlan(w http.ResponseWriter, r *http.Request) {
	u, ok := s.admin(w, r, true)
	if !ok {
		return
	}
	var in bridgePlanInput
	if !decodeJSON(w, r, &in) {
		return
	}
	if in.Target == "" || len(in.Target) > 256 || in.SecondaryTarget == "" || len(in.SecondaryTarget) > 256 || in.Target == in.SecondaryTarget || in.ExpectedRevision == nil || in.Profile == nil || in.SecondaryProfile == nil {
		apiError(w, 400, "INVALID_REQUEST", "Invalid request")
		return
	}
	targets := in.Target + " -> " + in.SecondaryTarget
	if !s.audit(w, u, "bridge_plan", targets, "requested") {
		return
	}
	response, err := s.invoke(r.Context(), agent.Request{Method: "bridge_plan", User: u.Name, Target: in.Target, SecondaryTarget: in.SecondaryTarget, Revision: in.ExpectedRevision, Profile: in.Profile, SecondaryProfile: in.SecondaryProfile})
	if err != nil {
		s.controlFailure(w, u, "bridge_plan", targets, response, err)
		return
	}
	if response.StepPlan == nil || response.StepPlan.Kind != "bridge" {
		apiError(w, 503, "AGENT_UNAVAILABLE", "Agent response invalid")
		return
	}
	if !s.audit(w, u, "bridge_plan", response.StepPlan.ID, "created") {
		return
	}
	jsonReply(w, 200, response.StepPlan)
}

func (s *Server) bridgeApply(w http.ResponseWriter, r *http.Request) {
	u, ok := s.admin(w, r, true)
	if !ok {
		return
	}
	id, key := r.PathValue("id"), r.Header.Get("Idempotency-Key")
	if !validID(id) || key == "" || len(key) > 128 {
		apiError(w, 400, "INVALID_REQUEST", "Invalid request")
		return
	}
	if !s.audit(w, u, "bridge_apply", id, "requested") {
		return
	}
	response, err := s.invoke(r.Context(), agent.Request{Method: "bridge_apply", User: u.Name, PlanID: id, IdempotencyKey: key})
	if err != nil {
		s.controlFailure(w, u, "bridge_apply", id, response, err)
		return
	}
	if response.StepOperation == nil || response.StepOperation.Kind != "bridge" {
		apiError(w, 503, "AGENT_UNAVAILABLE", "Agent response invalid")
		return
	}
	if !s.audit(w, u, "bridge_apply", response.StepOperation.ID, response.StepOperation.Status) {
		return
	}
	jsonReply(w, 200, response.StepOperation)
}

func (s *Server) bridgeActive(w http.ResponseWriter, r *http.Request) {
	u, ok := s.admin(w, r, false)
	if !ok {
		return
	}
	response, err := s.invoke(r.Context(), agent.Request{Method: "bridge_active", User: u.Name})
	if err != nil {
		controlError(w, err)
		return
	}
	jsonReply(w, 200, response.StepOperation)
}

func (s *Server) bridgeOwned(w http.ResponseWriter, r *http.Request) {
	u, ok := s.admin(w, r, false)
	if !ok {
		return
	}
	target := r.PathValue("id")
	if target == "" || len(target) > 256 {
		apiError(w, 400, "INVALID_REQUEST", "Invalid target")
		return
	}
	response, err := s.invoke(r.Context(), agent.Request{Method: "bridge_owned", User: u.Name, Target: target})
	if err != nil {
		controlError(w, err)
		return
	}
	jsonReply(w, 200, response.StepOperation)
}

func (s *Server) bridgeOperation(w http.ResponseWriter, r *http.Request) {
	u, ok := s.admin(w, r, false)
	if !ok {
		return
	}
	id := r.PathValue("id")
	if !validID(id) {
		apiError(w, 404, "NOT_FOUND", "Operation not found")
		return
	}
	response, err := s.invoke(r.Context(), agent.Request{Method: "bridge_operation", User: u.Name, OperationID: id})
	if err != nil {
		controlError(w, err)
		return
	}
	if response.StepOperation == nil || response.StepOperation.Kind != "bridge" {
		apiError(w, 503, "AGENT_UNAVAILABLE", "Agent response invalid")
		return
	}
	jsonReply(w, 200, response.StepOperation)
}

func (s *Server) bridgeConfirm(w http.ResponseWriter, r *http.Request) {
	s.mutateIngress(w, r, "bridge_confirm")
}
func (s *Server) bridgeRollback(w http.ResponseWriter, r *http.Request) {
	s.mutateIngress(w, r, "bridge_rollback")
}
func (s *Server) bridgeRestore(w http.ResponseWriter, r *http.Request) {
	s.mutateIngress(w, r, "bridge_restore")
}
