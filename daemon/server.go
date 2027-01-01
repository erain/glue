// Package daemon serves local Glue sessions over the ADR-0010 HTTP+SSE
// protocol.
package daemon

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/erain/glue"
	"github.com/erain/glue/internal/eventlog"
	"github.com/erain/glue/jobs"
	"github.com/erain/glue/webui"
)

const protocolVersion = 2

const defaultPermissionTimeout = 10 * time.Minute

// Host supplies sessions to a daemon Server.
type Host interface {
	Session(ctx context.Context, id string, options ...glue.SessionOption) (*glue.Session, error)
}

// ToolCatalogHost is optionally implemented by hosts that can expose the
// provider-visible tool surface without starting a run.
type ToolCatalogHost interface {
	ToolCatalog() []glue.ToolSpec
}

// SkillCatalogHost is optionally implemented by hosts that can expose
// reusable skills without starting a run.
type SkillCatalogHost interface {
	SkillCatalog(context.Context) ([]SkillCatalogEntry, error)
}

// RoleCatalogHost is optionally implemented by hosts that can expose
// reusable roles without starting a run.
type RoleCatalogHost interface {
	RoleCatalog(context.Context) ([]RoleCatalogEntry, error)
}

// MCPResourceCatalogHost is optionally implemented by hosts that can expose
// MCP resource metadata without starting a run.
type MCPResourceCatalogHost interface {
	MCPResourceCatalog(context.Context) ([]MCPResourceCatalogEntry, error)
}

// MCPPromptCatalogHost is optionally implemented by hosts that can expose MCP
// prompt metadata without starting a run.
type MCPPromptCatalogHost interface {
	MCPPromptCatalog(context.Context) ([]MCPPromptCatalogEntry, error)
}

// MCPResourceReaderHost is optionally implemented by hosts that can read one
// MCP resource without starting a run.
type MCPResourceReaderHost interface {
	MCPReadResource(context.Context, MCPReadResourceRequest) (MCPResourceReadResponse, error)
}

// MCPPromptRendererHost is optionally implemented by hosts that can render one
// MCP prompt without starting a run.
type MCPPromptRendererHost interface {
	MCPRenderPrompt(context.Context, MCPPromptRenderRequest) (MCPPromptRenderResponse, error)
}

// RecallHost is optionally implemented by hosts that can search stored session
// history without starting a run.
type RecallHost interface {
	RecallSearch(context.Context, RecallRequest) (RecallResponse, error)
}

// MemoryCatalogHost is optionally implemented by hosts that can expose curated
// memory records without starting a run.
type MemoryCatalogHost interface {
	MemoryCatalog(context.Context, MemoryCatalogRequest) (MemoryCatalogResponse, error)
}

// MemoryForgetHost is optionally implemented by hosts that can delete one
// curated memory record without starting a run.
type MemoryForgetHost interface {
	MemoryForget(context.Context, MemoryForgetRequest) (MemoryForgetResponse, error)
}

// SkillCatalogEntry describes one reusable skill advertised by a host.
type SkillCatalogEntry struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

// RoleCatalogEntry describes one reusable role advertised by a host.
type RoleCatalogEntry struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Model       string `json:"model,omitempty"`
}

// MCPResourceCatalogEntry describes one MCP resource advertised by a host.
type MCPResourceCatalogEntry struct {
	Server      string         `json:"server"`
	URI         string         `json:"uri"`
	Name        string         `json:"name"`
	Title       string         `json:"title,omitempty"`
	Description string         `json:"description,omitempty"`
	MIMEType    string         `json:"mime_type,omitempty"`
	Annotations map[string]any `json:"annotations,omitempty"`
	Size        *int64         `json:"size,omitempty"`
}

// MCPPromptCatalogEntry describes one MCP prompt advertised by a host.
type MCPPromptCatalogEntry struct {
	Server      string                     `json:"server"`
	Name        string                     `json:"name"`
	Title       string                     `json:"title,omitempty"`
	Description string                     `json:"description,omitempty"`
	Arguments   []MCPPromptCatalogArgument `json:"arguments,omitempty"`
}

// MCPPromptCatalogArgument describes one argument accepted by an MCP prompt.
type MCPPromptCatalogArgument struct {
	Name        string `json:"name"`
	Title       string `json:"title,omitempty"`
	Description string `json:"description,omitempty"`
	Required    bool   `json:"required,omitempty"`
}

// MCPReadResourceRequest selects one resource URI from one configured server.
type MCPReadResourceRequest struct {
	Server string `json:"server"`
	URI    string `json:"uri"`
}

// MCPResourceReadResponse contains the contents returned by an MCP
// resources/read request.
type MCPResourceReadResponse struct {
	Server   string               `json:"server"`
	URI      string               `json:"uri"`
	Contents []MCPResourceContent `json:"contents"`
}

// MCPResourceContent is one text or blob content item returned from a resource.
type MCPResourceContent struct {
	URI      string         `json:"uri"`
	MIMEType string         `json:"mime_type,omitempty"`
	Text     *string        `json:"text,omitempty"`
	Blob     *string        `json:"blob,omitempty"`
	Meta     map[string]any `json:"_meta,omitempty"`
}

// MCPPromptRenderRequest selects one prompt from one configured server.
type MCPPromptRenderRequest struct {
	Server    string            `json:"server"`
	Name      string            `json:"name"`
	Arguments map[string]string `json:"arguments,omitempty"`
}

// MCPPromptRenderResponse contains the messages returned by an MCP prompts/get
// request.
type MCPPromptRenderResponse struct {
	Server      string             `json:"server"`
	Name        string             `json:"name"`
	Description string             `json:"description,omitempty"`
	Messages    []MCPPromptMessage `json:"messages"`
}

// MCPPromptMessage is one rendered prompt message.
type MCPPromptMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

// RecallRequest searches stored session history.
type RecallRequest struct {
	Query        string `json:"query"`
	Limit        int    `json:"limit,omitempty"`
	MemoriesOnly bool   `json:"memories_only,omitempty"`
}

// RecallHit is one stored session search result returned by a recall-capable
// daemon host.
type RecallHit struct {
	SessionID string           `json:"session_id"`
	Index     int              `json:"index"`
	Role      glue.MessageRole `json:"role,omitempty"`
	Snippet   string           `json:"snippet"`
	Score     float64          `json:"score"`
	Timestamp time.Time        `json:"timestamp,omitempty"`
}

// RecallResponse contains stored session search hits.
type RecallResponse struct {
	Hits []RecallHit `json:"hits"`
}

// MemoryCatalogRequest configures a memory catalog request.
type MemoryCatalogRequest struct {
	Limit int
}

// MemoryEntry describes one curated host memory.
type MemoryEntry struct {
	ID        string    `json:"id"`
	Content   string    `json:"content"`
	Tags      []string  `json:"tags,omitempty"`
	Timestamp time.Time `json:"timestamp,omitempty"`
}

// MemoryCatalogResponse contains curated host memories.
type MemoryCatalogResponse struct {
	Memories []MemoryEntry `json:"memories"`
}

// MemoryForgetRequest selects one curated memory by stable id.
type MemoryForgetRequest struct {
	ID string `json:"id"`
}

// MemoryForgetResponse contains the deleted memory record.
type MemoryForgetResponse struct {
	Memory MemoryEntry `json:"memory"`
}

// PermissionGrant is one remembered daemon permission decision.
type PermissionGrant struct {
	ID        string    `json:"id"`
	Scope     string    `json:"scope"`
	Owner     string    `json:"owner"`
	ClientID  string    `json:"client_id,omitempty"`
	SessionID string    `json:"session_id,omitempty"`
	Tool      string    `json:"tool"`
	Action    string    `json:"action"`
	Target    string    `json:"target,omitempty"`
	CreatedAt time.Time `json:"created_at,omitempty"`
}

