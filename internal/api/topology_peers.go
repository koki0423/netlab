package api

import (
	"errors"
	"log"
	"net/http"
	"net/netip"
	"netlab/internal/experiment"
	"strings"
	"unicode/utf8"
)

func topologyPeerError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, experiment.ErrNotFound):
		apiError(w, 404, "NOT_FOUND", "Topology peer not found")
	case errors.Is(err, experiment.ErrConflict):
		apiError(w, 409, "REVISION_CONFLICT", "Topology peer has changed")
	case errors.Is(err, experiment.ErrCapacity):
		apiError(w, 503, "TOPOLOGY_CAPACITY", "Topology storage capacity reached")
	default:
		log.Printf("topology storage: %v", err)
		apiError(w, 503, "TOPOLOGY_STORAGE_UNAVAILABLE", "Topology storage unavailable")
	}
}
func (s *Server) topologyStorage(w http.ResponseWriter) bool {
	if s.experiments == nil {
		apiError(w, 503, "TOPOLOGY_STORAGE_UNAVAILABLE", "Topology storage unavailable")
		return false
	}
	return true
}

type peerInput struct {
	InterfaceID string `json:"interface_id"`
	Name        string `json:"name"`
	Address     string `json:"address"`
	Note        string `json:"note"`
	Revision    int64  `json:"revision,omitempty"`
}

func decodePeer(w http.ResponseWriter, r *http.Request, update bool) (experiment.TopologyPeer, bool) {
	var in peerInput
	if !decodeUserRequest(w, r, &in) {
		return experiment.TopologyPeer{}, false
	}
	in.InterfaceID = strings.TrimSpace(in.InterfaceID)
	in.Name = strings.TrimSpace(in.Name)
	in.Address = strings.TrimSpace(in.Address)
	in.Note = strings.TrimSpace(in.Note)
	validAddress := in.Address == ""
	if !validAddress {
		_, e := netip.ParseAddr(in.Address)
		_, p := netip.ParsePrefix(in.Address)
		validAddress = e == nil || p == nil
	}
	if in.InterfaceID == "" || len(in.InterfaceID) > 256 || in.Name == "" || utf8.RuneCountInString(in.Name) > 100 || len(in.Address) > 128 || !validAddress || utf8.RuneCountInString(in.Note) > 500 || (update && in.Revision < 1) || (!update && in.Revision != 0) {
		apiError(w, 400, "INVALID_REQUEST", "Invalid topology peer")
		return experiment.TopologyPeer{}, false
	}
	return experiment.TopologyPeer{InterfaceID: in.InterfaceID, Name: in.Name, Address: in.Address, Note: in.Note, Revision: in.Revision}, true
}
func (s *Server) listTopologyPeers(w http.ResponseWriter, r *http.Request) {
	if _, _, ok := s.require(w, r); !ok {
		return
	}
	if !s.topologyStorage(w) {
		return
	}
	items, err := s.experiments.TopologyPeers()
	if err != nil {
		topologyPeerError(w, err)
		return
	}
	jsonReply(w, 200, items)
}
func (s *Server) createTopologyPeer(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.admin(w, r, true); !ok {
		return
	}
	if !s.topologyStorage(w) {
		return
	}
	p, ok := decodePeer(w, r, false)
	if !ok {
		return
	}
	p, err := s.experiments.CreateTopologyPeer(p)
	if err != nil {
		topologyPeerError(w, err)
		return
	}
	jsonReply(w, 201, p)
}
func (s *Server) updateTopologyPeer(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.admin(w, r, true); !ok {
		return
	}
	if !s.topologyStorage(w) {
		return
	}
	id := r.PathValue("id")
	if !validID(id) {
		apiError(w, 400, "INVALID_REQUEST", "Invalid ID")
		return
	}
	p, ok := decodePeer(w, r, true)
	if !ok {
		return
	}
	p, err := s.experiments.UpdateTopologyPeer(id, p)
	if err != nil {
		topologyPeerError(w, err)
		return
	}
	jsonReply(w, 200, p)
}
func (s *Server) deleteTopologyPeer(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.admin(w, r, true); !ok {
		return
	}
	if !s.topologyStorage(w) {
		return
	}
	id := r.PathValue("id")
	if !validID(id) {
		apiError(w, 400, "INVALID_REQUEST", "Invalid ID")
		return
	}
	var in struct {
		Revision int64 `json:"revision"`
	}
	if !decodeUserRequest(w, r, &in) {
		return
	}
	if in.Revision < 1 {
		apiError(w, 400, "INVALID_REQUEST", "Invalid revision")
		return
	}
	if err := s.experiments.DeleteTopologyPeer(id, in.Revision); err != nil {
		topologyPeerError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
