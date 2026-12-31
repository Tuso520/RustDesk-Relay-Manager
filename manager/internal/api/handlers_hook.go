package api

import (
	"encoding/json"
	"io"
	"net/http"
	"net/netip"
	"strings"

	"github.com/rustdesk-relay-manager/manager/internal/version"
)

type selectRequest struct {
	SourceIP  string `json:"source_ip"`
	TargetIP  string `json:"target_ip"`
	RequestID string `json:"request_id"`
}

type selectResponse struct {
	APIVersion string `json:"api_version"`
	Status     string `json:"status"`
	NodeID     string `json:"node_id,omitempty"`
	Relay      string `json:"relay,omitempty"`
	Reason     string `json:"reason"`
}

func (s *Server) writeSelectFallback(w http.ResponseWriter, status int, reason string) {
	writeJSON(w, status, selectResponse{APIVersion: version.APIVersion, Status: "fallback", Reason: reason})
}

// handleSelect is the scheduling endpoint consumed by the Rust hook.
// Any semantic problem is answered with a well-formed fallback response so the hook can
// immediately fall back to official scheduling without retrying.
func (s *Server) handleSelect(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxSelectBody)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		s.writeSelectFallback(w, http.StatusBadRequest, "bad_request")
		return
	}
	var req selectRequest
	if err := json.Unmarshal(body, &req); err != nil {
		s.writeSelectFallback(w, http.StatusBadRequest, "bad_request")
		return
	}
	if len(req.RequestID) > 128 {
		s.writeSelectFallback(w, http.StatusBadRequest, "bad_request")
		return
	}
	src, err := netip.ParseAddr(strings.TrimSpace(req.SourceIP))
	if err != nil {
		s.writeSelectFallback(w, http.StatusBadRequest, "invalid_ip")
		return
	}
	tgt, err := netip.ParseAddr(strings.TrimSpace(req.TargetIP))
	if err != nil {
		s.writeSelectFallback(w, http.StatusBadRequest, "invalid_ip")
		return
	}
	out := s.app.SelectForIPs(src.Unmap(), tgt.Unmap(), req.RequestID)
	if out.Status != "ok" || out.Relay == "" {
		reason := out.Reason
		if reason == "" {
			reason = "no_available_node"
		}
		s.writeSelectFallback(w, http.StatusOK, reason)
		return
	}
	writeJSON(w, http.StatusOK, selectResponse{
		APIVersion: version.APIVersion, Status: "ok",
		NodeID: out.NodeID, Relay: out.Relay, Reason: out.Reason,
	})
}
