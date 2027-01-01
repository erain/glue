// Copyright (c) 2026 Yu YI. Licensed under the MIT License.

package daemon

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/erain/glue/jobs"
)

const (
	appMaxKVBytes      = 1 << 20 // 1 MiB max KV store size
	appReservedTaskPrt = 8080    // glue serve daemon port; never proxy back to self
)

// AppInfo describes a Live Sandbox App discovered under a job workspace's .glue/app/.
type AppInfo struct {
	Available bool   `json:"available"`
	Title     string `json:"title,omitempty"`
	Mode      string `json:"mode,omitempty"` // "static" or "port"
	Port      int    `json:"port,omitempty"`
	Entry     string `json:"entry,omitempty"`
}

type appManifest struct {
	Port  int    `json:"port"`
	Title string `json:"title"`
	Entry string `json:"entry"`
}

var htmlTitleRe = regexp.MustCompile(`(?is)<title[^>]*>\s*([^<]{1,120}?)\s*</title>`)

func jobAppDir(job jobs.Job) string {
	ws := cmp.Or(strings.TrimSpace(job.Workspace), strings.TrimSpace(job.Spec.Repo.Path))
	if ws == "" {
		return ""
	}
	return filepath.Join(ws, ".glue", "app")
}

// InspectJobApp checks <workspace>/.glue/app/ for app.json or index.html.
func InspectJobApp(job jobs.Job) AppInfo {
	appDir := jobAppDir(job)
	if appDir == "" {
		return AppInfo{}
	}
	var cfg appManifest
	for _, candidate := range []string{filepath.Join(appDir, "app.json"), filepath.Join(filepath.Dir(appDir), "app.json")} {
		if data, err := os.ReadFile(candidate); err == nil && len(data) <= 64<<10 {
			if json.Unmarshal(data, &cfg) == nil {
				break
			}
		}
	}
	entry := cmp.Or(strings.TrimSpace(cfg.Entry), "/")
	if !strings.HasPrefix(entry, "/") {
		entry = "/" + entry
	}
	title := strings.TrimSpace(cfg.Title)
	if cfg.Port > 0 && cfg.Port <= 65535 && cfg.Port != appReservedTaskPrt {
		return AppInfo{
			Available: true,
			Title:     cmp.Or(title, "Live App"),
			Mode:      "port",
			Port:      cfg.Port,
			Entry:     entry,
		}
	}
	indexPath := filepath.Join(appDir, "index.html")
	st, err := os.Stat(indexPath)
	if err != nil || st.IsDir() {
		return AppInfo{}
	}
	if title == "" {
		if raw, err := os.ReadFile(indexPath); err == nil {
			if m := htmlTitleRe.FindSubmatch(raw[:min(len(raw), 16<<10)]); len(m) == 2 {
				title = strings.TrimSpace(string(m[1]))
			}
		}
	}
	return AppInfo{
		Available: true,
		Title:     cmp.Or(title, "Live App"),
		Mode:      "static",
		Entry:     "/",
	}
}

func (s *Server) handleJobAppInfo(w http.ResponseWriter, r *http.Request, job jobs.Job) {
	if !jobMethod(w, r, http.MethodGet) {
		return
	}
	writeJSON(w, http.StatusOK, InspectJobApp(job))
}

func (s *Server) handleJobApp(w http.ResponseWriter, r *http.Request, job jobs.Job, relPath string) {
	appDir := jobAppDir(job)
	if appDir == "" {
		writeError(w, http.StatusNotFound, "not_found", "app directory not available", false)
		return
	}
	if strings.Contains(relPath, "..") || strings.ContainsRune(relPath, '\\') || strings.ContainsRune(relPath, 0) {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid app path", false)
		return
	}
	trimmed := strings.TrimPrefix(relPath, "/")
	if trimmed == "kv" || strings.HasPrefix(trimmed, "kv/") {
		s.handleJobAppKV(w, r, appDir, strings.TrimPrefix(trimmed, "kv"))
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed", false)
		return
	}
	root, err := os.OpenRoot(appDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			writeError(w, http.StatusNotFound, "not_found", "live app not found", false)
			return
		}
		writeError(w, http.StatusInternalServerError, "internal", err.Error(), false)
		return
	}
	defer root.Close()

	clean := strings.TrimPrefix(path.Clean("/"+trimmed), "/")
	if clean == "" || clean == "." {
		clean = "index.html"
	}
	// Do not serve internal app.json or data.json directly as static files unless explicitly requested via /kv.
	if clean == "data.json" {
		writeError(w, http.StatusNotFound, "not_found", "file not found", false)
		return
	}
	if fi, err := root.Stat(clean); err != nil {
		writeError(w, http.StatusNotFound, "not_found", "file not found", false)
		return
	} else if fi.IsDir() {
		clean = path.Join(clean, "index.html")
		if _, err := root.Stat(clean); err != nil {
			writeError(w, http.StatusNotFound, "not_found", "file not found", false)
			return
		}
	}
	http.ServeFileFS(w, r, root.FS(), clean)
}

