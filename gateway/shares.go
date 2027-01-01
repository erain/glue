// Copyright (c) 2026 Yu YI. Licensed under the MIT License.

package gateway

import (
	"cmp"
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/erain/glue/jobs"
)

// Scoped share roles enforced across gateway API and browser routes.
const (
	ShareRoleOwner       = "owner"
	ShareRoleViewer      = "viewer"
	ShareRoleParticipant = "participant"
	ShareRoleEditor      = "editor"
)

var validShareRoles = []string{ShareRoleViewer, ShareRoleParticipant, ShareRoleEditor}

// Share describes one scoped zero-account share link for a job.
type Share struct {
	ID        string     `json:"id"`
	JobID     string     `json:"job_id"`
	Role      string     `json:"role"`
	Label     string     `json:"label,omitempty"`
	AppOnly   bool       `json:"app_only"`
	CreatedBy string     `json:"created_by"`
	CreatedAt time.Time  `json:"created_at"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	RevokedAt *time.Time `json:"revoked_at,omitempty"`
	Token     string     `json:"token,omitempty"`
	URL       string     `json:"url,omitempty"`
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func parseOptTime(raw string) *time.Time {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	t, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return nil
	}
	return &t
}

// CreateShare creates a scoped share link for jobID and returns the one-time raw token.
func (r *Registry) CreateShare(ctx context.Context, jobID, createdBy, role, label string, appOnly bool, ttl time.Duration) (Share, error) {
	role = cmp.Or(strings.ToLower(strings.TrimSpace(role)), ShareRoleViewer)
	if !slices.Contains(validShareRoles, role) {
		return Share{}, fmt.Errorf("%w: invalid share role %q (want viewer, participant, or editor)", jobs.ErrInvalid, role)
	}
	if ttl < 0 {
		return Share{}, fmt.Errorf("%w: ttl must not be negative", jobs.ErrInvalid)
	}
	label = strings.TrimSpace(label)
	if len(label) > 120 {
		return Share{}, fmt.Errorf("%w: label exceeds 120 characters", jobs.ErrInvalid)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	var exists int
	if err := r.store.DB.QueryRowContext(ctx, "SELECT 1 FROM jobs WHERE id=?", jobID).Scan(&exists); err != nil {
		return Share{}, err
	}
	now := r.now().UTC()
	raw := "share_" + randHex(24)
	sh := Share{
		ID:        "shr-" + randHex(6),
		JobID:     jobID,
		Role:      role,
		Label:     label,
		AppOnly:   appOnly,
		CreatedBy: createdBy,
		CreatedAt: now,
		Token:     raw,
	}
	var expStr string
	if ttl > 0 {
		exp := now.Add(ttl)
		sh.ExpiresAt = &exp
		expStr = r.fmtTime(exp)
	}
	_, err := r.store.DB.ExecContext(ctx,
		"INSERT INTO shares(id,job_id,role,label,token_hash,app_only,created_by,created_at,expires_at,revoked_at) VALUES(?,?,?,?,?,?,?,?,?,'')",
		sh.ID, sh.JobID, sh.Role, sh.Label, hashToken(raw), boolToInt(sh.AppOnly), sh.CreatedBy, r.fmtTime(sh.CreatedAt), expStr)
	return sh, err
}

// ListShares returns all share records for jobID without exposing raw tokens.
func (r *Registry) ListShares(ctx context.Context, jobID string) ([]Share, error) {
	rows, err := r.store.DB.QueryContext(ctx,
		"SELECT id,job_id,role,label,app_only,created_by,created_at,expires_at,revoked_at FROM shares WHERE job_id=? ORDER BY created_at DESC,id DESC",
		jobID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Share{}
	for rows.Next() {
		var sh Share
		var appOnly int
		var created, expires, revoked string
		if err := rows.Scan(&sh.ID, &sh.JobID, &sh.Role, &sh.Label, &appOnly, &sh.CreatedBy, &created, &expires, &revoked); err != nil {
			return nil, err
		}
		sh.AppOnly = appOnly != 0
		sh.CreatedAt, _ = time.Parse(time.RFC3339Nano, created)
		sh.ExpiresAt = parseOptTime(expires)
		sh.RevokedAt = parseOptTime(revoked)
		out = append(out, sh)
	}
	return out, rows.Err()
}

// RevokeShare marks a share revoked and immediately deletes all active guest sessions minted from it.
func (r *Registry) RevokeShare(ctx context.Context, jobID, shareID string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	var revoked string
	if err := r.store.DB.QueryRowContext(ctx, "SELECT revoked_at FROM shares WHERE id=? AND job_id=?", shareID, jobID).Scan(&revoked); err != nil {
		return err
	}
	if revoked == "" {
		if _, err := r.store.DB.ExecContext(ctx, "UPDATE shares SET revoked_at=? WHERE id=? AND job_id=?", r.fmtTime(r.now().UTC()), shareID, jobID); err != nil {
			return err
		}
	}
	_, err := r.store.DB.ExecContext(ctx, "DELETE FROM sessions WHERE share_id=?", shareID)
	return err
}

func (r *Registry) shareActiveLocked(ctx context.Context, shareID string, now time.Time) bool {
	var jobID, expires, revoked string
	if err := r.store.DB.QueryRowContext(ctx, "SELECT job_id,expires_at,revoked_at FROM shares WHERE id=?", shareID).Scan(&jobID, &expires, &revoked); err != nil {
		return false
	}
	if revoked != "" {
		return false
	}
	if exp := parseOptTime(expires); exp != nil && !now.Before(*exp) {
		return false
	}
	var exists int
	return r.store.DB.QueryRowContext(ctx, "SELECT 1 FROM jobs WHERE id=?", jobID).Scan(&exists) == nil
}

// AuthenticateShare validates a raw share token using SHA-256 constant-time hash lookup.
func (r *Registry) AuthenticateShare(ctx context.Context, rawToken string) (Share, error) {
	rawToken = strings.TrimSpace(rawToken)
	if !strings.HasPrefix(rawToken, "share_") || len(rawToken) < 16 {
		return Share{}, sql.ErrNoRows
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	h := hashToken(rawToken)
	var sh Share
	var storedHash, created, expires, revoked string
	var appOnly int
	if err := r.store.DB.QueryRowContext(ctx,
		"SELECT id,job_id,role,label,token_hash,app_only,created_by,created_at,expires_at,revoked_at FROM shares WHERE token_hash=?",
		h).Scan(&sh.ID, &sh.JobID, &sh.Role, &sh.Label, &storedHash, &appOnly, &sh.CreatedBy, &created, &expires, &revoked); err != nil {
		return Share{}, err
	}
	if subtle.ConstantTimeCompare([]byte(storedHash), []byte(h)) != 1 {
		return Share{}, sql.ErrNoRows
	}
	sh.AppOnly = appOnly != 0
	sh.CreatedAt, _ = time.Parse(time.RFC3339Nano, created)
	sh.ExpiresAt = parseOptTime(expires)
	sh.RevokedAt = parseOptTime(revoked)
	now := r.now().UTC()
	if sh.RevokedAt != nil || (sh.ExpiresAt != nil && !now.Before(*sh.ExpiresAt)) {
		return Share{}, sql.ErrNoRows
	}
	var exists int
	if err := r.store.DB.QueryRowContext(ctx, "SELECT 1 FROM jobs WHERE id=?", sh.JobID).Scan(&exists); err != nil {
		return Share{}, sql.ErrNoRows
	}
	return sh, nil
}

// CreateGuestSession creates a server-side session strictly scoped to sh.
func (r *Registry) CreateGuestSession(ctx context.Context, sh Share, absTTL time.Duration) (Session, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now().UTC()
	exp := now.Add(cmp.Or(absTTL, DefaultSessionAbsoluteTTL))
	if sh.ExpiresAt != nil && sh.ExpiresAt.Before(exp) {
		exp = *sh.ExpiresAt
	}
	s := Session{
		ID:          randHex(32),
		Login:       "share:" + sh.ID,
		CSRFToken:   randHex(32),
		Role:        sh.Role,
		ScopedJobID: sh.JobID,
		ShareID:     sh.ID,
		AppOnly:     sh.AppOnly,
		CreatedAt:   now,
		LastSeenAt:  now,
		ExpiresAt:   exp,
	}
	_, err := r.store.DB.ExecContext(ctx,
		"INSERT INTO sessions(id,login,github_id,csrf_token,role,scoped_job_id,share_id,app_only,created_at,last_seen_at,expires_at) VALUES(?,?,0,?,?,?,?,?,?,?,?)",
		s.ID, s.Login, s.CSRFToken, s.Role, s.ScopedJobID, s.ShareID, boolToInt(s.AppOnly), r.fmtTime(s.CreatedAt), r.fmtTime(s.LastSeenAt), r.fmtTime(s.ExpiresAt))
	return s, err
}

func (s *Server) shareURL(r *http.Request, rawToken string) string {
	path := "/s/" + rawToken
	if s.cfg.PublicURL != "" {
		return s.cfg.PublicURL + path
	}
	if r != nil && r.Host != "" {
		scheme := "http://"
		if s.isHTTPS(r) {
			scheme = "https://"
		}
		return scheme + r.Host + path
	}
	return path
}

func (s *Server) handleShareEntry(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
		return
	}
	if !s.allowAuthRate(r) {
		writeErr(w, http.StatusTooManyRequests, "rate_limited", "too many authentication requests")
		return
	}
	token := strings.TrimPrefix(r.URL.Path, "/s/")
	if token == "" || strings.Contains(token, "/") {
		s.writeShareNotFound(w, r)
		return
	}
	sh, err := s.reg.AuthenticateShare(r.Context(), token)
	if err != nil {
		s.writeShareNotFound(w, r)
		return
	}
	sess, err := s.reg.CreateGuestSession(r.Context(), sh, s.cfg.Auth.SessionAbsoluteTTL)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal_error", err.Error())
		return
	}
	maxAge := max(1, int(sess.ExpiresAt.Sub(s.cfg.Now().UTC()).Seconds()))
	s.setCookie(w, r, "glue_session", sess.ID, maxAge)
	target := "/#/jobs/" + sh.JobID
	if sh.AppOnly {
		target = "/apps/" + sh.JobID + "/"
	}
	http.Redirect(w, r, target, http.StatusFound)
}

func (s *Server) writeShareNotFound(w http.ResponseWriter, r *http.Request) {
	if strings.Contains(r.Header.Get("Accept"), "text/html") {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `<!doctype html><html><head><meta charset="utf-8"><title>Share Link Unavailable — Glue</title><link rel="stylesheet" href="/static/app.css"></head><body><main class="container"><section class="card" data-testid="share-unavailable-view"><h2>Share link unavailable</h2><p class="error-text">This share link is invalid, expired, or has been revoked by the workspace owner.</p></section></main></body></html>`)
		return
	}
	writeErr(w, http.StatusNotFound, "not_found", "share link is invalid, expired, or revoked")
}

func (s *Server) handleCreateShare(w http.ResponseWriter, r *http.Request, sess Session, jobID string) {
	var body struct {
		Role    string `json:"role"`
		Label   string `json:"label"`
		AppOnly bool   `json:"app_only"`
		TTL     string `json:"ttl"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); isTooLarge(w, err) {
		return
	} else if err != nil && !errors.Is(err, io.EOF) {
		writeErr(w, http.StatusBadRequest, "invalid_request", "invalid share request body")
		return
	}
	var ttl time.Duration
	if rawTTL := strings.TrimSpace(body.TTL); rawTTL != "" {
		d, err := time.ParseDuration(rawTTL)
		if err != nil || d <= 0 {
			writeErr(w, http.StatusBadRequest, "invalid_request", "ttl must be a positive duration (e.g. 24h)")
			return
		}
		ttl = d
	}
	sh, err := s.reg.CreateShare(r.Context(), jobID, sess.Login, body.Role, body.Label, body.AppOnly, ttl)
	if err == nil {
		sh.URL = s.shareURL(r, sh.Token)
	}
	respond(w, http.StatusCreated, sh, err)
}

