// Package server hosts the App-coupled HTTP layer: handlers, middleware, and
// the data structures that flow between them. Everything in this package shares
// the *App receiver (cfg + db + optional oidc runtime).
package server

import (
	"database/sql"
	"encoding/json"
	"log"
	"net/http"
	"regexp"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-chi/chi/v5/middleware"

	"marketplace/internal/config"
	"marketplace/internal/email"
)

type App struct {
	Cfg  config.Config
	DB   *sql.DB
	OIDC *oidcRuntime // populated only when Cfg.AuthMode == "oidc"

	// ExternalSync mirrors marketplace state to a configured external git
	// repo (GitHub/GitLab/…) on every materialize/delete. nil when the
	// feature is disabled (Cfg.ExternalGitRemoteURL empty).
	ExternalSync *externalSync

	// Email sends outbound notifications (currently only skill-audit alerts).
	// Its zero value is "not configured" — Send is a no-op guarded by callers.
	Email email.Sender

	// auditRunning guards against overlapping audit sweeps: a manual trigger
	// while the scheduled sweep is in flight (or vice versa) is rejected.
	auditRunning atomic.Bool

	// ready gates the readiness probe. False while REMATERIALIZE_ON_STARTUP is
	// running; true otherwise. Use MarkReady/IsReady to access it.
	ready atomic.Bool

	// materializeLocks serializes materialize/remove of each plugin's git
	// work tree and bare repo. Keyed by plugin name; values are *sync.Mutex.
	// Without this, concurrent materializePluginDetached calls for the same
	// plugin can diverge work vs bare and (with non-force push) wedge forever.
	// Use pluginMaterializeLock to access it — see that function for why
	// entries are never removed.
	materializeLocks sync.Map

	// Audit gate bookkeeping (see audit_gate.go). auditAttempts maps an item
	// key to the time of its last check attempt, so the retry loop can space
	// attempts out. auditHoldAlerted holds the pending tokens admins were
	// already alerted about, so a held change alerts once, not on every retry.
	// Both are in-memory only: after a restart the worst case is one extra
	// attempt and one repeated alert.
	auditAttempts    sync.Map
	auditHoldAlerted sync.Map

	// onChangeAudits tracks the detached on-change audit goroutines, so
	// shutdown (and tests) can wait for an in-flight check and its git
	// rebuild instead of cutting it off halfway.
	onChangeAudits sync.WaitGroup

	// Hook scans (see hook_audit.go). hookAuditTimers holds the one waiting
	// scan per plugin id, so a burst of writes gets one scan. hookAuditRunning
	// marks plugin ids whose scan is waiting or in flight, for the UI.
	// hookAuditDelay overrides the wait (tests); zero means the default.
	hookAuditMu      sync.Mutex
	hookAuditTimers  map[string]*time.Timer
	hookAuditRunning sync.Map
	hookAuditDelay   time.Duration
}

// WaitOnChangeAudits blocks until every on-change audit that has started has
// finished, including the re-publish it may trigger.
func (a *App) WaitOnChangeAudits() { a.onChangeAudits.Wait() }

func (a *App) MarkReady()    { a.ready.Store(true) }
func (a *App) IsReady() bool { return a.ready.Load() }

// User account status values. The status column has a CHECK constraint on
// these exact strings — keep them in sync with migrations 0008 and 0013.
// 'deleted' is a soft-delete terminal state: the row is retained so plugins
// keep a valid owner, but the account is hidden from the directory and can't
// log in.
const (
	UserStatusApproved = "approved"
	UserStatusPending  = "pending"
	UserStatusRejected = "rejected"
	UserStatusDeleted  = "deleted"
)

// DefaultTheme is the palette a brand-new user gets; it matches the frontend's
// default and the `theme` column's SQL default.
const DefaultTheme = "light"