// PermissionCatalogResponse contains remembered daemon permissions.
type PermissionCatalogResponse struct {
	Permissions []PermissionGrant `json:"permissions"`
}

// PermissionForgetResponse contains the deleted permission grant.
type PermissionForgetResponse struct {
	Permission PermissionGrant `json:"permission"`
}

// PermissionStore persists remembered daemon permission grants.
type PermissionStore interface {
	LoadPermissionGrants() ([]PermissionGrant, error)
	SavePermissionGrants([]PermissionGrant) error
}

// DiagnosticInfo describes non-secret runtime configuration that daemon
// clients can use for local operations troubleshooting.
type DiagnosticInfo struct {
	Name                   string    `json:"name,omitempty"`
	StartedAt              time.Time `json:"started_at,omitempty"`
	ListenAddr             string    `json:"listen_addr,omitempty"`
	MetadataPath           string    `json:"metadata_path,omitempty"`
	TokenSource            string    `json:"token_source,omitempty"`
	Provider               string    `json:"provider,omitempty"`
	Model                  string    `json:"model,omitempty"`
	StoreType              string    `json:"store_type,omitempty"`
	StorePath              string    `json:"store_path,omitempty"`
	SettingsPath           string    `json:"settings_path,omitempty"`
	IdentityPath           string    `json:"identity_path,omitempty"`
	CodingEnabled          bool      `json:"coding_enabled"`
	CodingWorkDir          string    `json:"coding_work_dir,omitempty"`
	PermissionRememberPath string    `json:"permission_remember_path,omitempty"`
}

// DiagnosticError is one recent daemon runtime error, redacted for
// operational display.
type DiagnosticError struct {
	Time      time.Time `json:"time"`
	RunID     string    `json:"run_id,omitempty"`
	SessionID string    `json:"session_id,omitempty"`
	ClientID  string    `json:"client_id,omitempty"`
	Error     string    `json:"error"`
}

// DiagnosticResponse is the authenticated daemon diagnostics payload.
type DiagnosticResponse struct {
	OK           bool              `json:"ok"`
	Version      int               `json:"version"`
	ActiveRuns   int               `json:"active_runs"`
	ToolsCount   int               `json:"tools_count"`
	Capabilities []string          `json:"capabilities"`
	Runtime      DiagnosticInfo    `json:"runtime"`
	RecentErrors []DiagnosticError `json:"recent_errors,omitempty"`
}

type filePermissionStore struct {
	path string
}

type permissionStoreFile struct {
	Version     int               `json:"version"`
	Permissions []PermissionGrant `json:"permissions"`
}

// NewFilePermissionStore returns a JSON-file-backed permission store. An empty
// path returns nil so callers can keep process-local permission remembers.
func NewFilePermissionStore(path string) PermissionStore {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil
	}
	return filePermissionStore{path: path}
}

func (s filePermissionStore) LoadPermissionGrants() ([]PermissionGrant, error) {
	data, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("daemon: read permission store %s: %w", s.path, err)
	}
	var file permissionStoreFile
	if err := json.Unmarshal(data, &file); err != nil {
		return nil, fmt.Errorf("daemon: parse permission store %s: %w", s.path, err)
	}
	return file.Permissions, nil
}

func (s filePermissionStore) SavePermissionGrants(grants []PermissionGrant) error {
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return fmt.Errorf("daemon: prepare permission store: %w", err)
	}
	file := permissionStoreFile{Version: 1, Permissions: grants}
	data, err := json.MarshalIndent(file, "", "  ")
	if err != nil {
		return fmt.Errorf("daemon: encode permission store: %w", err)
	}
	data = append(data, '\n')
	tmp, err := os.CreateTemp(filepath.Dir(s.path), ".permissions-*.tmp")
	if err != nil {
		return fmt.Errorf("daemon: create permission store temp: %w", err)
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return fmt.Errorf("daemon: write permission store temp: %w", err)
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return fmt.Errorf("daemon: chmod permission store temp: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("daemon: close permission store temp: %w", err)
	}
	if err := os.Rename(tmpName, s.path); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("daemon: replace permission store: %w", err)
	}
	return nil
}

// Options configures [New].
type Options struct {
	// Jobs is an optional externally owned manager. Its owner closes it.
	Jobs *jobs.Manager

	// RetainRuns defaults to 720 hours; SweepInterval defaults to one hour.
	RetainRuns    time.Duration
	SweepInterval time.Duration

	// StateDir stores durable daemon events. Empty uses an isolated in-memory database.
	StateDir string
	// KeepaliveInterval defaults to 15 seconds.
	KeepaliveInterval time.Duration

	// Host is required. A *glue.Agent satisfies this interface.
	Host Host

	// Token is required for every route except /v1/health. It is either the
	// bearer token itself or its TokenHashPrefix form (see HashToken), in
	// which case the server never holds the bearer token.
	Token string

	// PermissionPolicy, when non-nil, can allow, deny, or defer
	// side-effecting tool permission requests before the daemon emits a
	// permission_request event. The daemon package remains channel-blind:
	// hosts that need channel/client policy decide from the supplied context.
	PermissionPolicy PermissionPolicy

	// PermissionStore, when non-nil, persists remembered permission grants
	// across daemon restarts.
	PermissionStore PermissionStore

	// Diagnostics carries non-secret host/runtime details for
	// authenticated ops tooling.
	Diagnostics DiagnosticInfo

	// Now supplies event timestamps. Nil uses time.Now.
	Now func() time.Time

	// NewID returns ids for runs and events. Nil uses crypto/rand.
	NewID func(prefix string) string

	// PermissionTimeout caps how long a side-effecting tool waits for an
	// HTTP decision. Zero uses a conservative default.
	PermissionTimeout time.Duration
	JobsHandler       http.Handler
}

// PermissionPolicy optionally decides side-effecting tool permission requests
// before the daemon asks the run owner over HTTP.
type PermissionPolicy interface {
	DecidePermission(context.Context, PermissionContext, glue.PermissionRequest) (PermissionPolicyDecision, error)
}

// PermissionPolicyFunc adapts a function into a [PermissionPolicy].
type PermissionPolicyFunc func(context.Context, PermissionContext, glue.PermissionRequest) (PermissionPolicyDecision, error)

// DecidePermission implements [PermissionPolicy].
func (f PermissionPolicyFunc) DecidePermission(ctx context.Context, info PermissionContext, req glue.PermissionRequest) (PermissionPolicyDecision, error) {
	if f == nil {
		return PermissionPolicyDecision{}, nil
	}
	return f(ctx, info, req)
}

// PermissionContext describes the daemon run that owns a permission request.
type PermissionContext struct {
	RunID     string
	SessionID string
	ClientID  string
}

// PermissionPolicyAction is the host policy outcome for one permission
// request.
type PermissionPolicyAction int

const (
	// PermissionPolicyPrompt keeps the existing daemon behavior: use cached
	// remembered decisions or ask the owning client over HTTP.
	PermissionPolicyPrompt PermissionPolicyAction = iota
	// PermissionPolicyAllow allows the side effect without asking the client.
	PermissionPolicyAllow
	// PermissionPolicyDeny denies the side effect without asking the client.
	PermissionPolicyDeny
)

// PermissionPolicyDecision is returned by [PermissionPolicy].
type PermissionPolicyDecision struct {
	Action      PermissionPolicyAction
	Reason      string
	Rule        string
	RememberFor glue.RememberScope
}

