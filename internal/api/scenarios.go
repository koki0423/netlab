package api

import (
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"strings"

	"netlab/internal/experiment"
	"netlab/internal/scenario"
)

func scenarioError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, experiment.ErrNotFound):
		apiError(w, 404, "NOT_FOUND", "Scenario not found")
	case errors.Is(err, experiment.ErrConflict):
		apiError(w, 409, "REVISION_CONFLICT", "Scenario has changed")
	case errors.Is(err, experiment.ErrCapacity):
		apiError(w, 503, "SCENARIO_CAPACITY", "Scenario capacity reached")
	default:
		log.Printf("scenario storage: %v", err)
		apiError(w, 503, "SCENARIO_STORAGE_UNAVAILABLE", "Scenario storage unavailable")
	}
}

type scenarioInput struct {
	YAML     string `json:"yaml"`
	Revision *int64 `json:"revision,omitempty"`
}

func decodeScenario(w http.ResponseWriter, r *http.Request) (scenarioInput, bool) {
	var in scenarioInput
	if !strings.HasPrefix(strings.ToLower(r.Header.Get("Content-Type")), "application/json") {
		apiError(w, 400, "INVALID_REQUEST", "JSON required")
		return in, false
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 7<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		apiError(w, 400, "INVALID_REQUEST", "Invalid scenario request")
		return in, false
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		apiError(w, 400, "INVALID_REQUEST", "Invalid scenario request")
		return in, false
	}
	return in, true
}
func (s *Server) parseScenario(w http.ResponseWriter, raw string) (scenario.Scenario, bool) {
	parsed, err := scenario.Parse([]byte(raw), s.scenarioLimits)
	if err != nil {
		apiError(w, 400, "INVALID_SCENARIO", err.Error())
		return scenario.Scenario{}, false
	}
	return parsed, true
}
func (s *Server) scenarioStorage(w http.ResponseWriter) bool {
	if s.experiments == nil {
		apiError(w, 503, "SCENARIO_STORAGE_UNAVAILABLE", "Scenario storage unavailable")
		return false
	}
	return true
}
func (s *Server) listScenarios(w http.ResponseWriter, r *http.Request) {
	if _, _, ok := s.require(w, r); !ok {
		return
	}
	if !s.scenarioStorage(w) {
		return
	}
	offset, err := pageOffset(r)
	if err != nil {
		apiError(w, 400, "INVALID_REQUEST", "Invalid offset")
		return
	}
	items, err := s.experiments.ListScenarios(100, offset)
	if err != nil {
		scenarioError(w, err)
		return
	}
	jsonReply(w, 200, items)
}
func (s *Server) validateScenario(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.admin(w, r, true); !ok {
		return
	}
	in, ok := decodeScenario(w, r)
	if !ok {
		return
	}
	if in.Revision != nil {
		apiError(w, 400, "INVALID_REQUEST", "Revision is not allowed")
		return
	}
	v, ok := s.parseScenario(w, in.YAML)
	if !ok {
		return
	}
	jsonReply(w, 200, v)
}
func (s *Server) createScenario(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.admin(w, r, true); !ok {
		return
	}
	if !s.scenarioStorage(w) {
		return
	}
	in, ok := decodeScenario(w, r)
	if !ok {
		return
	}
	if in.Revision != nil {
		apiError(w, 400, "INVALID_REQUEST", "Revision is not allowed")
		return
	}
	v, ok := s.parseScenario(w, in.YAML)
	if !ok {
		return
	}
	doc, err := s.experiments.CreateScenario(v.Name, in.YAML)
	if err != nil {
		scenarioError(w, err)
		return
	}
	jsonReply(w, 201, doc)
}
func (s *Server) getScenario(w http.ResponseWriter, r *http.Request) {
	if _, _, ok := s.require(w, r); !ok {
		return
	}
	if !s.scenarioStorage(w) {
		return
	}
	id := r.PathValue("id")
	if !validID(id) {
		apiError(w, 400, "INVALID_REQUEST", "Invalid ID")
		return
	}
	doc, err := s.experiments.Scenario(id)
	if err != nil {
		scenarioError(w, err)
		return
	}
	jsonReply(w, 200, doc)
}
func (s *Server) updateScenario(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.admin(w, r, true); !ok {
		return
	}
	if !s.scenarioStorage(w) {
		return
	}
	id := r.PathValue("id")
	if !validID(id) {
		apiError(w, 400, "INVALID_REQUEST", "Invalid ID")
		return
	}
	in, ok := decodeScenario(w, r)
	if !ok {
		return
	}
	if in.Revision == nil || *in.Revision < 1 {
		apiError(w, 400, "INVALID_REQUEST", "Revision required")
		return
	}
	v, ok := s.parseScenario(w, in.YAML)
	if !ok {
		return
	}
	doc, err := s.experiments.UpdateScenario(id, v.Name, in.YAML, *in.Revision)
	if err != nil {
		scenarioError(w, err)
		return
	}
	jsonReply(w, 200, doc)
}
func (s *Server) deleteScenario(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.admin(w, r, true); !ok {
		return
	}
	if !s.scenarioStorage(w) {
		return
	}
	id := r.PathValue("id")
	if !validID(id) {
		apiError(w, 400, "INVALID_REQUEST", "Invalid ID")
		return
	}
	var in struct {
		Revision *int64 `json:"revision"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	if in.Revision == nil || *in.Revision < 1 {
		apiError(w, 400, "INVALID_REQUEST", "Revision required")
		return
	}
	if err := s.experiments.DeleteScenario(id, *in.Revision); err != nil {
		scenarioError(w, err)
		return
	}
	w.WriteHeader(204)
}
