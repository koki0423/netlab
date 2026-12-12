package api

import (
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"strings"

	"netlab/internal/auth"
)

func decodeUserRequest(w http.ResponseWriter, r *http.Request, value any) bool {
	if !strings.HasPrefix(strings.ToLower(r.Header.Get("Content-Type")), "application/json") {
		apiError(w, 400, "INVALID_REQUEST", "JSON required")
		return false
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	dec.DisallowUnknownFields()
	if err := dec.Decode(value); err != nil {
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

func (s *Server) listUsers(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.admin(w, r, false); !ok {
		return
	}
	users, truncated, err := s.auth.Users()
	if err != nil {
		log.Printf("list users: %v", err)
		apiError(w, 503, "AUTH_UNAVAILABLE", "Authentication unavailable")
		return
	}
	jsonReply(w, 200, map[string]any{"users": users, "truncated": truncated})
}

func (s *Server) createViewer(w http.ResponseWriter, r *http.Request) {
	u, ok := s.admin(w, r, true)
	if !ok {
		return
	}
	var input struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if !decodeUserRequest(w, r, &input) {
		return
	}
	if err := s.auth.CreateViewerByAdmin(u.Name, input.Username, input.Password); err != nil {
		switch {
		case errors.Is(err, auth.ErrInvalidUserInput):
			apiError(w, 400, "INVALID_REQUEST", "Invalid username or password")
		case errors.Is(err, auth.ErrUserExists):
			apiError(w, 409, "USER_EXISTS", "User already exists")
		default:
			log.Printf("create viewer: %v", err)
			apiError(w, 503, "AUTH_UNAVAILABLE", "Authentication unavailable")
		}
		return
	}
	jsonReply(w, 201, auth.User{Name: input.Username, Role: "viewer"})
}

func (s *Server) changePassword(w http.ResponseWriter, r *http.Request) {
	u, _, ok := s.require(w, r)
	if !ok {
		return
	}
	if !sameOrigin(r) || !s.auth.CheckCSRF(u, r.Header.Get("X-CSRF-Token")) {
		apiError(w, 403, "CSRF_REJECTED", "Request rejected")
		return
	}
	if !s.allowLogin(r.RemoteAddr) {
		apiError(w, 429, "RATE_LIMITED", "Please try again later")
		return
	}
	var input struct {
		Current string `json:"current_password"`
		Next    string `json:"new_password"`
	}
	if !decodeUserRequest(w, r, &input) {
		return
	}
	if err := s.auth.ChangePassword(u.Name, input.Current, input.Next); err != nil {
		switch {
		case errors.Is(err, auth.ErrInvalidUserInput):
			apiError(w, 400, "INVALID_REQUEST", "Invalid password")
		case errors.Is(err, auth.ErrCredentials):
			apiError(w, 403, "INVALID_CREDENTIALS", "Invalid credentials")
		default:
			log.Printf("change password: %v", err)
			apiError(w, 503, "AUTH_UNAVAILABLE", "Authentication unavailable")
		}
		return
	}
	for _, name := range []string{"netlab_session", "netlab_csrf"} {
		http.SetCookie(w, &http.Cookie{Name: name, Path: "/", MaxAge: -1, HttpOnly: name == "netlab_session", Secure: r.TLS != nil, SameSite: http.SameSiteStrictMode})
	}
	w.WriteHeader(http.StatusNoContent)
}
