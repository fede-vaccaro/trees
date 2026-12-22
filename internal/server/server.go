// Package server exposes trees's local HTTP API, SSE stream, assets and
// embedded UI.
package server

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"trees/internal/session"
	"trees/internal/store"
	webui "trees/web"
)

const cookieName = "trees_token"

// Server is the local HTTP server.
type Server struct {
	mgr        *session.Manager
	store      *store.Store
	hub        *EventHub
	token      string
	currentID  string
	mux        *http.ServeMux
	httpServer *http.Server
	listener   net.Listener
	static     http.Handler
	indexHTML  []byte
}

// Options configures a Server.
type Options struct {
	Manager        *session.Manager
	Store          *store.Store
	Hub            *EventHub
	Token          string
	CurrentSession string
}

// New creates a server.
func New(opts Options) (*Server, error) {
	if opts.Manager == nil || opts.Store == nil {
		return nil, errors.New("server: manager and store are required")
	}
	if opts.Hub == nil {
		opts.Hub = NewEventHub()
	}
	dist, err := fs.Sub(webui.FS, "dist")
	if err != nil {
		return nil, err
	}
	index, err := fs.ReadFile(dist, "index.html")
	if err != nil {
		return nil, fmt.Errorf("embedded index.html: %w", err)
	}
	s := &Server{
		mgr:       opts.Manager,
		store:     opts.Store,
		hub:       opts.Hub,
		token:     opts.Token,
		currentID: opts.CurrentSession,
		mux:       http.NewServeMux(),
		indexHTML: index,
	}
	s.static = http.StripPrefix("/static/", http.FileServer(http.FS(dist)))
	s.routes()
	return s, nil
}

// Hub returns the server's event hub.
func (s *Server) Hub() *EventHub { return s.hub }

// Handler returns the HTTP handler (useful in tests).
func (s *Server) Handler() http.Handler { return s.mux }

// Listen binds a loopback listener on a random port and starts serving.
func (s *Server) Listen() (string, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	s.listener = ln
	s.httpServer = &http.Server{
		Handler:           s.mux,
		ReadHeaderTimeout: 10 * time.Second,
	}
	go s.httpServer.Serve(ln)
	return "http://" + ln.Addr().String() + "/", nil
}

// Serve starts serving on an explicit listener (for tests).
func (s *Server) Serve(ln net.Listener) {
	s.listener = ln
	s.httpServer = &http.Server{Handler: s.mux, ReadHeaderTimeout: 10 * time.Second}
	go s.httpServer.Serve(ln)
}

// URL returns the base URL after Listen.
func (s *Server) URL() string {
	if s.listener == nil {
		return ""
	}
	return "http://" + s.listener.Addr().String()
}

// Close shuts down the HTTP server.
func (s *Server) Close(ctx context.Context) error {
	if s.httpServer == nil {
		return nil
	}
	return s.httpServer.Shutdown(ctx)
}

func (s *Server) routes() {
	s.mux.HandleFunc("/", s.handleIndex)
	s.mux.Handle("/static/", s.static)
	s.mux.HandleFunc("/api/session", s.handleCurrentSession)
	s.mux.HandleFunc("/api/sessions", s.handleSessions)
	s.mux.HandleFunc("/api/sessions/", s.handleSessionSub)
	s.mux.HandleFunc("/api/threads/", s.handleThreadSub)
	s.mux.HandleFunc("/api/queue-items/", s.handleQueueItemSub)
	s.mux.HandleFunc("/api/events", s.handleEvents)
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     cookieName,
		Value:    s.token,
		Path:     "/",
		SameSite: http.SameSiteStrictMode,
		HttpOnly: true,
	})
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(s.indexHTML)
}

func (s *Server) authorized(r *http.Request) bool {
	c, err := r.Cookie(cookieName)
	if err != nil {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(c.Value), []byte(s.token)) == 1
}