// NewPermissionPolicy adapts a jobs.Policy confined to workDir into a daemon PermissionPolicy.
func NewPermissionPolicy(policy jobs.Policy, workDir string) PermissionPolicy {
	return PermissionPolicyFunc(func(_ context.Context, _ PermissionContext, req glue.PermissionRequest) (PermissionPolicyDecision, error) {
		eval := policy.Evaluate(workDir, req)
		switch eval.Decision {
		case jobs.DecisionAllow:
			return PermissionPolicyDecision{Action: PermissionPolicyAllow, Rule: eval.Rule}, nil
		case jobs.DecisionDeny:
			return PermissionPolicyDecision{Action: PermissionPolicyDeny, Reason: "permission denied by policy (" + eval.Rule + ")", Rule: eval.Rule}, nil
		default:
			return PermissionPolicyDecision{Action: PermissionPolicyPrompt, Rule: eval.Rule}, nil
		}
	})
}

// Server is an http.Handler for the local daemon protocol.
type Server struct {
	jobs    *jobs.Manager
	appKVMu sync.Mutex

	jobsHandler          http.Handler
	retainRuns           time.Duration
	sweepStop, sweepDone chan struct{}
	closeOnce            sync.Once
	closeErr             error
	lifecycleMu          sync.Mutex
	closing              bool
	runWG                sync.WaitGroup

	log               *eventLog
	keepaliveInterval time.Duration

	host        Host
	tokenDigest []byte
	// sessionKey derives browser session cookies and CSRF tokens. It is the
	// raw token when the server has it, else a random per-process secret, so
	// it can never be computed from a stored token hash.
	sessionKey        []byte
	permissionPolicy  PermissionPolicy
	permissionStore   PermissionStore
	diagnostics       DiagnosticInfo
	now               func() time.Time
	newID             func(prefix string) string
	permissionTimeout time.Duration

	mu   sync.Mutex
	runs map[string]*run

	diagMu       sync.Mutex
	recentErrors []DiagnosticError

	permMu        sync.Mutex
	sessionAllows map[string]PermissionGrant
	targetAllows  map[string]PermissionGrant
	foreverAllows map[string]PermissionGrant
}

// EventEnvelope is the JSON payload sent in each SSE data frame.
type EventEnvelope eventlog.Envelope

type protocolError struct {
	Code      string `json:"code"`
	Message   string `json:"message"`
	Retryable bool   `json:"retryable"`
}

type errorResponse struct {
	Error protocolError `json:"error"`
}

type startRunRequest struct {
	Text      string            `json:"text"`
	Skill     string            `json:"skill,omitempty"`
	Arguments map[string]string `json:"arguments,omitempty"`
	ClientID  string            `json:"client_id,omitempty"`
	Role      string            `json:"role,omitempty"`
	Model     string            `json:"model,omitempty"`
	MaxTurns  int               `json:"max_turns,omitempty"`
	Options   map[string]any    `json:"options,omitempty"`
}

type startRunResponse struct {
	RunID     string `json:"run_id"`
	SessionID string `json:"session_id"`
	EventsURL string `json:"events_url"`
}

type permissionRequestPayload struct {
	PermissionID string                 `json:"permission_id"`
	Request      glue.PermissionRequest `json:"request"`
	ExpiresAt    time.Time              `json:"expires_at"`
}

type permissionDecisionRequest struct {
	Allow       bool   `json:"allow"`
	Reason      string `json:"reason,omitempty"`
	RememberFor string `json:"remember_for,omitempty"`
}

type permissionDecisionResponse struct {
	PermissionID string `json:"permission_id"`
	Accepted     bool   `json:"accepted"`
}

type statusResponse struct {
	OK           bool     `json:"ok"`
	Version      int      `json:"version"`
	ActiveRuns   int      `json:"active_runs"`
	ToolsCount   int      `json:"tools_count"`
	Capabilities []string `json:"capabilities"`
}

type toolCatalogResponse struct {
	Tools []toolCatalogEntry `json:"tools"`
}

type skillCatalogResponse struct {
	Skills []SkillCatalogEntry `json:"skills"`
}

type roleCatalogResponse struct {
	Roles []RoleCatalogEntry `json:"roles"`
}

type mcpResourceCatalogResponse struct {
	Resources []MCPResourceCatalogEntry `json:"resources"`
}

type mcpPromptCatalogResponse struct {
	Prompts []MCPPromptCatalogEntry `json:"prompts"`
}

type toolCatalogEntry struct {
	Name                    string          `json:"name"`
	Description             string          `json:"description,omitempty"`
	Parameters              json.RawMessage `json:"parameters,omitempty"`
	RequiresPermission      bool            `json:"requires_permission"`
	PermissionAction        string          `json:"permission_action,omitempty"`
	PermissionTargetPreview string          `json:"permission_target_preview,omitempty"`
}