func (s *Server) handleListShares(w http.ResponseWriter, r *http.Request, jobID string) {
	shares, err := s.reg.ListShares(r.Context(), jobID)
	respond(w, http.StatusOK, map[string]any{"shares": shares}, err)
}

func (s *Server) handleRevokeShare(w http.ResponseWriter, r *http.Request, jobID, shareID string) {
	err := s.reg.RevokeShare(r.Context(), jobID, shareID)
	respond(w, http.StatusOK, map[string]any{"id": shareID, "job_id": jobID, "revoked": true}, err)
}

func allowGuestJobAction(sess Session, method, sub string, parts []string, purge bool) bool {
	if !sess.IsGuest() {
		return true
	}
	if sub == "shares" || strings.HasPrefix(sub, "shares/") {
		return false
	}
	if method == http.MethodDelete && sub == "" && purge {
		return false
	}
	if sess.AppOnly {
		switch method + " " + sub {
		case "GET ", "GET app-info":
			return true
		case "GET events", "POST messages", "POST answers":
			return sess.Role == ShareRoleParticipant || sess.Role == ShareRoleEditor
		default:
			return false
		}
	}
	switch method + " " + sub {
	case "GET ", "GET events", "GET permissions", "GET patch", "GET result", "GET app-info":
		return sess.Role == ShareRoleViewer || sess.Role == ShareRoleParticipant || sess.Role == ShareRoleEditor
	case "POST messages", "POST answers":
		return sess.Role == ShareRoleParticipant || sess.Role == ShareRoleEditor
	case "POST start", "POST continue", "POST goal", "POST pr", "DELETE ":
		return sess.Role == ShareRoleEditor
	default:
		if method == http.MethodPost && len(parts) == 4 && parts[1] == "permissions" && parts[3] == "decision" {
			return sess.Role == ShareRoleEditor
		}
		return false
	}
}