func (s *Server) requireToken(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.authorized(r) {
			writeError(w, http.StatusUnauthorized, "missing or invalid token")
			return
		}
		next(w, r)
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func statusForErr(err error) int {
	switch {
	case errors.Is(err, store.ErrNotFound):
		return http.StatusNotFound
	case errors.Is(err, session.ErrBusy):
		return http.StatusConflict
	case errors.Is(err, session.ErrEmptyComment), errors.Is(err, session.ErrInvalidSelection), errors.Is(err, session.ErrInvalidModel):
		return http.StatusBadRequest
	case errors.Is(err, session.ErrNeedsPermission), errors.Is(err, session.ErrArchived):
		return http.StatusConflict
	case errors.Is(err, session.ErrAgentUnavailable):
		return http.StatusServiceUnavailable
	default:
		return http.StatusInternalServerError
	}
}

func decodeBody(r *http.Request, v any) error {
	if r.Body == nil {
		return errors.New("empty body")
	}
	defer r.Body.Close()
	dec := json.NewDecoder(io.LimitReader(r.Body, 4<<20))
	return dec.Decode(v)
}

func (s *Server) activeSession() (*store.Session, error) {
	initial, err := s.store.GetSession(s.currentID)
	if err != nil {
		return nil, err
	}
	active, err := s.store.GetActiveSessionByDocument(initial.DocumentPath)
	if errors.Is(err, store.ErrNotFound) {
		return initial, nil
	}
	return active, err
}

func (s *Server) handleCurrentSession(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	sess, err := s.activeSession()
	if err != nil {
		writeError(w, statusForErr(err), err.Error())
		return
	}
	refs, _ := s.store.ListRepos(sess.ID)
	writeJSON(w, http.StatusOK, map[string]any{"session": sess, "references": refs})
}

type openSessionReq struct {
	DocumentPath string `json:"documentPath"`
	PrimaryRoot  string `json:"primaryRoot"`
	References   []struct {
		Alias string `json:"alias"`
		Path  string `json:"path"`
	} `json:"references"`
}

func (s *Server) handleSessions(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		list, err := s.store.ListSessions()
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"sessions": list})
	case http.MethodPost:
		if !s.authorized(r) {
			writeError(w, http.StatusUnauthorized, "missing or invalid token")
			return
		}
		var req openSessionReq
		if err := decodeBody(r, &req); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		var refs []store.Repo
		for _, x := range req.References {
			refs = append(refs, store.Repo{Alias: x.Alias, Path: x.Path})
		}
		sess, err := s.mgr.OpenSession(r.Context(), req.DocumentPath, req.PrimaryRoot, refs)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		list, _ := s.store.ListRepos(sess.ID)
		writeJSON(w, http.StatusOK, map[string]any{"session": sess, "references": list})
	default:
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func (s *Server) handleSessionSub(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/sessions/")
	parts := strings.Split(rest, "/")
	if len(parts) == 0 || parts[0] == "" {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	sessionID := parts[0]
	switch {
	case len(parts) == 1 && r.Method == http.MethodGet:
		sess, err := s.store.GetSession(sessionID)
		if err != nil {
			writeError(w, statusForErr(err), err.Error())
			return
		}
		refs, _ := s.store.ListRepos(sessionID)
		writeJSON(w, http.StatusOK, map[string]any{"session": sess, "references": refs})
	case len(parts) == 2 && parts[1] == "history" && r.Method == http.MethodGet:
		list, err := s.mgr.SessionHistory(r.Context(), sessionID)
		if err != nil {
			writeError(w, statusForErr(err), err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"sessions": list})
	case len(parts) == 2 && parts[1] == "clear" && r.Method == http.MethodPost:
		if !s.authorized(r) {
			writeError(w, http.StatusUnauthorized, "missing or invalid token")
			return
		}
		sess, err := s.mgr.ClearSession(r.Context(), sessionID)
		if err != nil {
			writeError(w, statusForErr(err), err.Error())
			return
		}
		refs, _ := s.store.ListRepos(sess.ID)
		writeJSON(w, http.StatusOK, map[string]any{"session": sess, "references": refs})
	case len(parts) == 2 && parts[1] == "activate" && r.Method == http.MethodPost:
		if !s.authorized(r) {
			writeError(w, http.StatusUnauthorized, "missing or invalid token")
			return
		}
		sess, err := s.mgr.ActivateSession(r.Context(), sessionID)
		if err != nil {
			writeError(w, statusForErr(err), err.Error())
			return
		}
		refs, _ := s.store.ListRepos(sess.ID)
		writeJSON(w, http.StatusOK, map[string]any{"session": sess, "references": refs})
	case len(parts) == 2 && parts[1] == "document" && r.Method == http.MethodGet:
		view, err := s.mgr.ViewDocument(r.Context(), sessionID)
		if err != nil {
			writeError(w, statusForErr(err), err.Error())
			return
		}
		writeJSON(w, http.StatusOK, view)
	case len(parts) == 2 && parts[1] == "agent" && r.Method == http.MethodGet:
		view, err := s.mgr.AgentState(r.Context(), sessionID)
		if err != nil {
			writeError(w, statusForErr(err), err.Error())
			return
		}
		writeJSON(w, http.StatusOK, view)
	case len(parts) == 3 && parts[1] == "agent" && parts[2] == "model" && (r.Method == http.MethodPut || r.Method == http.MethodPost):
		if !s.authorized(r) {
			writeError(w, http.StatusUnauthorized, "missing or invalid token")
			return
		}
		var req session.ModelSelection
		if err := decodeBody(r, &req); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		view, err := s.mgr.SelectModel(r.Context(), sessionID, req)
		if err != nil {
			writeError(w, statusForErr(err), err.Error())
			return
		}
		writeJSON(w, http.StatusOK, view)
	case len(parts) == 3 && parts[1] == "agent" && parts[2] == "compact" && r.Method == http.MethodPost:
		if !s.authorized(r) {
			writeError(w, http.StatusUnauthorized, "missing or invalid token")
			return
		}
		view, err := s.mgr.CompactSession(r.Context(), sessionID)
		if err != nil {
			writeError(w, statusForErr(err), err.Error())
			return
		}
		writeJSON(w, http.StatusOK, view)
	case len(parts) == 2 && parts[1] == "threads":
		if r.Method == http.MethodGet {
			threads, err := s.mgr.ListThreads(r.Context(), sessionID)
			if err != nil {
				writeError(w, statusForErr(err), err.Error())
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"threads": threads})
			return
		}
		if r.Method == http.MethodPost {
			if !s.authorized(r) {
				writeError(w, http.StatusUnauthorized, "missing or invalid token")
				return
			}
			var req struct {
				Start   int    `json:"start"`
				End     int    `json:"end"`
				Comment string `json:"comment"`
			}
			if err := decodeBody(r, &req); err != nil {
				writeError(w, http.StatusBadRequest, err.Error())
				return
			}
			th, err := s.mgr.CreateComment(r.Context(), sessionID, session.Selection{Start: req.Start, End: req.End}, req.Comment)
			if err != nil {
				writeError(w, statusForErr(err), err.Error())
				return
			}
			writeJSON(w, http.StatusOK, th)
			return
		}
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
	case len(parts) == 2 && parts[1] == "chat":
		if r.Method == http.MethodGet {
			view, err := s.mgr.ChatThread(r.Context(), sessionID)
			if err != nil {
				writeError(w, statusForErr(err), err.Error())
				return
			}
			writeJSON(w, http.StatusOK, view)
			return
		}
		if r.Method == http.MethodPost {
			if !s.authorized(r) {
				writeError(w, http.StatusUnauthorized, "missing or invalid token")
				return
			}
			var req struct {
				Message string `json:"message"`
			}
			if err := decodeBody(r, &req); err != nil {
				writeError(w, http.StatusBadRequest, err.Error())
				return
			}
			view, err := s.mgr.CreateChatMessage(r.Context(), sessionID, req.Message)
			if err != nil {
				writeError(w, statusForErr(err), err.Error())
				return
			}
			writeJSON(w, http.StatusOK, view)
			return
		}
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
	case len(parts) == 2 && parts[1] == "queue-items" && r.Method == http.MethodGet:
		items, err := s.mgr.QueueItemViews(r.Context(), sessionID)
		if err != nil {
			writeError(w, statusForErr(err), err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"queueItems": items})
	case len(parts) == 2 && parts[1] == "drafts":
		switch r.Method {
		case http.MethodGet:
			drafts, err := s.mgr.ListCommentDrafts(r.Context(), sessionID)
			if err != nil {
				writeError(w, statusForErr(err), err.Error())
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"drafts": drafts})
		case http.MethodPut:
			if !s.authorized(r) {
				writeError(w, http.StatusUnauthorized, "missing or invalid token")
				return
			}
			var req struct {
				Start int    `json:"start"`
				End   int    `json:"end"`
				Text  string `json:"text"`
			}
			if err := decodeBody(r, &req); err != nil {
				writeError(w, http.StatusBadRequest, err.Error())
				return
			}
			if err := s.mgr.SaveCommentDraft(r.Context(), sessionID, session.Selection{Start: req.Start, End: req.End}, req.Text); err != nil {
				writeError(w, statusForErr(err), err.Error())
				return
			}
			drafts, err := s.mgr.ListCommentDrafts(r.Context(), sessionID)
			if err != nil {
				writeError(w, statusForErr(err), err.Error())
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"drafts": drafts})
		case http.MethodDelete:
			if !s.authorized(r) {
				writeError(w, http.StatusUnauthorized, "missing or invalid token")
				return
			}
			start, err := strconv.Atoi(r.URL.Query().Get("start"))
			if err != nil {
				writeError(w, http.StatusBadRequest, "invalid start")
				return
			}
			end, err := strconv.Atoi(r.URL.Query().Get("end"))
			if err != nil {
				writeError(w, http.StatusBadRequest, "invalid end")
				return
			}
			if err := s.mgr.DeleteCommentDraft(r.Context(), sessionID, session.Selection{Start: start, End: end}); err != nil {
				writeError(w, statusForErr(err), err.Error())
				return
			}
			drafts, err := s.mgr.ListCommentDrafts(r.Context(), sessionID)
			if err != nil {
				writeError(w, statusForErr(err), err.Error())
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"drafts": drafts})
		default:
			writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		}
	case len(parts) == 2 && parts[1] == "repos" && (r.Method == http.MethodPut || r.Method == http.MethodPatch || r.Method == http.MethodPost):
		if !s.authorized(r) {
			writeError(w, http.StatusUnauthorized, "missing or invalid token")
			return
		}
		var req struct {
			References []struct {
				Alias string `json:"alias"`
				Path  string `json:"path"`
			} `json:"references"`
		}
		if err := decodeBody(r, &req); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		refs := make([]store.Repo, 0, len(req.References))
		for _, x := range req.References {
			refs = append(refs, store.Repo{Alias: x.Alias, Path: x.Path})
		}
		if err := s.mgr.SetRepos(r.Context(), sessionID, refs); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		list, _ := s.store.ListRepos(sessionID)
		writeJSON(w, http.StatusOK, map[string]any{"references": list})
	case len(parts) == 2 && parts[1] == "revisions" && r.Method == http.MethodGet:
		revs, err := s.mgr.ListRevisions(r.Context(), sessionID)
		if err != nil {
			writeError(w, statusForErr(err), err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"revisions": revs})
	case len(parts) >= 3 && parts[1] == "revisions":
		revID := parts[2]
		if len(parts) == 3 && r.Method == http.MethodGet {
			detail, err := s.mgr.RevisionDetail(r.Context(), sessionID, revID)
			if err != nil {
				writeError(w, statusForErr(err), err.Error())
				return
			}
			writeJSON(w, http.StatusOK, detail)
			return
		}
		if len(parts) == 4 && parts[3] == "restore" && r.Method == http.MethodPost {
			if !s.authorized(r) {
				writeError(w, http.StatusUnauthorized, "missing or invalid token")
				return
			}
			rev, err := s.mgr.RestoreRevision(r.Context(), sessionID, revID)
			if err != nil {
				writeError(w, statusForErr(err), err.Error())
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"revision": rev})
			return
		}
		writeError(w, http.StatusNotFound, "not found")
	case len(parts) == 2 && parts[1] == "asset" && r.Method == http.MethodGet:
		raw := r.URL.Query().Get("path")
		abs, err := s.mgr.ResolveAsset(r.Context(), sessionID, raw)
		if err != nil {
			status := http.StatusForbidden
			if os.IsNotExist(err) {
				status = http.StatusNotFound
			}
			writeError(w, status, err.Error())
			return
		}
		f, err := os.Open(abs)
		if err != nil {
			writeError(w, http.StatusNotFound, err.Error())
			return
		}
		defer f.Close()
		st, err := f.Stat()
		if err != nil {
			writeError(w, http.StatusNotFound, err.Error())
			return
		}
		if ct := mimeFor(abs); ct != "" {
			w.Header().Set("Content-Type", ct)
		}
		w.Header().Set("X-Content-Type-Options", "nosniff")
		http.ServeContent(w, r, filepath.Base(abs), st.ModTime(), f)
	default:
		writeError(w, http.StatusNotFound, "not found")
	}
}