// New constructs a daemon Server.
func New(opts Options) (*Server, error) {
	if opts.Host == nil && opts.JobsHandler == nil {
		return nil, errors.New("daemon: Host is required")
	}
	token := strings.TrimSpace(opts.Token)
	if token == "" {
		return nil, errors.New("daemon: Token is required")
	}
	digest, err := tokenDigest(token)
	if err != nil {
		return nil, err
	}
	sessionKey := []byte(token)
	if strings.HasPrefix(token, TokenHashPrefix) {
		sessionKey = make([]byte, 32)
		if _, err := rand.Read(sessionKey); err != nil {
			return nil, fmt.Errorf("daemon: session key: %w", err)
		}
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	newID := opts.NewID
	if newID == nil {
		newID = randomID
	}
	permissionTimeout := opts.PermissionTimeout
	if permissionTimeout <= 0 {
		permissionTimeout = defaultPermissionTimeout
	}
	diagnostics := opts.Diagnostics
	if diagnostics.StartedAt.IsZero() {
		diagnostics.StartedAt = now().UTC()
	}
	if opts.RetainRuns < 0 || opts.SweepInterval < 0 {
		return nil, errors.New("daemon: retention durations must not be negative")
	}
	retain := opts.RetainRuns
	if retain == 0 {
		retain = 720 * time.Hour
	}
	sweepInterval := opts.SweepInterval
	if sweepInterval == 0 {
		sweepInterval = time.Hour
	}
	log, err := openEventLog(opts.StateDir)
	if err != nil {
		return nil, err
	}
	interval := opts.KeepaliveInterval
	if interval <= 0 {
		interval = 15 * time.Second
	}
	s := &Server{
		jobs:       opts.Jobs,
		retainRuns: retain, sweepStop: make(chan struct{}), sweepDone: make(chan struct{}),
		jobsHandler:       opts.JobsHandler,
		log:               log,
		keepaliveInterval: interval,
		host:              opts.Host,
		tokenDigest:       digest,
		sessionKey:        sessionKey,
		permissionPolicy:  opts.PermissionPolicy,
		permissionStore:   opts.PermissionStore,
		diagnostics:       diagnostics,
		now:               now,
		newID:             newID,
		permissionTimeout: permissionTimeout,
		runs:              map[string]*run{},
		sessionAllows:     map[string]PermissionGrant{},
		targetAllows:      map[string]PermissionGrant{},
		foreverAllows:     map[string]PermissionGrant{},
	}
	if opts.PermissionStore != nil {
		grants, err := opts.PermissionStore.LoadPermissionGrants()
		if err != nil {
			log.db.Close()
			return nil, err
		}
		s.loadPermissionGrants(grants)
	}
	if err := s.recoverRuns(); err != nil {
		s.log.db.Close()
		return nil, err
	}
	go s.sweepLoop(sweepInterval)
	return s, nil
}

// ServeHTTP implements http.Handler.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
		w.Header().Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
	}
	if r.URL.Path == "/" || r.URL.Path == "/index.html" || strings.HasPrefix(r.URL.Path, "/static/") {
		webui.Handler().ServeHTTP(w, r)
		return
	}
	if r.URL.Path == "/v1/health" {
		if r.Method != http.MethodGet {
			writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed", false)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "version": protocolVersion})
		return
	}
	if r.URL.Path == "/v1/session/login" {
		s.handleSessionLogin(w, r)
		return
	}
	if !s.authorize(w, r) {
		return
	}
	if r.URL.Path == "/v1/session" || r.URL.Path == "/v1/session/logout" {
		s.handleSession(w, r)
		return
	}

	if r.URL.Path == "/v1/credentials" {
		s.handleCredentials(w, r)
		return
	}
	if r.URL.Path == "/v1/jobs" || strings.HasPrefix(r.URL.Path, "/v1/jobs/") {
		if s.jobsHandler != nil {
			s.jobsHandler.ServeHTTP(w, r)
			return
		}
		s.handleJobs(w, r)
		return
	}
	if r.URL.Path == "/v1/models" {
		if r.Method != http.MethodGet {
			writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed", false)
			return
		}
		s.handleModels(w, r)
		return
	}
	if r.URL.Path == "/v1/status" {
		if r.Method != http.MethodGet {
			writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed", false)
			return
		}
		s.handleStatus(w, r)
		return
	}

	if r.URL.Path == "/v1/diagnostics" {
		if r.Method != http.MethodGet {
			writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed", false)
			return
		}
		s.handleDiagnostics(w, r)
		return
	}

	if r.URL.Path == "/v1/tools" {
		if r.Method != http.MethodGet {
			writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed", false)
			return
		}
		s.handleTools(w, r)
		return
	}

	if r.URL.Path == "/v1/skills" {
		if r.Method != http.MethodGet {
			writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed", false)
			return
		}
		s.handleSkills(w, r)
		return
	}

	if r.URL.Path == "/v1/roles" {
		if r.Method != http.MethodGet {
			writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed", false)
			return
		}
		s.handleRoles(w, r)
		return
	}

	if r.URL.Path == "/v1/recall" {
		if r.Method != http.MethodPost {
			writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed", false)
			return
		}
		s.handleRecall(w, r)
		return
	}

	if r.URL.Path == "/v1/memories" {
		if r.Method != http.MethodGet {
			writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed", false)
			return
		}
		s.handleMemories(w, r)
		return
	}

	if r.URL.Path == "/v1/permissions" {
		if r.Method != http.MethodGet {
			writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed", false)
			return
		}
		s.handlePermissions(w, r)
		return
	}

	if permissionID, ok := parsePermissionGrantPath(r.URL.Path); ok {
		if r.Method != http.MethodDelete {
			writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed", false)
			return
		}
		s.handlePermissionForget(w, r, permissionID)
		return
	}

	if memoryID, ok := parseMemoryPath(r.URL.Path); ok {
		if r.Method != http.MethodDelete {
			writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed", false)
			return
		}
		s.handleMemoryForget(w, r, memoryID)
		return
	}

	if r.URL.Path == "/v1/mcp/resources" {
		if r.Method != http.MethodGet {
			writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed", false)
			return
		}
		s.handleMCPResources(w, r)
		return
	}

	if r.URL.Path == "/v1/mcp/resources/read" {
		if r.Method != http.MethodPost {
			writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed", false)
			return
		}
		s.handleMCPReadResource(w, r)
		return
	}

	if r.URL.Path == "/v1/mcp/prompts" {
		if r.Method != http.MethodGet {
			writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed", false)
			return
		}
		s.handleMCPPrompts(w, r)
		return
	}

	if r.URL.Path == "/v1/mcp/prompts/get" {
		if r.Method != http.MethodPost {
			writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed", false)
			return
		}
		s.handleMCPRenderPrompt(w, r)
		return
	}

	if sessionID, ok := parseStartRunPath(r.URL.Path); ok {
		if r.Method != http.MethodPost {
			writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed", false)
			return
		}
		s.handleStartRun(w, r, sessionID)
		return
	}

	if runID, ok := parseRunEventsPath(r.URL.Path); ok {
		if r.Method != http.MethodGet {
			writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed", false)
			return
		}
		s.handleRunEvents(w, r, runID)
		return
	}

	if id, ok := parseRunPermissionsPath(r.URL.Path); ok {
		if r.Method != http.MethodGet {
			writeError(w, 405, "method_not_allowed", "method not allowed", false)
			return
		}
		s.handleRunPermissions(w, r, id)
		return
	}
	if runID, permissionID, ok := parsePermissionDecisionPath(r.URL.Path); ok {
		if r.Method != http.MethodPost {
			writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed", false)
			return
		}
		s.handlePermissionDecision(w, r, runID, permissionID)
		return
	}

	if r.URL.Path == "/v1/runs" {
		if r.Method != http.MethodGet {
			writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed", false)
			return
		}
		s.handleRunList(w, r)
		return
	}
	if runID, ok := parseRunPath(r.URL.Path); ok {
		if r.Method == http.MethodGet {
			s.handleRunGet(w, r, runID)
			return
		}
		if r.Method != http.MethodDelete {
			writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed", false)
			return
		}
		s.handleCancelRun(w, r, runID)
		return
	}

	writeError(w, http.StatusNotFound, "not_found", "route not found", false)
}

func (s *Server) handleStatus(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.statusResponse())
}

func (s *Server) statusResponse() statusResponse {
	toolsCount := 0
	if host, ok := s.host.(ToolCatalogHost); ok {
		toolsCount = len(host.ToolCatalog())
	}
	capabilities := []string{
		"runs",
		"events",
		"permissions",
		"permission_grants",
		"tools",
		"status",
		"diagnostics",
	}
	if _, ok := s.host.(MCPResourceCatalogHost); ok {
		capabilities = append(capabilities, "mcp_resources")
	}
	if _, ok := s.host.(MCPPromptCatalogHost); ok {
		capabilities = append(capabilities, "mcp_prompts")
	}
	if _, ok := s.host.(MCPResourceReaderHost); ok {
		capabilities = append(capabilities, "mcp_resource_read")
	}
	if _, ok := s.host.(MCPPromptRendererHost); ok {
		capabilities = append(capabilities, "mcp_prompt_get")
	}
	if _, ok := s.host.(SkillCatalogHost); ok {
		capabilities = append(capabilities, "skills")
	}
	if _, ok := s.host.(RoleCatalogHost); ok {
		capabilities = append(capabilities, "roles")
	}
	if _, ok := s.host.(RecallHost); ok {
		capabilities = append(capabilities, "recall")
	}
	if _, ok := s.host.(MemoryCatalogHost); ok {
		capabilities = append(capabilities, "memories")
	}
	if _, ok := s.host.(MemoryForgetHost); ok {
		capabilities = append(capabilities, "memory_forget")
	}
	return statusResponse{
		OK:           true,
		Version:      protocolVersion,
		ActiveRuns:   s.activeRunCount(),
		ToolsCount:   toolsCount,
		Capabilities: capabilities,
	}
}

func (s *Server) handleDiagnostics(w http.ResponseWriter, _ *http.Request) {
	status := s.statusResponse()
	s.diagMu.Lock()
	recentErrors := append([]DiagnosticError(nil), s.recentErrors...)
	s.diagMu.Unlock()
	writeJSON(w, http.StatusOK, DiagnosticResponse{
		OK:           status.OK,
		Version:      status.Version,
		ActiveRuns:   status.ActiveRuns,
		ToolsCount:   status.ToolsCount,
		Capabilities: append([]string(nil), status.Capabilities...),
		Runtime:      s.diagnostics,
		RecentErrors: recentErrors,
	})
}

