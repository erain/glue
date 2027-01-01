// Copyright (c) 2026 Yu YI. Licensed under the MIT License.

package jobs

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/erain/glue"
	"github.com/erain/glue/tools/mcp"
)

const (
	defaultAXMCPConfigFile = "/run/ax/mcp.json"
	maxMemoryFileBytes     = 8 << 10
	maxSkillFileBytes      = 4 << 10
	maxSpaceContextBytes   = 24 << 10
	axMCPConnectTimeout    = 10 * time.Second
)

// BuildSpaceContext scans workDir for open-file persistent memory (MEMORY.md,
// .glue/MEMORY.md, .glue/memory.md) and Markdown skills (.glue/skills/*.md,
// .ax/skills/*.md, and <name>/SKILL.md) and formats them for the agent system prompt.
func BuildSpaceContext(workDir string) string {
	workDir = strings.TrimSpace(workDir)
	if workDir == "" {
		return ""
	}
	var out strings.Builder
	remaining := maxSpaceContextBytes

	appendSection := func(header, relPath string, raw []byte, capBytes int) {
		if remaining <= 0 || len(raw) == 0 {
			return
		}
		text := strings.TrimSpace(string(raw))
		if text == "" {
			return
		}
		limit := min(capBytes, remaining)
		truncated := false
		if len(text) > limit {
			cut := limit
			for cut > 0 && !utf8.RuneStart(text[cut]) {
				cut--
			}
			text = strings.TrimSpace(text[:cut])
			truncated = true
		}
		if out.Len() == 0 {
			out.WriteString("\n\n")
		} else {
			out.WriteString("\n")
		}
		out.WriteString(header)
		out.WriteString(" (")
		out.WriteString(relPath)
		out.WriteString(")\n")
		out.WriteString(text)
		if truncated {
			out.WriteString("\n[truncated]")
		}
		out.WriteString("\n")
		remaining -= len(text)
	}

	// 1. Discover shared memory files (deduplicated by real path).
	seenMem := map[string]bool{}
	for _, rel := range []string{"MEMORY.md", ".glue/MEMORY.md", ".glue/memory.md"} {
		full := filepath.Join(workDir, filepath.FromSlash(rel))
		fi, err := os.Stat(full)
		if err != nil || fi.IsDir() {
			continue
		}
		canonical := full
		if resolved, err := filepath.EvalSymlinks(full); err == nil {
			canonical = resolved
		}
		if seenMem[canonical] {
			continue
		}
		seenMem[canonical] = true
		if raw, err := os.ReadFile(full); err == nil {
			appendSection("## Workspace Memory", rel, raw, maxMemoryFileBytes)
		}
	}

	// 2. Discover open-file Markdown skills under .glue/skills/ and .ax/skills/.
	var skillPaths []string
	seenSkill := map[string]bool{}
	for _, base := range []string{".glue/skills", ".ax/skills"} {
		dir := filepath.Join(workDir, filepath.FromSlash(base))
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			name := entry.Name()
			if entry.IsDir() {
				candidate := filepath.Join(dir, name, "SKILL.md")
				if fi, err := os.Stat(candidate); err == nil && !fi.IsDir() {
					rel := base + "/" + name + "/SKILL.md"
					if !seenSkill[rel] {
						seenSkill[rel] = true
						skillPaths = append(skillPaths, rel)
					}
				}
				continue
			}
			if strings.HasSuffix(strings.ToLower(name), ".md") {
				rel := base + "/" + name
				if !seenSkill[rel] {
					seenSkill[rel] = true
					skillPaths = append(skillPaths, rel)
				}
			}
		}
	}
	slices.Sort(skillPaths)
	for _, rel := range skillPaths {
		if remaining <= 0 {
			break
		}
		full := filepath.Join(workDir, filepath.FromSlash(rel))
		if raw, err := os.ReadFile(full); err == nil {
			appendSection("## Workspace Skill", rel, raw, maxSkillFileBytes)
		}
	}
	return out.String()
}

type axMCPFile struct {
	MCPServers map[string]axMCPServerEntry `json:"mcpServers"`
}

type axMCPServerEntry struct {
	Type     string            `json:"type"`
	URL      string            `json:"url"`
	Endpoint string            `json:"endpoint"`
	Command  string            `json:"command"`
	Args     []string          `json:"args"`
	Headers  map[string]string `json:"headers"`
	Env      map[string]string `json:"env"`
}

// ParseAXMCPConfig parses an AX Workspace MCP JSON document ({"mcpServers": {...}})
// into tools/mcp ServerConfig entries.
func ParseAXMCPConfig(raw []byte, workDir string) ([]mcp.ServerConfig, error) {
	if len(strings.TrimSpace(string(raw))) == 0 {
		return nil, nil
	}
	var doc axMCPFile
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("jobs: parse AX MCP config: %w", err)
	}
	var out []mcp.ServerConfig
	for _, name := range slices.Sorted(maps.Keys(doc.MCPServers)) {
		entry := doc.MCPServers[name]
		normName := strings.TrimSpace(name)
		if normName == "" {
			continue
		}
		endpoint := cmp.Or(strings.TrimSpace(entry.URL), strings.TrimSpace(entry.Endpoint))
		cmd := strings.TrimSpace(entry.Command)
		switch {
		case endpoint != "":
			out = append(out, mcp.ServerConfig{
				Name:      normName,
				Transport: mcp.TransportHTTP,
				URL:       endpoint,
				Headers:   entry.Headers,
				Timeout:   axMCPConnectTimeout,
			})
		case cmd != "":
			var env []string
			for _, k := range slices.Sorted(maps.Keys(entry.Env)) {
				env = append(env, k+"="+entry.Env[k])
			}
			out = append(out, mcp.ServerConfig{
				Name:      normName,
				Transport: mcp.TransportStdio,
				Command:   cmd,
				Args:      entry.Args,
				Env:       env,
				WorkDir:   workDir,
				Timeout:   axMCPConnectTimeout,
			})
		}
	}
	return out, nil
}

// LoadAXMCPTools reads $AX_MCP_CONFIG_FILE (defaulting to /run/ax/mcp.json when
// present), connects to each declared MCP server, and returns discovered tools
// plus a cleanup callback. Unreachable servers are logged and skipped cleanly.
func LoadAXMCPTools(ctx context.Context, workDir string) ([]glue.Tool, func(), error) {
	cleanup := func() {}
	path := cmp.Or(strings.TrimSpace(os.Getenv("AX_MCP_CONFIG_FILE")), defaultAXMCPConfigFile)
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, cleanup, nil
		}
		log.Printf("jobs: read AX MCP config %s: %v", path, err)
		return nil, cleanup, nil
	}
	configs, err := ParseAXMCPConfig(raw, workDir)
	if err != nil {
		log.Printf("jobs: %v", err)
		return nil, cleanup, nil
	}
	if len(configs) == 0 {
		return nil, cleanup, nil
	}
	var managers []*mcp.Manager
	var allTools []glue.Tool
	for _, cfg := range configs {
		cctx, cancel := context.WithTimeout(ctx, axMCPConnectTimeout)
		mgr, err := mcp.NewManager(cctx, []mcp.ServerConfig{cfg}, mcp.Options{})
		cancel()
		if err != nil {
			log.Printf("jobs: skipping unreachable AX MCP server %q: %v", cfg.Name, err)
			continue
		}
		managers = append(managers, mgr)
		allTools = append(allTools, mgr.Tools()...)
	}
	cleanup = func() {
		for _, mgr := range managers {
			_ = mgr.Close()
		}
	}
	return allTools, cleanup, nil
}