func (s *Server) handleJobAppKV(w http.ResponseWriter, r *http.Request, appDir, sub string) {
	key := strings.Trim(sub, "/")
	if strings.Contains(key, "/") {
		writeError(w, http.StatusBadRequest, "invalid_request", "kv key must not contain '/'", false)
		return
	}
	if fi, err := os.Stat(appDir); err != nil || !fi.IsDir() {
		writeError(w, http.StatusNotFound, "not_found", "live app directory not found", false)
		return
	}
	dataPath := filepath.Join(appDir, "data.json")
	s.appKVMu.Lock()
	defer s.appKVMu.Unlock()

	load := func() (map[string]any, error) {
		m := map[string]any{}
		raw, err := os.ReadFile(dataPath)
		if errors.Is(err, os.ErrNotExist) || len(strings.TrimSpace(string(raw))) == 0 {
			return m, nil
		}
		if err != nil {
			return nil, err
		}
		if err := json.Unmarshal(raw, &m); err != nil {
			return nil, fmt.Errorf("corrupt app data.json: %w", err)
		}
		return m, nil
	}
	save := func(m map[string]any) error {
		raw, err := json.MarshalIndent(m, "", "  ")
		if err != nil {
			return err
		}
		if len(raw) > appMaxKVBytes {
			return fmt.Errorf("%w: app kv exceeds %d bytes", jobs.ErrInvalid, appMaxKVBytes)
		}
		tmp := dataPath + ".tmp"
		if err := os.WriteFile(tmp, append(raw, '\n'), 0o600); err != nil {
			return err
		}
		return os.Rename(tmp, dataPath)
	}

	if key == "" {
		switch r.Method {
		case http.MethodGet:
			m, err := load()
			if err != nil {
				writeError(w, http.StatusInternalServerError, "internal", err.Error(), false)
				return
			}
			writeJSON(w, http.StatusOK, m)
		case http.MethodPut, http.MethodPost:
			var incoming map[string]any
			raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, appMaxKVBytes))
			if err != nil || json.Unmarshal(raw, &incoming) != nil || incoming == nil {
				writeError(w, http.StatusBadRequest, "invalid_request", "body must be a JSON object", false)
				return
			}
			next := incoming
			if r.Method == http.MethodPost {
				cur, err := load()
				if err != nil {
					writeError(w, http.StatusInternalServerError, "internal", err.Error(), false)
					return
				}
				for k, v := range incoming {
					cur[k] = v
				}
				next = cur
			}
			if err := save(next); err != nil {
				jobError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, next)
		default:
			writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed", false)
		}
		return
	}

	m, err := load()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", err.Error(), false)
		return
	}
	switch r.Method {
	case http.MethodGet:
		v, ok := m[key]
		if !ok {
			writeError(w, http.StatusNotFound, "not_found", "key not found", false)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"key": key, "value": v})
	case http.MethodPut, http.MethodPost:
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, appMaxKVBytes))
		var val any
		if err != nil || json.Unmarshal(raw, &val) != nil {
			writeError(w, http.StatusBadRequest, "invalid_request", "body must be valid JSON", false)
			return
		}
		m[key] = val
		if err := save(m); err != nil {
			jobError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"key": key, "value": val})
	case http.MethodDelete:
		delete(m, key)
		if err := save(m); err != nil {
			jobError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"key": key, "deleted": true})
	default:
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed", false)
	}
}