func (s *Server) handleStartRun(w http.ResponseWriter, r *http.Request, sessionID string) {
	var req startRunRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid JSON body", false)
		return
	}
	req.Text = strings.TrimSpace(req.Text)
	req.Skill = strings.TrimSpace(req.Skill)
	if req.Text == "" && req.Skill == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "text or skill is required", false)
		return
	}
	if req.Text != "" && req.Skill != "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "choose only one of text or skill", false)
		return
	}
	session, err := s.host.Session(r.Context(), sessionID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", err.Error(), false)
		return
	}

	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()
	if s.closing {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "daemon is closing", true)
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	run := s.newRun(sessionID, req.ClientID, cancel)
	if run.persistErr != nil {
		cancel()
		writeError(w, 500, "internal", run.persistErr.Error(), false)
		return
	}
	s.runWG.Add(1)
	go func() { defer s.runWG.Done(); s.executeRun(ctx, run, session, req) }()

	writeJSON(w, http.StatusCreated, startRunResponse{
		RunID:     run.id,
		SessionID: sessionID,
		EventsURL: "/v1/runs/" + url.PathEscape(run.id) + "/events",
	})
}

func (s *Server) handleTools(w http.ResponseWriter, _ *http.Request) {
	host, ok := s.host.(ToolCatalogHost)
	if !ok {
		writeJSON(w, http.StatusOK, toolCatalogResponse{Tools: []toolCatalogEntry{}})
		return
	}
	specs := host.ToolCatalog()
	tools := make([]toolCatalogEntry, 0, len(specs))
	for _, spec := range specs {
		entry := toolCatalogEntry{
			Name:               spec.Name,
			Description:        spec.Description,
			Parameters:         append(json.RawMessage(nil), spec.Parameters...),
			RequiresPermission: spec.RequiresPermission,
			PermissionAction:   spec.PermissionAction,
		}
		if spec.PermissionTarget != nil {
			entry.PermissionTargetPreview = spec.PermissionTarget(glue.ToolCall{Name: spec.Name})
		}
		tools = append(tools, entry)
	}
	writeJSON(w, http.StatusOK, toolCatalogResponse{Tools: tools})
}

func (s *Server) handleSkills(w http.ResponseWriter, r *http.Request) {
	host, ok := s.host.(SkillCatalogHost)
	if !ok {
		writeJSON(w, http.StatusOK, skillCatalogResponse{Skills: []SkillCatalogEntry{}})
		return
	}
	skills, err := host.SkillCatalog(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", err.Error(), false)
		return
	}
	if skills == nil {
		skills = []SkillCatalogEntry{}
	}
	writeJSON(w, http.StatusOK, skillCatalogResponse{Skills: skills})
}

func (s *Server) handleRoles(w http.ResponseWriter, r *http.Request) {
	host, ok := s.host.(RoleCatalogHost)
	if !ok {
		writeJSON(w, http.StatusOK, roleCatalogResponse{Roles: []RoleCatalogEntry{}})
		return
	}
	roles, err := host.RoleCatalog(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", err.Error(), false)
		return
	}
	if roles == nil {
		roles = []RoleCatalogEntry{}
	}
	writeJSON(w, http.StatusOK, roleCatalogResponse{Roles: roles})
}

func (s *Server) handleRecall(w http.ResponseWriter, r *http.Request) {
	host, ok := s.host.(RecallHost)
	if !ok {
		writeError(w, http.StatusNotFound, "not_found", "recall is not supported by this host", false)
		return
	}
	var req RecallRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid JSON body", false)
		return
	}
	req.Query = strings.TrimSpace(req.Query)
	if req.Query == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "query is required", false)
		return
	}
	if req.Limit < 0 {
		writeError(w, http.StatusBadRequest, "invalid_request", "limit must be non-negative", false)
		return
	}
	hits, err := host.RecallSearch(r.Context(), req)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", err.Error(), false)
		return
	}
	if hits.Hits == nil {
		hits.Hits = []RecallHit{}
	}
	writeJSON(w, http.StatusOK, RecallResponse{Hits: hits.Hits})
}

func (s *Server) handleMemories(w http.ResponseWriter, r *http.Request) {
	limit, err := nonNegativeIntQuery(r, "limit")
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error(), false)
		return
	}
	host, ok := s.host.(MemoryCatalogHost)
	if !ok {
		writeJSON(w, http.StatusOK, MemoryCatalogResponse{Memories: []MemoryEntry{}})
		return
	}
	catalog, err := host.MemoryCatalog(r.Context(), MemoryCatalogRequest{Limit: limit})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", err.Error(), false)
		return
	}
	if catalog.Memories == nil {
		catalog.Memories = []MemoryEntry{}
	}
	if limit > 0 && len(catalog.Memories) > limit {
		catalog.Memories = catalog.Memories[:limit]
	}
	writeJSON(w, http.StatusOK, catalog)
}

func (s *Server) handlePermissions(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, PermissionCatalogResponse{Permissions: s.permissionGrants()})
}

func (s *Server) handlePermissionForget(w http.ResponseWriter, _ *http.Request, id string) {
	id = strings.TrimSpace(id)
	if id == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "permission id is required", false)
		return
	}
	grant, ok, err := s.forgetPermissionGrant(id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", err.Error(), false)
		return
	}
	if !ok {
		writeError(w, http.StatusNotFound, "not_found", "permission grant not found", false)
		return
	}
	writeJSON(w, http.StatusOK, PermissionForgetResponse{Permission: grant})
}

func (s *Server) handleMemoryForget(w http.ResponseWriter, r *http.Request, id string) {
	host, ok := s.host.(MemoryForgetHost)
	if !ok {
		writeError(w, http.StatusNotFound, "not_found", "memory deletion is not supported by this host", false)
		return
	}
	id = strings.TrimSpace(id)
	if id == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "memory id is required", false)
		return
	}
	forgotten, err := host.MemoryForget(r.Context(), MemoryForgetRequest{ID: id})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", err.Error(), false)
		return
	}
	writeJSON(w, http.StatusOK, forgotten)
}

func (s *Server) handleMCPResources(w http.ResponseWriter, r *http.Request) {
	host, ok := s.host.(MCPResourceCatalogHost)
	if !ok {
		writeJSON(w, http.StatusOK, mcpResourceCatalogResponse{Resources: []MCPResourceCatalogEntry{}})
		return
	}
	resources, err := host.MCPResourceCatalog(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", err.Error(), false)
		return
	}
	if resources == nil {
		resources = []MCPResourceCatalogEntry{}
	}
	writeJSON(w, http.StatusOK, mcpResourceCatalogResponse{Resources: resources})
}

func (s *Server) handleMCPPrompts(w http.ResponseWriter, r *http.Request) {
	host, ok := s.host.(MCPPromptCatalogHost)
	if !ok {
		writeJSON(w, http.StatusOK, mcpPromptCatalogResponse{Prompts: []MCPPromptCatalogEntry{}})
		return
	}
	prompts, err := host.MCPPromptCatalog(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", err.Error(), false)
		return
	}
	if prompts == nil {
		prompts = []MCPPromptCatalogEntry{}
	}
	writeJSON(w, http.StatusOK, mcpPromptCatalogResponse{Prompts: prompts})
}

func (s *Server) handleMCPReadResource(w http.ResponseWriter, r *http.Request) {
	host, ok := s.host.(MCPResourceReaderHost)
	if !ok {
		writeError(w, http.StatusNotFound, "not_found", "MCP resource reads are not supported by this host", false)
		return
	}
	var req MCPReadResourceRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid JSON body", false)
		return
	}
	req.Server = strings.TrimSpace(req.Server)
	req.URI = strings.TrimSpace(req.URI)
	if req.Server == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "server is required", false)
		return
	}
	if req.URI == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "uri is required", false)
		return
	}
	read, err := host.MCPReadResource(r.Context(), req)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", err.Error(), false)
		return
	}
	if read.Contents == nil {
		read.Contents = []MCPResourceContent{}
	}
	writeJSON(w, http.StatusOK, read)
}