func mimeFor(path string) string {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".gif":
		return "image/gif"
	case ".webp":
		return "image/webp"
	case ".svg":
		return "image/svg+xml"
	case ".css":
		return "text/css; charset=utf-8"
	case ".js":
		return "text/javascript; charset=utf-8"
	case ".json":
		return "application/json; charset=utf-8"
	case ".md", ".txt":
		return "text/plain; charset=utf-8"
	case ".pdf":
		return "application/pdf"
	}
	return ""
}

func (s *Server) handleThreadSub(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/threads/")
	parts := strings.Split(rest, "/")
	if len(parts) == 0 || parts[0] == "" {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	threadID := parts[0]
	switch {
	case len(parts) == 1 && r.Method == http.MethodGet:
		tv, err := s.mgr.ThreadView(r.Context(), threadID)
		if err != nil {
			writeError(w, statusForErr(err), err.Error())
			return
		}
		writeJSON(w, http.StatusOK, tv)
	case len(parts) == 1 && r.Method == http.MethodPatch:
		if !s.authorized(r) {
			writeError(w, http.StatusUnauthorized, "missing or invalid token")
			return
		}
		var req struct {
			Status string `json:"status"`
		}
		if err := decodeBody(r, &req); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		tv, err := s.mgr.SetThreadStatus(r.Context(), threadID, req.Status)
		if err != nil {
			writeError(w, statusForErr(err), err.Error())
			return
		}
		writeJSON(w, http.StatusOK, tv)
	case len(parts) == 2 && parts[1] == "replies" && r.Method == http.MethodPost:
		if !s.authorized(r) {
			writeError(w, http.StatusUnauthorized, "missing or invalid token")
			return
		}
		var req struct {
			Comment   string             `json:"comment"`
			Selection *session.Selection `json:"selection,omitempty"`
		}
		if err := decodeBody(r, &req); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		tv, err := s.mgr.Reply(r.Context(), threadID, req.Comment, req.Selection)
		if err != nil {
			writeError(w, statusForErr(err), err.Error())
			return
		}
		writeJSON(w, http.StatusOK, tv)
	case len(parts) == 2 && parts[1] == "anchor" && r.Method == http.MethodPost:
		if !s.authorized(r) {
			writeError(w, http.StatusUnauthorized, "missing or invalid token")
			return
		}
		var req session.Selection
		if err := decodeBody(r, &req); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		tv, err := s.mgr.ReanchorThread(r.Context(), threadID, req)
		if err != nil {
			writeError(w, statusForErr(err), err.Error())
			return
		}
		writeJSON(w, http.StatusOK, tv)
	default:
		writeError(w, http.StatusNotFound, "not found")
	}
}

func (s *Server) handleQueueItemSub(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/queue-items/")
	parts := strings.Split(rest, "/")
	if len(parts) == 0 || parts[0] == "" {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	itemID := parts[0]
	if r.Method == http.MethodPatch && len(parts) == 1 {
		if !s.authorized(r) {
			writeError(w, http.StatusUnauthorized, "missing or invalid token")
			return
		}
		var req struct {
			Comment string `json:"comment"`
		}
		if err := decodeBody(r, &req); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		if err := s.mgr.EditQueueComment(r.Context(), itemID, req.Comment); err != nil {
			writeError(w, statusForErr(err), err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
		return
	}
	if r.Method == http.MethodPost && len(parts) == 2 && parts[1] == "retry" {
		if !s.authorized(r) {
			writeError(w, http.StatusUnauthorized, "missing or invalid token")
			return
		}
		if err := s.mgr.RetryQueueItem(r.Context(), itemID); err != nil {
			writeError(w, statusForErr(err), err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
		return
	}
	if r.Method == http.MethodPost && len(parts) == 2 && parts[1] == "permission" {
		if !s.authorized(r) {
			writeError(w, http.StatusUnauthorized, "missing or invalid token")
			return
		}
		var req struct {
			Allow bool `json:"allow"`
		}
		if err := decodeBody(r, &req); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		if err := s.mgr.RespondPermission(r.Context(), itemID, req.Allow); err != nil {
			writeError(w, statusForErr(err), err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
		return
	}
	writeError(w, http.StatusNotFound, "not found")
}

func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if !s.authorized(r) {
		writeError(w, http.StatusUnauthorized, "missing or invalid token")
		return
	}
	fl, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}
	ch, cancel := s.hub.Subscribe()
	defer cancel()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	_, _ = io.WriteString(w, "data: {\"type\":\"hello\"}\n\n")
	fl.Flush()
	keepalive := time.NewTicker(25 * time.Second)
	defer keepalive.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case msg := <-ch:
			if _, err := fmt.Fprintf(w, "data: %s\n\n", msg); err != nil {
				return
			}
			fl.Flush()
		case <-keepalive.C:
			if _, err := io.WriteString(w, ": keepalive\n\n"); err != nil {
				return
			}
			fl.Flush()
		}
	}
}
