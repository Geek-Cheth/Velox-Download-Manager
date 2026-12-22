package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"dlm/internal/engine"
	"dlm/internal/ui"
)

// Server exposes the REST API, WebSocket stream, and embedded Web Dashboard.
type Server struct {
	manager *engine.Manager
	wsHub   *WSHub
	handler http.Handler
}

// NewServer creates a configured HTTP handler for the daemon.
func NewServer(m *engine.Manager, token string) (*Server, error) {
	if token == "" {
		return nil, errors.New("API token is required")
	}
	uiHandler, err := ui.Handler()
	if err != nil {
		return nil, err
	}

	s := &Server{
		manager: m,
		wsHub:   NewWSHub(m),
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/health", s.handleHealth)
	mux.HandleFunc("GET /api/downloads", s.handleListDownloads)
	mux.HandleFunc("POST /api/downloads", s.handleAddDownload)
	mux.HandleFunc("POST /api/downloads/clear-completed", s.handleClearCompleted)
	mux.HandleFunc("POST /api/downloads/{id}/action", s.handleTaskAction)
	mux.HandleFunc("PUT /api/downloads/{id}/refresh-url", s.handleRefreshURL)
	mux.HandleFunc("PUT /api/downloads/{id}/connections", s.handleSetConnections)
	mux.HandleFunc("PUT /api/downloads/{id}/speed-limit", s.handleSetSpeedLimit)
	mux.HandleFunc("POST /api/downloads/{id}/await-refresh", s.handleAwaitRefresh)
	mux.HandleFunc("POST /api/await-refresh/cancel", s.handleCancelAwaitRefresh)
	mux.HandleFunc("GET /api/settings", s.handleGetSettings)
	mux.HandleFunc("PUT /api/settings", s.handleUpdateSettings)
	mux.HandleFunc("GET /api/ws", s.wsHub.ServeWS)
	mux.Handle("/", uiHandler)

	s.handler = protectLocalServer(mux, token)
	return s, nil
}

// Handler returns the root handler, including local API authentication.
func (s *Server) Handler() http.Handler {
	return s.handler
}

// Close shuts down the WebSocket hub cleanly.
func (s *Server) Close() {
	if s.wsHub != nil {
		s.wsHub.Close()
	}
}

func writeJSON(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	health := map[string]any{"ok": true, "name": "Velox Download Manager", "version": "1.0.3"}
	// Native startup probes only need the daemon identity, even with a large history.
	if r.URL.Query().Get("probe") != "1" {
		snap := s.manager.Summary()
		health["awaitRefresh"] = snap.AwaitRefresh
		health["settings"] = snap.Settings
		health["activeCount"] = snap.ActiveCount
		health["globalSpeed"] = snap.GlobalSpeed
	}
	writeJSON(w, http.StatusOK, health)
}

func (s *Server) handleListDownloads(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.manager.Snapshot())
}

func (s *Server) handleAddDownload(w http.ResponseWriter, r *http.Request) {
	var req engine.AddDownloadRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON payload")
		return
	}

	task, refreshed, err := s.manager.AddDownloadContext(r.Context(), req)
	if err != nil {
		if errors.Is(err, engine.ErrTaskNotFound) {
			writeError(w, http.StatusNotFound, err.Error())
			return
		}
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	status := http.StatusCreated
	if refreshed {
		status = http.StatusOK
	}
	writeJSON(w, status, map[string]interface{}{
		"task":      task,
		"refreshed": refreshed,
	})
}

func (s *Server) handleClearCompleted(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"removed": s.manager.ClearFinished(),
	})
}

func (s *Server) handleTaskAction(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		writeError(w, http.StatusBadRequest, "missing download id")
		return
	}

	var req struct {
		Action      string `json:"action"`
		DeleteFile  bool   `json:"deleteFile"`
		Connections *int   `json:"connections,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON payload")
		return
	}

	var err error
	switch strings.ToLower(strings.TrimSpace(req.Action)) {
	case "pause":
		err = s.manager.Pause(id)
	case "resume":
		err = s.manager.ResumeWithConnections(id, req.Connections)
	case "cancel":
		err = s.manager.Cancel(id)
	case "retry":
		err = s.manager.RetryWithConnections(id, req.Connections)
	case "delete":
		err = s.manager.Delete(id, req.DeleteFile)
	default:
		writeError(w, http.StatusBadRequest, "unknown action: "+req.Action)
		return
	}

	if err != nil {
		if errors.Is(err, engine.ErrTaskNotFound) {
			writeError(w, http.StatusNotFound, err.Error())
			return
		}
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"ok":     true,
		"action": req.Action,
		"id":     id,
	})
}

func (s *Server) handleRefreshURL(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		writeError(w, http.StatusBadRequest, "missing download id")
		return
	}

	var req engine.RefreshURLRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON payload")
		return
	}

	task, err := s.manager.RefreshURLContext(r.Context(), id, req)
	if err != nil {
		if errors.Is(err, engine.ErrTaskNotFound) {
			writeError(w, http.StatusNotFound, err.Error())
			return
		}
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"ok":   true,
		"task": task,
	})
}

func (s *Server) handleSetConnections(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Connections int `json:"connections"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON payload")
		return
	}
	task, err := s.manager.SetConnections(r.PathValue("id"), req.Connections)
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, engine.ErrTaskNotFound) {
			status = http.StatusNotFound
		}
		writeError(w, status, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "task": task})
}

func (s *Server) handleSetSpeedLimit(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		writeError(w, http.StatusBadRequest, "missing download id")
		return
	}

	var req struct {
		SpeedLimitKBPS int64 `json:"speedLimitKbps"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON payload")
		return
	}

	task, err := s.manager.SetSpeedLimit(id, req.SpeedLimitKBPS)
	if err != nil {
		if errors.Is(err, engine.ErrTaskNotFound) {
			writeError(w, http.StatusNotFound, err.Error())
			return
		}
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"ok":   true,
		"task": task,
	})
}

func (s *Server) handleAwaitRefresh(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		writeError(w, http.StatusBadRequest, "missing download id")
		return
	}

	var req struct {
		Active   bool   `json:"active"`
		OpenPage bool   `json:"openPage"`
		PageURL  string `json:"pageUrl"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON payload")
		return
	}

	state, err := s.manager.SetAwaitRefreshPage(id, req.Active, req.OpenPage, req.PageURL)
	if err != nil {
		if errors.Is(err, engine.ErrTaskNotFound) {
			writeError(w, http.StatusNotFound, err.Error())
			return
		}
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"ok":           true,
		"awaitRefresh": state,
	})
}

func (s *Server) handleCancelAwaitRefresh(w http.ResponseWriter, r *http.Request) {
	state, err := s.manager.SetAwaitRefresh("", false, false)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"ok":           true,
		"awaitRefresh": state,
	})
}

func (s *Server) handleGetSettings(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.manager.GetSettings())
}

func (s *Server) handleUpdateSettings(w http.ResponseWriter, r *http.Request) {
	// Preserve omitted fields while honoring explicit false and zero values.
	req := s.manager.GetSettings()
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON payload")
		return
	}
	updated, err := s.manager.UpdateSettings(req)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, updated)
}