func (s *Server) handleMCPRenderPrompt(w http.ResponseWriter, r *http.Request) {
	host, ok := s.host.(MCPPromptRendererHost)
	if !ok {
		writeError(w, http.StatusNotFound, "not_found", "MCP prompt rendering is not supported by this host", false)
		return
	}
	var req MCPPromptRenderRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid JSON body", false)
		return
	}
	req.Server = strings.TrimSpace(req.Server)
	req.Name = strings.TrimSpace(req.Name)
	if req.Server == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "server is required", false)
		return
	}
	if req.Name == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "name is required", false)
		return
	}
	rendered, err := host.MCPRenderPrompt(r.Context(), req)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", err.Error(), false)
		return
	}
	if rendered.Messages == nil {
		rendered.Messages = []MCPPromptMessage{}
	}
	writeJSON(w, http.StatusOK, rendered)
}

func (s *Server) executeRun(ctx context.Context, r *run, session *glue.Session, req startRunRequest) {
	startPayload := map[string]any{"client_id": req.ClientID}
	if req.Skill != "" {
		startPayload["skill"] = req.Skill
	}
	r.emit("run_start", startPayload)
	options := []glue.PromptOption{
		glue.WithPermission(runPermission{server: s, run: r}),
		glue.WithEvents(func(event glue.Event) {
			r.emit(string(event.Type), event)
		}),
	}
	if strings.TrimSpace(req.Role) != "" {
		options = append(options, glue.WithRole(req.Role))
	}
	if strings.TrimSpace(req.Model) != "" {
		options = append(options, glue.WithModel(req.Model))
	}
	if req.MaxTurns > 0 {
		options = append(options, glue.WithMaxTurns(req.MaxTurns))
	}
	if len(req.Options) > 0 {
		options = append(options, glue.WithProviderOptions(req.Options))
	}

	var (
		result glue.PromptResult
		err    error
	)
	if req.Skill != "" {
		result, err = session.Skill(ctx, req.Skill, req.Arguments, options...)
	} else {
		result, err = session.Prompt(ctx, req.Text, options...)
	}
	if err != nil {
		s.lifecycleMu.Lock()
		closing := s.closing
		s.lifecycleMu.Unlock()
		if closing {
			r.emit("run_interrupted", nil)
			r.finish()
			return
		}
		protocolErr := errorFor(err)
		s.recordError(DiagnosticError{
			Time:      s.now().UTC(),
			RunID:     r.id,
			SessionID: r.sessionID,
			ClientID:  r.clientID,
			Error:     protocolErr.Message,
		})
		r.emit("run_error", map[string]any{"error": protocolErr})
		r.finish()
		return
	}
	r.emit("run_done", map[string]any{
		"text":         result.Text,
		"message":      result.Message,
		"new_messages": result.NewMessages,
	})
	r.finish()
}

func (s *Server) recordError(entry DiagnosticError) {
	entry.Error = strings.TrimSpace(entry.Error)
	if entry.Error == "" {
		return
	}
	if entry.Time.IsZero() {
		entry.Time = s.now().UTC()
	}
	s.diagMu.Lock()
	defer s.diagMu.Unlock()
	s.recentErrors = append([]DiagnosticError{entry}, s.recentErrors...)
	const maxRecentErrors = 10
	if len(s.recentErrors) > maxRecentErrors {
		s.recentErrors = s.recentErrors[:maxRecentErrors]
	}
}

func (s *Server) handleRunEvents(w http.ResponseWriter, r *http.Request, runID string) {
	run := s.getRun(runID)
	s.streamEvents(w, r, func(after int64) (eventBatch, error) {
		batch := eventBatch{done: run == nil}
		if run != nil {
			run.mu.Lock()
			batch.done = run.done
			batch.notify = run.notify
			run.mu.Unlock()
		}
		events, err := s.log.read(runID, after)
		if err != nil {
			return batch, err
		}
		if run == nil && len(events) == 0 {
			all, err := s.log.read(runID, 0)
			if err != nil {
				return batch, err
			}
			if len(all) == 0 {
				return batch, sql.ErrNoRows
			}
		}
		batch.events = events
		return batch, nil
	})
}

func (s *Server) handleCancelRun(w http.ResponseWriter, _ *http.Request, runID string) {
	run := s.getRun(runID)
	if run == nil {
		writeError(w, http.StatusNotFound, "not_found", "run not found", false)
		return
	}
	run.cancel()
	writeJSON(w, http.StatusAccepted, map[string]any{"run_id": runID, "canceled": true})
}

func (s *Server) handlePermissionDecision(w http.ResponseWriter, r *http.Request, runID, permissionID string) {
	run := s.getRun(runID)
	if run == nil {
		writeError(w, http.StatusConflict, "conflict", "permission is not pending", false)
		return
	}
	if clientID := r.Header.Get("X-Glue-Client-ID"); clientID != "" && run.clientID != "" && clientID != run.clientID {
		writeError(w, http.StatusForbidden, "forbidden", "permission decision belongs to another client", false)
		return
	}
	var req permissionDecisionRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid JSON body", false)
		return
	}
	scope, ok := parseRememberScope(req.RememberFor)
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid remember_for", false)
		return
	}
	decision := glue.PermissionDecision{
		Allow:       req.Allow,
		Reason:      req.Reason,
		RememberFor: scope,
	}
	if !decision.Allow && strings.TrimSpace(decision.Reason) == "" {
		decision.Reason = "permission denied by daemon client"
	}
	changed, err := run.resolvePermission(permissionID, decision)
	if err != nil {
		writeError(w, 500, "internal", err.Error(), false)
		return
	}
	if !changed {
		writeError(w, http.StatusConflict, "conflict", "permission is not pending", false)
		return
	}
	writeJSON(w, http.StatusOK, permissionDecisionResponse{PermissionID: permissionID, Accepted: true})
}

func (s *Server) newRun(sessionID, clientID string, cancel context.CancelFunc) *run {
	s.mu.Lock()
	defer s.mu.Unlock()
	for {
		id := s.newID("run")
		if _, exists := s.runs[id]; exists {
			continue
		}
		r := &run{
			log:       s.log,
			id:        id,
			sessionID: sessionID,
			clientID:  clientID,
			cancel:    cancel,
			now:       s.now,
			newID:     s.newID,
			notify:    make(chan struct{}),
			pending:   map[string]*pendingPermission{},
		}
		if err := s.log.createRun(id, sessionID, clientID, s.now()); err != nil {
			r.persistErr = err
			return r
		}
		s.runs[id] = r
		return r
	}
}

func (s *Server) getRun(id string) *run {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.runs[id]
}

func (s *Server) activeRunCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	var count int
	for _, run := range s.runs {
		if run != nil && !run.isDone() {
			count++
		}
	}
	return count
}

func parseStartRunPath(path string) (string, bool) {
	const prefix = "/v1/sessions/"
	const suffix = "/runs"
	if !strings.HasPrefix(path, prefix) || !strings.HasSuffix(path, suffix) {
		return "", false
	}
	raw := strings.TrimSuffix(strings.TrimPrefix(path, prefix), suffix)
	if raw == "" || strings.Contains(raw, "/") {
		return "", false
	}
	id, err := url.PathUnescape(raw)
	return id, err == nil && id != ""
}

func parseRunEventsPath(path string) (string, bool) {
	const prefix = "/v1/runs/"
	const suffix = "/events"
	if !strings.HasPrefix(path, prefix) || !strings.HasSuffix(path, suffix) {
		return "", false
	}
	raw := strings.TrimSuffix(strings.TrimPrefix(path, prefix), suffix)
	if raw == "" || strings.Contains(raw, "/") {
		return "", false
	}
	id, err := url.PathUnescape(raw)
	return id, err == nil && id != ""
}

