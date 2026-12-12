package api

import (
	"net/http"
	"netlab/internal/agent"
)

func (s *Server) systemStatus(w http.ResponseWriter, r *http.Request) {
	if _, _, ok := s.require(w, r); !ok {
		return
	}
	jsonReply(w, 200, s.system.Snapshot())
}

func (s *Server) flowStatus(w http.ResponseWriter, r *http.Request) {
	u, _, ok := s.require(w, r)
	if !ok {
		return
	}
	response, err := s.invoke(r.Context(), agent.Request{Method: "flow_status", User: u.Name})
	if err != nil {
		controlError(w, err)
		return
	}
	if response.Flow == nil {
		apiError(w, 503, "AGENT_UNAVAILABLE", "Flow status unavailable")
		return
	}
	jsonReply(w, 200, response.Flow)
}
func (s *Server) tcpStatus(w http.ResponseWriter, r *http.Request) {
	u, _, ok := s.require(w, r)
	if !ok {
		return
	}
	response, err := s.invoke(r.Context(), agent.Request{Method: "tcp_status", User: u.Name})
	if err != nil {
		controlError(w, err)
		return
	}
	if response.TCP == nil {
		apiError(w, 503, "AGENT_UNAVAILABLE", "TCP observation unavailable")
		return
	}
	jsonReply(w, 200, response.TCP)
}
func (s *Server) flowStart(w http.ResponseWriter, r *http.Request) {
	u, ok := s.admin(w, r, true)
	if !ok {
		return
	}
	var in struct {
		Target          string `json:"target"`
		SecondaryTarget string `json:"secondary_target"`
		Mode            string `json:"mode"`
		DurationSeconds int    `json:"duration_seconds"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	if in.Target == "" || len(in.Target) > 256 || len(in.SecondaryTarget) > 256 || in.SecondaryTarget == in.Target || (in.SecondaryTarget != "" && in.Mode != "inline_ingress") || (in.Mode != "endpoint" && in.Mode != "inline_ingress") || in.DurationSeconds < 1 || in.DurationSeconds > 300 {
		apiError(w, 400, "INVALID_REQUEST", "Invalid capture request")
		return
	}
	if !s.audit(w, u, "flow_start", in.Target, "requested") {
		return
	}
	response, err := s.invoke(r.Context(), agent.Request{Method: "flow_start", User: u.Name, Target: in.Target, SecondaryTarget: in.SecondaryTarget, FlowMode: in.Mode, DurationSeconds: in.DurationSeconds})
	if err != nil {
		controlError(w, err)
		return
	}
	if response.Flow == nil {
		apiError(w, 503, "AGENT_UNAVAILABLE", "Flow response unavailable")
		return
	}
	jsonReply(w, http.StatusAccepted, response.Flow)
}
func (s *Server) flowStop(w http.ResponseWriter, r *http.Request) {
	u, ok := s.admin(w, r, true)
	if !ok {
		return
	}
	if !s.audit(w, u, "flow_stop", "", "requested") {
		return
	}
	response, err := s.invoke(r.Context(), agent.Request{Method: "flow_stop", User: u.Name})
	if err != nil {
		controlError(w, err)
		return
	}
	if response.Flow == nil {
		apiError(w, 503, "AGENT_UNAVAILABLE", "Flow response unavailable")
		return
	}
	jsonReply(w, 200, response.Flow)
}
