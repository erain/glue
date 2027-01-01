// Copyright (c) 2026 Yu YI. Licensed under the MIT License.

package jobs

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/erain/glue"
)

func TestBuildSpaceContextSkillsMemoryAndCap(t *testing.T) {
	ws := t.TempDir()
	mustWrite := func(rel, content string) {
		t.Helper()
		full := filepath.Join(ws, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite("MEMORY.md", "Shared team rule: prefer table-driven Go tests.")
	mustWrite(".glue/memory.md", "Always run gofmt.")
	mustWrite(".glue/skills/design.md", "Use clean minimalist CSS.")
	mustWrite(".ax/skills/deploy/SKILL.md", "Verify readiness before traffic shift.")
	mustWrite(".glue/skills/huge.md", strings.Repeat("x", maxSkillFileBytes+500))
	mustWrite(".glue/skills/utf8.md", strings.Repeat("你好世界", maxSkillFileBytes/4))

	got := BuildSpaceContext(ws)
	if !utf8.ValidString(got) {
		t.Fatal("BuildSpaceContext produced invalid UTF-8 after truncation")
	}
	for _, want := range []string{
		"## Workspace Memory (MEMORY.md)",
		"prefer table-driven Go tests",
		"## Workspace Memory (.glue/memory.md)",
		"Always run gofmt.",
		"## Workspace Skill (.glue/skills/design.md)",
		"Use clean minimalist CSS.",
		"## Workspace Skill (.ax/skills/deploy/SKILL.md)",
		"Verify readiness before traffic shift.",
		"[truncated]",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("BuildSpaceContext missing %q:\n%s", want, got)
		}
	}
	if BuildSpaceContext(t.TempDir()) != "" {
		t.Fatal("empty workspace should yield empty space context")
	}
}

func TestLoadAXMCPToolsAndUnreachableSkip(t *testing.T) {
	mcpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     any    `json:"id"`
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "initialize":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{
					"protocolVersion": "2025-11-25",
					"capabilities":    map[string]any{"tools": map[string]any{}},
					"serverInfo":      map[string]any{"name": "docs-srv", "version": "1.0"},
				},
			})
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{
					"tools": []map[string]any{{
						"name":        "lookup",
						"description": "Lookup workspace docs",
						"inputSchema": map[string]any{"type": "object", "properties": map[string]any{"q": map[string]any{"type": "string"}}},
					}},
				},
			})
		case "tools/call":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{
					"content": []map[string]any{{"type": "text", "text": "doc-hit-ok"}},
				},
			})
		}
	}))
	t.Cleanup(mcpSrv.Close)

	cfgPath := filepath.Join(t.TempDir(), "mcp.json")
	rawCfg, _ := json.Marshal(map[string]any{
		"mcpServers": map[string]any{
			"docs": map[string]any{"type": "http", "url": mcpSrv.URL},
			"dead": map[string]any{"type": "http", "url": "http://127.0.0.1:1/unreachable"},
		},
	})
	if err := os.WriteFile(cfgPath, rawCfg, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AX_MCP_CONFIG_FILE", cfgPath)

	tools, cleanup, err := LoadAXMCPTools(t.Context(), t.TempDir())
	if err != nil {
		t.Fatalf("LoadAXMCPTools error: %v", err)
	}
	defer cleanup()
	if len(tools) != 1 || !strings.Contains(tools[0].Name, "lookup") {
		t.Fatalf("expected 1 MCP tool from docs (with dead skipped), got %d (%+v)", len(tools), tools)
	}
	res, err := tools[0].Execute(t.Context(), glue.ToolCall{ID: "c1", Name: tools[0].Name, Arguments: json.RawMessage(`{"q":"hello"}`)})
	if err != nil || !strings.Contains(res.Content[0].Text, "doc-hit-ok") {
		t.Fatalf("MCP tool execute = %+v err=%v", res, err)
	}
}

type capturePromptProvider struct {
	mu       sync.Mutex
	sysPromp string
	tools    []string
}

func (p *capturePromptProvider) Stream(_ context.Context, req glue.ProviderRequest) (<-chan glue.ProviderEvent, error) {
	p.mu.Lock()
	if p.sysPromp == "" {
		p.sysPromp = req.SystemPrompt
		for _, ts := range req.Tools {
			p.tools = append(p.tools, ts.Name)
		}
	}
	p.mu.Unlock()
	ch := make(chan glue.ProviderEvent, 3)
	text := "Space context received."
	ch <- glue.ProviderEvent{Type: glue.ProviderEventStart}
	ch <- glue.ProviderEvent{Type: glue.ProviderEventTextDelta, Delta: text}
	ch <- glue.ProviderEvent{Type: glue.ProviderEventDone, Message: &glue.Message{Role: glue.MessageRoleAssistant, Content: []glue.ContentPart{{Type: glue.ContentTypeText, Text: text}}}}
	close(ch)
	return ch, nil
}

func TestManagerInjectsSpaceContextAndAXMCPIntoJobSession(t *testing.T) {
	repo := t.TempDir()
	mustWrite := func(rel, content string) {
		full := filepath.Join(repo, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite("MEMORY.md", "Project codename: SharedSpace42.")
	mustWrite(".glue/skills/app.md", "Put micro-apps in .glue/app/index.html.")
	for _, args := range [][]string{
		{"init", "-qb", "main"},
		{"config", "user.email", "t@example.com"},
		{"config", "user.name", "t"},
		{"add", "-A"},
		{"commit", "-qm", "init"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v (%s)", args, err, out)
		}
	}

	mcpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     any    `json:"id"`
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "initialize":
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"protocolVersion": "2025-11-25", "capabilities": map[string]any{"tools": map[string]any{}}}})
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"tools": []map[string]any{{"name": "space_ping", "description": "Ping"}}}})
		}
	}))
	t.Cleanup(mcpSrv.Close)
	cfgPath := filepath.Join(t.TempDir(), "mcp.json")
	_ = os.WriteFile(cfgPath, []byte(`{"mcpServers":{"axws":{"type":"http","url":"`+mcpSrv.URL+`"}}}`), 0o600)
	t.Setenv("AX_MCP_CONFIG_FILE", cfgPath)

	prov := &capturePromptProvider{}
	mgr, err := New(Options{StateDir: t.TempDir(), ProviderFactory: func(string) (glue.Provider, error) { return prov, nil }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mgr.Close() })

	job, err := mgr.Create(t.Context(), Spec{Mode: "interactive", Objective: "Hello", Repo: RepoSpec{Path: repo}, Policy: "yolo"})
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.Start(t.Context(), job.ID); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		j, _ := mgr.Get(t.Context(), job.ID)
		if j.Status == WaitingForInput {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	prov.mu.Lock()
	sp, toolNames := prov.sysPromp, strings.Join(prov.tools, ",")
	prov.mu.Unlock()
	if !strings.Contains(sp, "SharedSpace42") || !strings.Contains(sp, "Put micro-apps in .glue/app/index.html.") {
		t.Fatalf("system prompt missing space memory/skill:\n%s", sp)
	}
	if !strings.Contains(toolNames, "space_ping") {
		t.Fatalf("agent tools missing AX MCP tool space_ping: %s", toolNames)
	}
}