// validThemes is the server-side allowlist of UI themes. It must stay in sync
// with THEMES in frontend/src/theme.ts. Kept in the app layer (not a DB
// constraint) so adding a palette is a code change, not a migration.
var validThemes = map[string]bool{
	"light":    true,
	"dark":     true,
	"midnight": true,
	"sepia":    true,
	"contrast": true,
}

// isValidTheme reports whether t is a known theme id.
func isValidTheme(t string) bool { return validThemes[t] }

type User struct {
	ID        string    `json:"id"`
	Email     string    `json:"email"`
	Username  string    `json:"username"`
	APIToken  string    `json:"apiToken,omitempty"`
	Status    string    `json:"status"`
	IsAdmin   bool      `json:"isAdmin"`
	Theme     string    `json:"theme"`
	CreatedAt time.Time `json:"createdAt"`
	// TokenVersion is the user's current session-revocation counter. It is
	// stamped into issued JWTs as the "ver" claim and compared on each request;
	// it never leaves the backend, hence json:"-".
	TokenVersion int `json:"-"`
	// ViaAPIToken is set when this request signed in with the permanent API
	// token. On /api that token has plain-user rights only (see authMiddleware).
	ViaAPIToken bool `json:"-"`
}

type Plugin struct {
	ID          string   `json:"id"`
	OwnerID     string   `json:"ownerId"`
	OwnerName   string   `json:"ownerName,omitempty"`
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Version     string   `json:"version"`
	DisplayName string   `json:"displayName"`
	AuthorName  string   `json:"authorName"`
	AuthorEmail string   `json:"authorEmail"`
	AuthorURL   string   `json:"authorUrl"`
	Homepage    string   `json:"homepage"`
	License     string   `json:"license"`
	Keywords    []string `json:"keywords"`
	// UserConfig is the manifest's userConfig object (normalized JSON, "{}"
	// when the plugin has no options). See plugin_manifest.go.
	UserConfig json.RawMessage `json:"userConfig"`
	// UserConfigPendingHooksReview: the plugin has published hooks, so
	// plugin.json keeps the userConfig approved with them, and UserConfig
	// differs from it: the change waits for an admin to approve the hooks
	// again (hooks_user_config.go).
	UserConfigPendingHooksReview bool `json:"userConfigPendingHooksReview"`
	// hooksApprovedUserConfig is the userConfig approved with the hooks; nil
	// when never snapshotted.
	hooksApprovedUserConfig *string
	// TypesPath is the manifest's "types": a mod's .d.ts declarations, a
	// hook file ("./hooks/..."). '' when unset.
	TypesPath     string        `json:"types"`
	CreatedAt     time.Time     `json:"createdAt"`
	UpdatedAt     time.Time     `json:"updatedAt"`
	DeletedAt     *time.Time    `json:"deletedAt,omitempty"`
	DeletedBy     *string       `json:"deletedBy,omitempty"`
	DeletedByName *string       `json:"deletedByName,omitempty"`
	Skills        []Skill       `json:"skills,omitempty"`
	Agents        []Agent       `json:"agents,omitempty"`
	MCPServers    []MCPServer   `json:"mcpServers,omitempty"`
	Hooks         *HooksSummary `json:"hooks,omitempty"`
}