func parsePermissionDecisionPath(path string) (runID, permissionID string, ok bool) {
	const prefix = "/v1/runs/"
	const middle = "/permissions/"
	const suffix = "/decision"
	if !strings.HasPrefix(path, prefix) || !strings.HasSuffix(path, suffix) {
		return "", "", false
	}
	rest := strings.TrimSuffix(strings.TrimPrefix(path, prefix), suffix)
	rawRunID, rawPermissionID, found := strings.Cut(rest, middle)
	if !found || rawRunID == "" || rawPermissionID == "" || strings.Contains(rawRunID, "/") || strings.Contains(rawPermissionID, "/") {
		return "", "", false
	}
	runID, err := url.PathUnescape(rawRunID)
	if err != nil || runID == "" {
		return "", "", false
	}
	permissionID, err = url.PathUnescape(rawPermissionID)
	if err != nil || permissionID == "" {
		return "", "", false
	}
	return runID, permissionID, true
}

func parseRunPath(path string) (string, bool) {
	const prefix = "/v1/runs/"
	if !strings.HasPrefix(path, prefix) {
		return "", false
	}
	raw := strings.TrimPrefix(path, prefix)
	if raw == "" || strings.Contains(raw, "/") {
		return "", false
	}
	id, err := url.PathUnescape(raw)
	return id, err == nil && id != ""
}

func parseMemoryPath(path string) (string, bool) {
	const prefix = "/v1/memories/"
	if !strings.HasPrefix(path, prefix) {
		return "", false
	}
	raw := strings.TrimPrefix(path, prefix)
	if raw == "" || strings.Contains(raw, "/") {
		return "", false
	}
	id, err := url.PathUnescape(raw)
	return id, err == nil && id != ""
}

func parsePermissionGrantPath(path string) (string, bool) {
	const prefix = "/v1/permissions/"
	if !strings.HasPrefix(path, prefix) {
		return "", false
	}
	raw := strings.TrimPrefix(path, prefix)
	if raw == "" || strings.Contains(raw, "/") {
		return "", false
	}
	id, err := url.PathUnescape(raw)
	return id, err == nil && id != ""
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func writeError(w http.ResponseWriter, status int, code, message string, retryable bool) {
	writeJSON(w, status, errorResponse{Error: protocolError{Code: code, Message: message, Retryable: retryable}})
}

func nonNegativeIntQuery(r *http.Request, name string) (int, error) {
	raw := strings.TrimSpace(r.URL.Query().Get(name))
	if raw == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("%s must be non-negative", name)
	}
	return n, nil
}

func writeSSE(w http.ResponseWriter, event EventEnvelope) error {
	data, err := json.Marshal(event)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(w, "id: %d\n", event.Seq); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(w, "event: %s\n", event.Type); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(w, "data: %s\n\n", data); err != nil {
		return err
	}
	return nil
}

func errorFor(err error) protocolError {
	code := "internal"
	if errors.Is(err, context.Canceled) {
		code = "canceled"
	}
	return protocolError{Code: code, Message: err.Error(), Retryable: false}
}

type runPermission struct {
	server *Server
	run    *run
}

func (p runPermission) Decide(ctx context.Context, req glue.PermissionRequest) (glue.PermissionDecision, error) {
	return p.server.decidePermission(ctx, p.run, req)
}

func (s *Server) decidePermission(ctx context.Context, run *run, req glue.PermissionRequest) (glue.PermissionDecision, error) {
	if decision, handled, err := s.applyPermissionPolicy(ctx, run, req); err != nil || handled {
		return decision, err
	}
	if decision, ok := s.cachedPermission(run, req); ok {
		return decision, nil
	}

	var permissionID string
	var pending *pendingPermission
	for {
		permissionID = s.newID("perm")
		pending = &pendingPermission{
			id:   permissionID,
			done: make(chan glue.PermissionDecision, 1),
		}
		if run.addPermission(pending) {
			break
		}
	}

	expiresAt := s.now().UTC().Add(s.permissionTimeout)
	run.emit("permission_request", permissionRequestPayload{
		PermissionID: permissionID,
		Request:      req,
		ExpiresAt:    expiresAt,
	})

	timer := time.NewTimer(s.permissionTimeout)
	defer timer.Stop()
	select {
	case decision := <-pending.done:
		if err := s.rememberPermission(run, req, decision); err != nil {
			return glue.PermissionDecision{}, err
		}
		return decision, nil
	case <-timer.C:
		expired, err := run.expirePermission(permissionID, pending)
		if err != nil {
			return glue.PermissionDecision{}, err
		}
		if !expired {
			decision := <-pending.done
			if err := s.rememberPermission(run, req, decision); err != nil {
				return glue.PermissionDecision{}, err
			}
			return decision, nil
		}
		return glue.PermissionDecision{Allow: false, Reason: "permission denied: daemon permission request timed out"}, nil
	case <-ctx.Done():
		expired, err := run.expirePermission(permissionID, pending)
		if err != nil {
			return glue.PermissionDecision{}, err
		}
		if !expired {
			decision := <-pending.done
			if err := s.rememberPermission(run, req, decision); err != nil {
				return glue.PermissionDecision{}, err
			}
			return decision, nil
		}
		return glue.PermissionDecision{}, ctx.Err()
	}
}

func (s *Server) applyPermissionPolicy(ctx context.Context, run *run, req glue.PermissionRequest) (glue.PermissionDecision, bool, error) {
	if s.permissionPolicy == nil {
		return glue.PermissionDecision{}, false, nil
	}
	info := PermissionContext{}
	if run != nil {
		info.RunID = run.id
		info.SessionID = run.sessionID
		info.ClientID = run.clientID
	}
	if info.SessionID == "" {
		info.SessionID = req.SessionID
	}
	policyDecision, err := s.permissionPolicy.DecidePermission(ctx, info, req)
	if err != nil {
		return glue.PermissionDecision{}, true, err
	}
	rule := strings.TrimSpace(policyDecision.Rule)
	if rule == "" {
		rule = "policy"
	}
	switch policyDecision.Action {
	case PermissionPolicyPrompt:
		return glue.PermissionDecision{}, false, nil
	case PermissionPolicyAllow:
		if run != nil {
			run.emit("permission_auto", map[string]any{"tool": req.Tool, "target": req.Target, "decision": jobs.DecisionAllow, "rule": rule})
		}
		return glue.PermissionDecision{
			Allow:       true,
			Reason:      policyDecision.Reason,
			RememberFor: policyDecision.RememberFor,
		}, true, nil
	case PermissionPolicyDeny:
		if run != nil {
			run.emit("permission_auto", map[string]any{"tool": req.Tool, "target": req.Target, "decision": jobs.DecisionDeny, "rule": rule})
		}
		reason := strings.TrimSpace(policyDecision.Reason)
		if reason == "" {
			reason = "permission denied by daemon policy"
		}
		return glue.PermissionDecision{Allow: false, Reason: reason}, true, nil
	default:
		return glue.PermissionDecision{}, true, fmt.Errorf("daemon: invalid permission policy action %d", policyDecision.Action)
	}
}

func (s *Server) cachedPermission(run *run, req glue.PermissionRequest) (glue.PermissionDecision, bool) {
	sessionKey := permissionSessionKey(run, req)
	targetKey := permissionTargetKey(run, req)
	foreverKey := permissionForeverKey(run, req)
	s.permMu.Lock()
	defer s.permMu.Unlock()
	if _, ok := s.foreverAllows[foreverKey]; ok {
		return glue.PermissionDecision{Allow: true, RememberFor: glue.RememberForever}, true
	}
	if _, ok := s.sessionAllows[sessionKey]; ok {
		return glue.PermissionDecision{Allow: true, RememberFor: glue.RememberSession}, true
	}
	if _, ok := s.targetAllows[targetKey]; ok {
		return glue.PermissionDecision{Allow: true, RememberFor: glue.RememberSessionTarget}, true
	}
	return glue.PermissionDecision{}, false
}

