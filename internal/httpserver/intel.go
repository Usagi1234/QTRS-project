package httpserver

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"qtrs/internal/intel"
)

func (s *Server) handleIntelReports(w http.ResponseWriter, r *http.Request) {
	if s.auth == nil || s.intel == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "misconfigured", "intel ingest is not configured", nil)
		return
	}
	identity, ok := s.auth.AuthenticateBearer(r.Header.Get("Authorization"))
	if !ok {
		writeAPIError(w, http.StatusUnauthorized, "unauthorized", "missing or invalid credentials", nil)
		return
	}
	if !intel.CanIngestReports(identity.Role) {
		writeAPIError(w, http.StatusForbidden, "forbidden", "insufficient authority to ingest reports", nil)
		return
	}
	ct := r.Header.Get("Content-Type")
	if !isJSONContentType(ct) {
		writeAPIError(w, http.StatusUnsupportedMediaType, "unsupported_media_type", "Content-Type must be application/json", nil)
		return
	}
	maxBody := s.maxBodyBytes
	if maxBody <= 0 {
		maxBody = intel.MaxBodyBytesDefault
	}
	if r.ContentLength > maxBody {
		writeAPIError(w, http.StatusRequestEntityTooLarge, "payload_too_large", "request body exceeds limit", nil)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, "malformed_json", "unable to read body", nil)
		return
	}
	if int64(len(body)) > maxBody {
		writeAPIError(w, http.StatusRequestEntityTooLarge, "payload_too_large", "request body exceeds limit", nil)
		return
	}

	result, err := s.intel.IngestAuthenticatedReport(r.Context(), identity, "application/json", body)
	if err != nil {
		var ce *intel.ContentionError
		if errors.As(err, &ce) {
			writeAPIError(w, http.StatusServiceUnavailable, ce.Code, ce.Message, nil)
			return
		}
		var ve *intel.ValidationError
		if errors.As(err, &ve) {
			status := http.StatusUnprocessableEntity
			switch ve.Code {
			case "malformed_json":
				status = http.StatusBadRequest
			case "report_id_conflict":
				status = http.StatusConflict
			case "forbidden", "unauthorized_verification":
				status = http.StatusForbidden
			}
			if result != nil && result.Quarantined {
				writeJSON(w, status, map[string]any{
					"status":        "quarantined",
					"raw_report_id": result.RawReportID,
					"error": map[string]any{
						"code":    ve.Code,
						"message": ve.Message,
						"details": ve.Details,
					},
				})
				return
			}
			writeAPIError(w, status, ve.Code, ve.Message, ve.Details)
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "internal_error", "database or internal failure", nil)
		return
	}
	status := http.StatusCreated
	if result.Idempotent {
		status = http.StatusOK
	}
	writeJSON(w, status, result)
}

func (s *Server) handleIntelRevision(w http.ResponseWriter, r *http.Request) {
	if s.auth == nil || s.intel == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "misconfigured", "intel ingest is not configured", nil)
		return
	}
	identity, ok := s.auth.AuthenticateBearer(r.Header.Get("Authorization"))
	if !ok {
		writeAPIError(w, http.StatusUnauthorized, "unauthorized", "missing or invalid credentials", nil)
		return
	}
	if !intel.CanReview(identity.Role) {
		writeAPIError(w, http.StatusForbidden, "forbidden", "reviewer role required", nil)
		return
	}
	eventID := r.PathValue("event_id")
	if eventID == "" {
		writeAPIError(w, http.StatusBadRequest, "missing_event_id", "event_id required", nil)
		return
	}
	ct := r.Header.Get("Content-Type")
	if !isJSONContentType(ct) {
		writeAPIError(w, http.StatusUnsupportedMediaType, "unsupported_media_type", "Content-Type must be application/json", nil)
		return
	}
	maxBody := s.maxBodyBytes
	if maxBody <= 0 {
		maxBody = intel.MaxBodyBytesDefault
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
	if err != nil || int64(len(body)) > maxBody {
		if int64(len(body)) > maxBody {
			writeAPIError(w, http.StatusRequestEntityTooLarge, "payload_too_large", "request body exceeds limit", nil)
			return
		}
		writeAPIError(w, http.StatusBadRequest, "malformed_json", "unable to read body", nil)
		return
	}
	var req intel.RevisionRequest
	if err := json.Unmarshal(body, &req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "malformed_json", "request body is not valid JSON", nil)
		return
	}
	result, err := s.intel.ApplyReviewerRevision(r.Context(), identity, eventID, req)
	if err != nil {
		var ce *intel.ContentionError
		if errors.As(err, &ce) {
			writeAPIError(w, http.StatusServiceUnavailable, ce.Code, ce.Message, nil)
			return
		}
		var ve *intel.ValidationError
		if errors.As(err, &ve) {
			status := http.StatusUnprocessableEntity
			switch ve.Code {
			case "forbidden":
				status = http.StatusForbidden
			case "not_found":
				status = http.StatusNotFound
			case "malformed_json":
				status = http.StatusBadRequest
			}
			writeAPIError(w, status, ve.Code, ve.Message, ve.Details)
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "internal_error", "database or internal failure", nil)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func isJSONContentType(ct string) bool {
	ct = strings.TrimSpace(strings.ToLower(ct))
	if ct == "" {
		return false
	}
	media, _, _ := strings.Cut(ct, ";")
	media = strings.TrimSpace(media)
	return media == "application/json"
}

func writeAPIError(w http.ResponseWriter, status int, code, message string, details any) {
	writeJSON(w, status, intel.APIError{
		Error: intel.APIErrorBody{Code: code, Message: message, Details: details},
	})
}