type Skill struct {
	ID               string     `json:"id"`
	PluginID         string     `json:"pluginId"`
	Name             string     `json:"name"`
	Description      string     `json:"description"`
	Body             string     `json:"body"`
	ExtraFrontmatter string     `json:"extraFrontmatter"`
	CreatedAt        time.Time  `json:"createdAt"`
	UpdatedAt        time.Time  `json:"updatedAt"`
	CreatedBy        *string    `json:"createdBy,omitempty"`
	CreatedByName    *string    `json:"createdByName,omitempty"`
	UpdatedBy        *string    `json:"updatedBy,omitempty"`
	UpdatedByName    *string    `json:"updatedByName,omitempty"`
	DeletedAt        *time.Time `json:"deletedAt,omitempty"`
	DeletedBy        *string    `json:"deletedBy,omitempty"`
	DeletedByName    *string    `json:"deletedByName,omitempty"`
	// Lock state. Locked is the convenience flag (LockedAt != nil); a locked
	// skill is withdrawn from git, the external mirror, and MCP but stays
	// visible in the web UI. LockSource is "admin" or "audit"; LockedBy/Name is
	// the admin who locked it (nil when the audit locked it automatically).
	Locked       bool       `json:"locked"`
	LockedAt     *time.Time `json:"lockedAt,omitempty"`
	LockedBy     *string    `json:"lockedBy,omitempty"`
	LockedByName *string    `json:"lockedByName,omitempty"`
	LockSource   *string    `json:"lockSource,omitempty"`
	LockReason   string     `json:"lockReason,omitempty"`
	// Audit gate state (see audit_gate.go). AuditPending means the current
	// content has not passed the security audit yet, so it is not published:
	// git still serves the last published copy. A non-empty AuditPendingError
	// means the last check attempt failed and the change is held.
	// AuditPendingToken is set exactly when AuditPending is: it names the
	// pending content and changes with every content change. An admin's
	// audit-approve must send it back, so the approve covers only the content
	// the admin reviewed.
	AuditPending      bool       `json:"auditPending"`
	AuditPendingAt    *time.Time `json:"auditPendingAt,omitempty"`
	AuditPendingError string     `json:"auditPendingError,omitempty"`
	AuditPendingToken string     `json:"auditPendingToken,omitempty"`
	// FrontmatterInvalid is computed on read: the stored extraFrontmatter fails
	// validateSkillExtraFrontmatter (typically a "hooks" key saved before that
	// was refused). Such a skill is withdrawn from git until it is edited;
	// FrontmatterError says why.
	FrontmatterInvalid bool   `json:"frontmatterInvalid,omitempty"`
	FrontmatterError   string `json:"frontmatterError,omitempty"`
	// FileConflicts is computed on read: supporting files the render leaves
	// out because another file of the skill needs that path to be a folder
	// ("ref" next to "ref/x.md", stored before such clashes were refused).
	FileConflicts []string `json:"fileConflicts,omitempty"`
}

type SkillVersion struct {
	ID               string    `json:"id"`
	SkillID          string    `json:"skillId"`
	Version          int       `json:"version"`
	Action           string    `json:"action"`
	Name             string    `json:"name"`
	Description      string    `json:"description"`
	Body             string    `json:"body"`
	ExtraFrontmatter string    `json:"extraFrontmatter"`
	EditedBy         *string   `json:"editedBy,omitempty"`
	EditedByName     *string   `json:"editedByName,omitempty"`
	EditedAt         time.Time `json:"editedAt"`
}

type ctxKey string

const ctxUserKey ctxKey = "user"

var (
	slugRe     = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,62}[a-z0-9]$`)
	usernameRe = regexp.MustCompile(`^[a-zA-Z0-9_-]{3,32}$`)
)

func currentUser(r *http.Request) *User {
	v, _ := r.Context().Value(ctxUserKey).(*User)
	return v
}

func writeJSON(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

// serverErr logs the underlying error tagged with the chi request ID, method,
// and route pattern, then responds with a generic 500 JSON body so internal
// detail doesn't leak to clients. Use this anywhere a 500 is returned because
// of an unexpected failure (DB, IO, encoding, …) — silent "db error" replies
// were the main reason intermittent PgBouncer / network errors couldn't be
// triaged from kubectl logs.
func serverErr(w http.ResponseWriter, r *http.Request, err error, publicMsg string) {
	log.Printf("ERROR reqID=%s %s %s: %s: %v",
		middleware.GetReqID(r.Context()), r.Method, r.URL.Path, publicMsg, err)
	writeErr(w, http.StatusInternalServerError, publicMsg)
}