func (s *Server) rememberPermission(run *run, req glue.PermissionRequest, decision glue.PermissionDecision) error {
	if !decision.Allow {
		return nil
	}
	s.permMu.Lock()
	defer s.permMu.Unlock()
	switch decision.RememberFor {
	case glue.RememberSession:
		grant := permissionGrantFor(run, req, decision.RememberFor, s.now())
		s.sessionAllows[permissionSessionKey(run, req)] = grant
	case glue.RememberSessionTarget:
		grant := permissionGrantFor(run, req, decision.RememberFor, s.now())
		s.targetAllows[permissionTargetKey(run, req)] = grant
	case glue.RememberForever:
		grant := permissionGrantFor(run, req, decision.RememberFor, s.now())
		s.foreverAllows[permissionForeverKey(run, req)] = grant
	default:
		return nil
	}
	return s.persistPermissionGrantsLocked()
}

func (s *Server) loadPermissionGrants(grants []PermissionGrant) {
	s.permMu.Lock()
	defer s.permMu.Unlock()
	for _, grant := range grants {
		grant = normalizePermissionGrant(grant)
		if grant.ID == "" || grant.Owner == "" || grant.Tool == "" || grant.Action == "" {
			continue
		}
		switch grant.Scope {
		case "session":
			if grant.SessionID != "" {
				s.sessionAllows[permissionSessionKeyFromGrant(grant)] = grant
			}
		case "session_target":
			if grant.SessionID != "" {
				s.targetAllows[permissionTargetKeyFromGrant(grant)] = grant
			}
		case "forever":
			s.foreverAllows[permissionForeverKeyFromGrant(grant)] = grant
		}
	}
}

func (s *Server) permissionGrants() []PermissionGrant {
	s.permMu.Lock()
	defer s.permMu.Unlock()
	return s.permissionGrantsLocked()
}

func (s *Server) permissionGrantsLocked() []PermissionGrant {
	out := make([]PermissionGrant, 0, len(s.sessionAllows)+len(s.targetAllows)+len(s.foreverAllows))
	for _, grant := range s.sessionAllows {
		out = append(out, grant)
	}
	for _, grant := range s.targetAllows {
		out = append(out, grant)
	}
	for _, grant := range s.foreverAllows {
		out = append(out, grant)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out
}

func (s *Server) forgetPermissionGrant(id string) (PermissionGrant, bool, error) {
	s.permMu.Lock()
	defer s.permMu.Unlock()
	for key, grant := range s.sessionAllows {
		if grant.ID == id {
			delete(s.sessionAllows, key)
			return grant, true, s.persistPermissionGrantsLocked()
		}
	}
	for key, grant := range s.targetAllows {
		if grant.ID == id {
			delete(s.targetAllows, key)
			return grant, true, s.persistPermissionGrantsLocked()
		}
	}
	for key, grant := range s.foreverAllows {
		if grant.ID == id {
			delete(s.foreverAllows, key)
			return grant, true, s.persistPermissionGrantsLocked()
		}
	}
	return PermissionGrant{}, false, nil
}

func (s *Server) persistPermissionGrantsLocked() error {
	if s.permissionStore == nil {
		return nil
	}
	return s.permissionStore.SavePermissionGrants(s.permissionGrantsLocked())
}

func permissionGrantFor(run *run, req glue.PermissionRequest, scope glue.RememberScope, now time.Time) PermissionGrant {
	grant := PermissionGrant{
		Scope:     rememberScopeString(scope),
		Owner:     permissionOwnerKey(run, req),
		SessionID: strings.TrimSpace(req.SessionID),
		Tool:      strings.TrimSpace(req.Tool),
		Action:    strings.TrimSpace(req.Action),
		Target:    strings.TrimSpace(req.Target),
		CreatedAt: now.UTC(),
	}
	if run != nil {
		grant.ClientID = strings.TrimSpace(run.clientID)
		if grant.SessionID == "" {
			grant.SessionID = strings.TrimSpace(run.sessionID)
		}
	}
	grant.ID = permissionGrantID(grant)
	return grant
}

func normalizePermissionGrant(grant PermissionGrant) PermissionGrant {
	grant.Scope = strings.TrimSpace(grant.Scope)
	grant.Owner = strings.TrimSpace(grant.Owner)
	grant.ClientID = strings.TrimSpace(grant.ClientID)
	grant.SessionID = strings.TrimSpace(grant.SessionID)
	grant.Tool = strings.TrimSpace(grant.Tool)
	grant.Action = strings.TrimSpace(grant.Action)
	grant.Target = strings.TrimSpace(grant.Target)
	if grant.ID == "" {
		grant.ID = permissionGrantID(grant)
	}
	return grant
}

func permissionGrantID(grant PermissionGrant) string {
	var key string
	switch grant.Scope {
	case "session":
		key = grant.Scope + "\x00" + permissionSessionKeyFromGrant(grant)
	case "session_target":
		key = grant.Scope + "\x00" + permissionTargetKeyFromGrant(grant)
	case "forever":
		key = grant.Scope + "\x00" + permissionForeverKeyFromGrant(grant)
	default:
		key = grant.Scope + "\x00" + grant.Owner + "\x00" + grant.SessionID + "\x00" + grant.Tool + "\x00" + grant.Action + "\x00" + grant.Target
	}
	sum := sha256.Sum256([]byte(key))
	return "grant_" + hex.EncodeToString(sum[:8])
}

func rememberScopeString(scope glue.RememberScope) string {
	switch scope {
	case glue.RememberSession:
		return "session"
	case glue.RememberSessionTarget:
		return "session_target"
	case glue.RememberForever:
		return "forever"
	default:
		return "never"
	}
}

func permissionSessionKey(run *run, req glue.PermissionRequest) string {
	return permissionOwnerKey(run, req) + "\x00" + req.SessionID + "\x00" + req.Tool + "\x00" + req.Action
}

func permissionTargetKey(run *run, req glue.PermissionRequest) string {
	return permissionSessionKey(run, req) + "\x00" + req.Target
}

func permissionForeverKey(run *run, req glue.PermissionRequest) string {
	return permissionOwnerKey(run, req) + "\x00" + req.Tool + "\x00" + req.Action + "\x00" + req.Target
}

func permissionSessionKeyFromGrant(grant PermissionGrant) string {
	return grant.Owner + "\x00" + grant.SessionID + "\x00" + grant.Tool + "\x00" + grant.Action
}

func permissionTargetKeyFromGrant(grant PermissionGrant) string {
	return permissionSessionKeyFromGrant(grant) + "\x00" + grant.Target
}

func permissionForeverKeyFromGrant(grant PermissionGrant) string {
	return grant.Owner + "\x00" + grant.Tool + "\x00" + grant.Action + "\x00" + grant.Target
}

func permissionOwnerKey(run *run, req glue.PermissionRequest) string {
	if run != nil && strings.TrimSpace(run.clientID) != "" {
		return "client:" + strings.TrimSpace(run.clientID)
	}
	if run != nil && strings.TrimSpace(run.sessionID) != "" {
		return "session:" + strings.TrimSpace(run.sessionID)
	}
	return "session:" + strings.TrimSpace(req.SessionID)
}

func parseRememberScope(raw string) (glue.RememberScope, bool) {
	switch strings.TrimSpace(raw) {
	case "", "never":
		return glue.RememberNever, true
	case "session":
		return glue.RememberSession, true
	case "session_target":
		return glue.RememberSessionTarget, true
	case "forever":
		return glue.RememberForever, true
	default:
		return glue.RememberNever, false
	}
}

func randomID(prefix string) string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%s_%d", prefix, time.Now().UnixNano())
	}
	return prefix + "_" + hex.EncodeToString(b[:])
}
