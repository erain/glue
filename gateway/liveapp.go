// Copyright (c) 2026 Yu YI. Licensed under the MIT License.

package gateway

import (
	"database/sql"
	"net/http"
	"net/url"
	"strings"
	"sync"

	"github.com/erain/glue/daemon"
	"github.com/erain/glue/jobs"
)

const liveAppCSP = "default-src 'self' 'unsafe-inline' 'unsafe-eval' data: blob:; frame-ancestors 'self'; base-uri 'self'; form-action 'self'"

func isSameOriginAppMutation(r *http.Request) bool {
	if !strings.HasPrefix(r.URL.Path, "/apps/") {
		return false
	}
	if sfs := strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")); sfs != "" {
		return strings.EqualFold(sfs, "same-origin")
	}
	if orig := strings.TrimSpace(r.Header.Get("Origin")); orig != "" {
		u, err := url.Parse(orig)
		return err == nil && strings.EqualFold(u.Host, r.Host)
	}
	return true
}

func (s *Server) jobWakeLock(id string) *sync.Mutex {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.wakeLocks == nil {
		s.wakeLocks = map[string]*sync.Mutex{}
	}
	m := s.wakeLocks[id]
	if m == nil {
		m = &sync.Mutex{}
		s.wakeLocks[id] = m
	}
	return m
}

func (s *Server) cachedAppInfo(id string) (daemon.AppInfo, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.appCache == nil {
		return daemon.AppInfo{}, false
	}
	info, ok := s.appCache[id]
	return info, ok
}

func (s *Server) setCachedAppInfo(id string, info daemon.AppInfo) {
	s.mu.Lock()
	if s.appCache == nil {
		s.appCache = map[string]daemon.AppInfo{}
	}
	s.appCache[id] = info
	s.mu.Unlock()
}

func (s *Server) touchActivity(id string) {
	s.mu.Lock()
	s.waiting[id] = s.cfg.Now().UTC()
	s.mu.Unlock()
}

type appIsolationWriter struct {
	http.ResponseWriter
	wroteHeader bool
}

func (w *appIsolationWriter) applySecurityHeaders() {
	h := w.Header()
	h.Del("Set-Cookie")
	h.Set("Content-Security-Policy", liveAppCSP)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
}

func (w *appIsolationWriter) WriteHeader(code int) {
	if !w.wroteHeader {
		w.applySecurityHeaders()
		w.wroteHeader = true
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *appIsolationWriter) Write(p []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(p)
}

func (w *appIsolationWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (s *Server) handleJobAppInfo(w http.ResponseWriter, r *http.Request, rec Record, b Backend) {
	ap, ok := b.(AppProxy)
	if !ok || rec.TaskDeleted {
		writeJSON(w, http.StatusOK, daemon.AppInfo{})
		return
	}
	suspended := rec.Status == jobs.Suspended || (isTerminal(rec.Status) && rec.StatusReason == "finished")
	if suspended && r.URL.Query().Get("wake") != "1" {
		if cached, ok := s.cachedAppInfo(rec.ID); ok {
			writeJSON(w, http.StatusOK, cached)
			return
		}
		writeJSON(w, http.StatusOK, daemon.AppInfo{})
		return
	}
	if suspended {
		if err := s.wakeIfSuspended(r.Context(), rec.ID, "app_visit"); err != nil {
			respond(w, 0, nil, err)
			return
		}
	}
	info, err := ap.AppInfo(r.Context(), rec.BackendRef)
	if err != nil {
		if cached, ok := s.cachedAppInfo(rec.ID); ok {
			writeJSON(w, http.StatusOK, cached)
			return
		}
		writeJSON(w, http.StatusOK, daemon.AppInfo{})
		return
	}
	s.setCachedAppInfo(rec.ID, info)
	writeJSON(w, http.StatusOK, info)
}

func (s *Server) handleLiveApp(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.authorize(w, r)
	if !ok {
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/apps/")
	if rest == "" {
		writeErr(w, http.StatusNotFound, "not_found", "app not found")
		return
	}
	id, subpath, hasSlash := strings.Cut(rest, "/")
	if id == "" {
		writeErr(w, http.StatusNotFound, "not_found", "app not found")
		return
	}
	if sess.IsGuest() && sess.ScopedJobID != id {
		writeErr(w, http.StatusForbidden, "forbidden", "share session is scoped to another job")
		return
	}
	if !hasSlash {
		target := "/apps/" + id + "/"
		if r.URL.RawQuery != "" {
			target += "?" + r.URL.RawQuery
		}
		http.Redirect(w, r, target, http.StatusMovedPermanently)
		return
	}
	// Read-only viewer guests may not mutate KV or dynamic app state.
	if sess.IsGuest() && sess.Role == ShareRoleViewer && r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodOptions {
		writeErr(w, http.StatusForbidden, "forbidden", "viewer role is read-only")
		return
	}
	rec, err := s.reg.GetJob(r.Context(), id)
	if !sess.IsGuest() && err == nil && rec.Owner != "" && rec.Owner != sess.Login {
		err = sql.ErrNoRows
	}
	if err != nil {
		respond(w, 0, nil, err)
		return
	}
	if rec.TaskDeleted {
		writeErr(w, http.StatusGone, "task_deleted", "sandbox task has been deleted")
		return
	}
	b := s.backends[rec.Backend]
	ap, ok := b.(AppProxy)
	if !ok {
		writeErr(w, http.StatusNotFound, "not_found", "backend does not support live apps")
		return
	}
	if err := s.wakeIfSuspended(r.Context(), id, "app_visit"); err != nil {
		respond(w, 0, nil, err)
		return
	}
	s.touchActivity(id)

	info, err := ap.AppInfo(r.Context(), rec.BackendRef)
	if err != nil || !info.Available {
		writeErr(w, http.StatusNotFound, "not_found", "no live app found in workspace (.glue/app/)")
		return
	}
	s.setCachedAppInfo(id, info)

	// Strip visitor credentials on the cloned request before delegating to backend.
	cleanReq := r.Clone(r.Context())
	cleanReq.Header = r.Header.Clone()
	cleanReq.Header.Del("Cookie")
	cleanReq.Header.Del("Authorization")
	cleanReq.Header.Del("Cf-Access-Jwt-Assertion")
	cleanReq.Header.Del("X-Glue-CSRF")

	isoW := &appIsolationWriter{ResponseWriter: w}
	port := 0
	if info.Mode == "port" && info.Port > 0 {
		port = info.Port
	}
	ap.ProxyApp(r.Context(), rec.BackendRef, port, "/"+subpath, isoW, cleanReq)
}
