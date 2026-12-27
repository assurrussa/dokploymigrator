package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/assurrussa/dokploymigrator/internal/recovery"
)

type recoveryEngine interface {
	Impact(ctx context.Context, id string) (recovery.Report, error)
	Preview(ctx context.Context, req recovery.Request) (recovery.Preview, error)
	Run(ctx context.Context, req recovery.Request) (recovery.Progress, error)
	Status(ctx context.Context, id string) (recovery.Progress, error)
}

// WithRecovery attaches the optional inspection and recovery backend before serving.
func (s *Server) WithRecovery(engine recoveryEngine) { s.recovery = engine }

func (s *Server) readyForRecovery(w http.ResponseWriter) bool {
	w.Header().Set("Cache-Control", "no-store")
	if s.recovery == nil {
		writeError(w, http.StatusServiceUnavailable, errors.New("missing Dokploy DB configuration"))
		return false
	}
	return true
}

func (s *Server) handleImpact(w http.ResponseWriter, r *http.Request) {
	if !s.readyForRecovery(w) {
		return
	}
	id := r.URL.Query().Get("serverId")
	if id == "" || len(id) > 256 {
		writeError(w, http.StatusBadRequest, errors.New("serverId required"))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
	defer cancel()
	report, err := s.recovery.Impact(ctx, id)
	respondRecovery(w, report, err)
}

func (s *Server) handleProgress(w http.ResponseWriter, r *http.Request) {
	if !s.readyForRecovery(w) {
		return
	}
	result, err := s.recovery.Status(r.Context(), r.URL.Query().Get("jobId"))
	respondRecovery(w, result, err)
}

func (s *Server) handleRecovery(w http.ResponseWriter, r *http.Request) {
	if !s.checkAdminToken(w, r) || !s.readyForRecovery(w) {
		return
	}
	var req recovery.Request
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	dec.DisallowUnknownFields()
	if dec.Decode(&req) != nil || req.JobID == "" || !errors.Is(dec.Decode(new(any)), io.EOF) {
		writeError(w, http.StatusBadRequest, errors.New("invalid recovery request"))
		return
	}
	if r.URL.Path == "/api/recovery/preview" {
		ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
		defer cancel()
		result, err := s.recovery.Preview(ctx, req)
		respondRecovery(w, result, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), time.Hour)
	defer cancel()
	result, err := s.recovery.Run(ctx, req)
	respondRecovery(w, result, err)
}

func respondRecovery(w http.ResponseWriter, result any, err error) {
	if err != nil {
		writeError(w, http.StatusConflict, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}
