// Copyright (c) 2026 Yu YI. Licensed under the MIT License.

package axbackend

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/erain/glue/daemon"
)

// AppInfo queries the job sandbox's glue serve daemon for Live App metadata.
func (b *Backend) AppInfo(ctx context.Context, id string) (daemon.AppInfo, error) {
	code, body, err := b.Do(ctx, http.MethodGet, id+"/app-info", nil)
	if err != nil {
		return daemon.AppInfo{}, err
	}
	if code != http.StatusOK {
		return daemon.AppInfo{}, fmt.Errorf("axbackend: app-info %s: HTTP %d", id, code)
	}
	var info daemon.AppInfo
	if err := json.Unmarshal(body, &info); err != nil {
		return daemon.AppInfo{}, err
	}
	return info, nil
}

// ProxyApp forwards an HTTP request over atenet-router to either a declared sandbox
// port (port > 0) or glue serve's /v1/jobs/{id}/app/* static/KV handler (port == 0).
// Visitor credentials and sandbox Set-Cookie headers are always stripped.
func (b *Backend) ProxyApp(ctx context.Context, id string, port int, subpath string, w http.ResponseWriter, r *http.Request) {
	if !strings.HasPrefix(subpath, "/") {
		subpath = "/" + subpath
	}
	var targetURL string
	if port > 0 {
		targetURL = fmt.Sprintf("http://%s:%d%s", TaskName(id), port, subpath)
	} else {
		targetURL = fmt.Sprintf("http://%s:%d/v1/jobs/%s/app%s", TaskName(id), DefaultTaskPort, url.PathEscape(id), subpath)
	}
	if r.URL.RawQuery != "" {
		targetURL += "?" + r.URL.RawQuery
	}
	req, err := http.NewRequestWithContext(ctx, r.Method, targetURL, r.Body)
	if err != nil {
		http.Error(w, "invalid app request", http.StatusBadRequest)
		return
	}
	for k, vals := range r.Header {
		switch strings.ToLower(k) {
		case "cookie", "authorization", "cf-access-jwt-assertion", "x-glue-csrf", "connection", "keep-alive", "proxy-authenticate", "proxy-authorization", "te", "trailers", "transfer-encoding", "upgrade", "host":
			continue
		default:
			for _, v := range vals {
				req.Header.Add(k, v)
			}
		}
	}
	if port == 0 {
		req.Header.Set("Authorization", "Bearer "+b.taskToken(id))
	}
	resp, err := b.conn.RouterHTTP.Do(req)
	if err != nil {
		http.Error(w, "live app unavailable: "+err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	for k, vals := range resp.Header {
		switch strings.ToLower(k) {
		case "set-cookie", "content-security-policy", "x-frame-options", "strict-transport-security", "connection", "keep-alive", "transfer-encoding":
			continue
		default:
			for _, v := range vals {
				w.Header().Add(k, v)
			}
		}
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}
