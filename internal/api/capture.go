package api

import (
	"encoding/json"
	"fmt"
	"net/http"
)

func (s *Server) captureView(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	writeJSON(w, 200, map[string]any{
		"status": s.sip.CaptureStatus(),
		"items":  s.sip.CaptureFiles(),
	})
}

func (s *Server) captureStart(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	var req struct {
		DurationS int `json:"duration_s"`
		MaxMB     int `json:"max_mb"`
	}
	if r.ContentLength != 0 {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, 400, map[string]any{"code": "VALIDATION_FAILED", "message": "invalid json"})
			return
		}
	}
	st, err := s.sip.StartCapture(req.DurationS, req.MaxMB)
	if err != nil {
		writeJSON(w, 409, map[string]any{"code": "CAPTURE_CONFLICT", "message": err.Error(), "status": st})
		return
	}
	writeJSON(w, 200, map[string]any{"status": st})
}

func (s *Server) captureStop(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	writeJSON(w, 200, map[string]any{"status": s.sip.StopCapture()})
}

func (s *Server) captureDownload(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	name := r.PathValue("name")
	path, err := s.sip.CaptureFilePath(name)
	if err != nil {
		writeJSON(w, 404, map[string]any{"code": "NOT_FOUND", "message": "capture not found"})
		return
	}
	w.Header().Set("Content-Type", "application/vnd.tcpdump.pcap")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", name))
	http.ServeFile(w, r, path)
}
