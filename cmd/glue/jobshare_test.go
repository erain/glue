// Copyright (c) 2026 Yu YI. Licensed under the MIT License.

package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestJobShareCommands(t *testing.T) {
	clearJobTestEnv(t)
	t.Setenv("GLUE_CONFIG_DIR", filepath.Join(t.TempDir(), "glue"))

	var gotMethod, gotPath, gotAuth string
	var gotBody map[string]any
	exp := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath, gotAuth = r.Method, r.URL.Path, r.Header.Get("Authorization")
		gotBody = nil
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/jobs/job-abc123/shares":
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":         "shr-001",
				"job_id":     "job-abc123",
				"role":       gotBody["role"],
				"label":      gotBody["label"],
				"app_only":   gotBody["app_only"],
				"created_by": "alice",
				"created_at": time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC),
				"expires_at": exp,
				"token":      "share_tok123",
				"url":        "https://glue.example.com/s/share_tok123",
			})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/jobs/job-abc123/shares":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"shares": []map[string]any{
					{"id": "shr-001", "job_id": "job-abc123", "role": "participant", "label": "design", "app_only": true, "expires_at": exp},
					{"id": "shr-002", "job_id": "job-abc123", "role": "viewer", "label": "old", "revoked_at": exp},
				},
			})
		case r.Method == http.MethodDelete && r.URL.Path == "/v1/jobs/job-abc123/shares/shr-001":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "shr-001", "job_id": "job-abc123", "revoked": true})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(ts.Close)

	run := func(args ...string) (string, error) {
		var out, errBuf bytes.Buffer
		err := jobCommand(t.Context(), append([]string{"--server", ts.URL, "--token", "pat-1"}, args...), strings.NewReader(""), &out, &errBuf, ts.Client())
		return out.String(), err
	}

	out, err := run("share", "job-abc123", "--role", "participant", "--app-only", "--label", "design", "--ttl", "24h", "--qr")
	if err != nil {
		t.Fatalf("share failed: %v", err)
	}
	if gotMethod != http.MethodPost || gotPath != "/v1/jobs/job-abc123/shares" || gotAuth != "Bearer pat-1" {
		t.Fatalf("unexpected request: %s %s auth=%q", gotMethod, gotPath, gotAuth)
	}
	if gotBody["role"] != "participant" || gotBody["app_only"] != true || gotBody["label"] != "design" || gotBody["ttl"] != "24h" {
		t.Fatalf("unexpected body: %+v", gotBody)
	}
	if !strings.Contains(out, "shr-001") || !strings.Contains(out, "https://glue.example.com/s/share_tok123") || !strings.Contains(out, "app-only") || !strings.Contains(out, "█") {
		t.Fatalf("unexpected share output:\n%s", out)
	}

	jsonOut, err := run("share", "job-abc123", "--role", "viewer", "--json")
	if err != nil || !strings.Contains(jsonOut, `"id": "shr-001"`) {
		t.Fatalf("share --json err=%v out=%s", err, jsonOut)
	}

	listOut, err := run("shares", "job-abc123")
	if err != nil {
		t.Fatalf("shares failed: %v", err)
	}
	if !strings.Contains(listOut, "shr-001\tparticipant\tapp-only\tactive") || !strings.Contains(listOut, "shr-002\tviewer\tworkspace\trevoked") {
		t.Fatalf("unexpected shares output:\n%s", listOut)
	}

	if _, err := run("unshare", "job-abc123"); err == nil || !strings.Contains(err.Error(), "usage: glue job unshare") {
		t.Fatalf("expected usage error for missing share-id, got %v", err)
	}
	revOut, err := run("unshare", "job-abc123", "shr-001")
	if err != nil || !strings.Contains(revOut, "revoked share shr-001") || gotMethod != http.MethodDelete {
		t.Fatalf("unshare err=%v out=%q method=%s", err, revOut, gotMethod)
	}
}
