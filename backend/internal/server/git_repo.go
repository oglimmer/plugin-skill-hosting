package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/sosedoff/gitkit"

	"marketplace/internal/metrics"
)

// gitCredentialURLRe matches the userinfo segment of an HTTP(S) URL so we can
// scrub it from log lines and error messages.
var gitCredentialURLRe = regexp.MustCompile(`(https?://)[^/\s@]+@`)

func scrubGitCredentials(s string) string {
	return gitCredentialURLRe.ReplaceAllString(s, "${1}REDACTED@")
}

// PluginManifestSchemaURL points at the SchemaStore manifest for the
// claude-code plugin.json file. Embedded as "$schema" so editors can
// validate and autocomplete the generated manifest.
const PluginManifestSchemaURL = "https://json.schemastore.org/claude-code-plugin-manifest.json"

type pluginManifest struct {
	Schema      string             `json:"$schema,omitempty"`
	Name        string             `json:"name"`
	DisplayName string             `json:"displayName,omitempty"`
	Description string             `json:"description,omitempty"`
	Version     string             `json:"version,omitempty"`
	Author      *marketplaceAuthor `json:"author,omitempty"`
	Homepage    string             `json:"homepage,omitempty"`
	License     string             `json:"license,omitempty"`
	Keywords    []string           `json:"keywords,omitempty"`
	Repository  string             `json:"repository,omitempty"`
	UserConfig  json.RawMessage    `json:"userConfig,omitempty"`
	Types       string             `json:"types,omitempty"`
}

func (a *App) repoPath(name string) string {
	return filepath.Join(a.Cfg.DataDir, "repos", name+".git")
}

// pluginRepoURL returns the public clone URL for a plugin's git repo,
// without any embedded auth token. Used in generated plugin.json manifests
// so the manifest stays user-agnostic and safe to commit.
func (a *App) pluginRepoURL(name string) string {
	base := strings.TrimRight(a.Cfg.PublicBaseURL, "/")
	if base == "" {
		return ""
	}
	return base + "/git/" + name + ".git"
}

func (a *App) workPath(name string) string {
	return filepath.Join(a.Cfg.DataDir, "work", name)
}

func runGit(ctx context.Context, dir string, args ...string) (string, error) {
	return runGitInternal(ctx, dir, nil, args...)
}

// runGitRedacted is like runGit but treats args as containing credentials:
// the error message uses redactedArgs in place of args and the git stderr
// is scrubbed before being returned.
func runGitRedacted(ctx context.Context, dir string, redactedArgs []string, args ...string) (string, error) {
	return runGitInternal(ctx, dir, redactedArgs, args...)
}

// gitOpTimeout bounds any single git invocation so a hung clone/fetch/push
// (e.g. an unreachable external remote) can't block a request goroutine or
// shutdown forever, even when the caller's context never cancels on its own.
const gitOpTimeout = 2 * time.Minute

func runGitInternal(ctx context.Context, dir string, redactedArgs []string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, gitOpTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=marketplace",
		"GIT_AUTHOR_EMAIL=marketplace@local",
		"GIT_COMMITTER_NAME=marketplace",
		"GIT_COMMITTER_EMAIL=marketplace@local",
		"GIT_TERMINAL_PROMPT=0",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		shown := args
		outStr := string(out)
		if redactedArgs != nil {
			shown = redactedArgs
			outStr = scrubGitCredentials(outStr)
		}
		return string(out), fmt.Errorf("git %s: %w: %s", strings.Join(shown, " "), err, outStr)
	}
	return string(out), nil
}

func (a *App) ensureBareRepo(ctx context.Context, name string) error {
	bare := a.repoPath(name)
	if _, err := os.Stat(filepath.Join(bare, "HEAD")); err == nil {
		return nil
	}
	if err := os.MkdirAll(bare, 0o755); err != nil {
		return err
	}
	if _, err := runGit(ctx, "", "init", "--bare", "-b", "main", bare); err != nil {
		return err
	}
	return configureBareRepo(ctx, bare)
}

// configureBareRepo sets the config every served bare repo carries.
func configureBareRepo(ctx context.Context, bare string) error {
	if _, err := runGit(ctx, bare, "config", "http.receivepack", "false"); err != nil {
		return err
	}
	if _, err := runGit(ctx, bare, "config", "http.uploadpack", "true"); err != nil {
		return err
	}
	return hardenBareRepo(ctx, bare)
}

// bareRepoHardening is the receive-side config every served bare repo
// carries. The HTTP handler already refuses every push, so this is defence in
// depth: should a push ever reach a repo by some other route, it still cannot
// rewrite or delete published history. The server's own publish is a plain
// fast-forward of main and never deletes a ref, so it is unaffected.
var bareRepoHardening = [][2]string{
	{"receive.denyNonFastForwards", "true"},
	{"receive.denyDeletes", "true"},
}

func hardenBareRepo(ctx context.Context, bare string) error {
	for _, kv := range bareRepoHardening {
		if _, err := runGit(ctx, bare, "config", kv[0], kv[1]); err != nil {
			return err
		}
	}
	return nil
}

// hardenExistingBareRepos applies bareRepoHardening to every bare repo already
// under <DataDir>/repos. ensureBareRepo only configures repos it creates, so
// repos created before the hardening existed would otherwise never get it.
// Running once at startup keeps the per-publish path free of extra git calls;
// setting a config value is idempotent, so repeating it is harmless.
func (a *App) hardenExistingBareRepos(ctx context.Context) {
	reposDir := filepath.Join(a.Cfg.DataDir, "repos")
	entries, err := os.ReadDir(reposDir)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			log.Printf("harden bare repos: %v", err)
		}
		return
	}
	for _, e := range entries {
		if !e.IsDir() || !strings.HasSuffix(e.Name(), ".git") {
			continue
		}
		bare := filepath.Join(reposDir, e.Name())
		if _, err := os.Stat(filepath.Join(bare, "HEAD")); err != nil {
			continue
		}
		if err := hardenBareRepo(ctx, bare); err != nil {
			log.Printf("harden bare repo %s: %v", e.Name(), err)
		}
	}
}

// ensureWorkTree makes sure a plugin has a work tree wired to its bare repo
// and seeded onto the published tip whenever that tip exists.
//
// Seeding is what keeps published history durable: without it a re-created
// work tree starts from a fresh root commit, and a non-force push is rejected
// (or, historically, a force-push would orphan every commit clients have
// already fetched or pinned). The work tree is disposable state (a pod restart
// or a lost volume is enough to remove it), so this path is routine rather
// than exceptional.
//
// Seeding runs on every call — not only when the work tree is first created —
// so a half-finished init (ls-remote/fetch/reset failed after git init) or a
// work tree that drifted from bare recovers on the next materialize instead of
// wedging on a permanent non-fast-forward push.
//
// If /data itself is ephemeral (helm: persistence disabled + rematerialize on
// startup) the bare repo dies alongside the work tree and there is nothing to
// seed from — history genuinely restarts there, and that mode should not be
// presented as offering durable git history.
func (a *App) ensureWorkTree(ctx context.Context, name string) error {
	work := a.workPath(name)
	bare := a.repoPath(name)

	if _, err := os.Stat(filepath.Join(work, ".git")); err != nil {
		if err := a.initWorkTree(ctx, work, bare); err != nil {
			return err
		}
	} else if err := a.ensureWorkTreeOrigin(ctx, work, bare); err != nil {
		return err
	}

	return a.seedWorkTreeFromBare(ctx, work, bare)
}

// initWorkTree creates a fresh work tree with origin pointing at the bare repo.
// On any failure after partial creation the directory is removed so the next
// call can start clean instead of treating a broken tree as ready.
func (a *App) initWorkTree(ctx context.Context, work, bare string) error {
	if err := os.MkdirAll(work, 0o755); err != nil {
		return err
	}
	if _, err := runGit(ctx, work, "init", "-b", "main"); err != nil {
		_ = os.RemoveAll(work)
		return err
	}
	if _, err := runGit(ctx, work, "remote", "add", "origin", bare); err != nil {
		_ = os.RemoveAll(work)
		return err
	}
	return nil
}

// ensureWorkTreeOrigin makes sure origin points at the bare path. Uses set-url
// when the remote already exists (normal case) and falls back to add.
func (a *App) ensureWorkTreeOrigin(ctx context.Context, work, bare string) error {
	if _, err := runGit(ctx, work, "remote", "set-url", "origin", bare); err == nil {
		return nil
	}
	if _, err := runGit(ctx, work, "remote", "add", "origin", bare); err != nil {
		return err
	}
	return nil
}

// seedWorkTreeFromBare resets the work tree onto the bare repo's main tip when
// that ref exists. No-ops on a brand-new bare repo with no history so the first
// commit is still a legitimate root.
func (a *App) seedWorkTreeFromBare(ctx context.Context, work, bare string) error {
	// ls-remote separates "no history yet" (exit 0, empty output) from a real
	// git failure (non-zero exit), which rev-parse on a missing ref does not.
	out, err := runGit(ctx, work, "ls-remote", "--heads", bare, "main")
	if err != nil {
		return err
	}
	if strings.TrimSpace(out) == "" {
		return nil
	}
	if _, err := runGit(ctx, work, "fetch", "origin", "main"); err != nil {
		return err
	}
	// DB is the source of truth for file content; materialize always wipe+renders
	// after this, so a hard reset only repositions the branch tip. It recovers
	// unborn main, incomplete seeds, and diverged local commits alike.
	if _, err := runGit(ctx, work, "reset", "--hard", "FETCH_HEAD"); err != nil {
		return err
	}
	return nil
}

// pluginMaterializeLock returns the per-plugin mutex used to serialize
// materialize and remove of that plugin's git state.
//
// Entries are never deleted, including on plugin removal: dropping one while a
// goroutine still holds it would hand the next caller a fresh mutex and lose
// the serialization exactly when it matters. The map is bounded by the number
// of distinct plugin names the process has seen, which is small enough that
// leaking a mutex per name is the cheaper trade.
func (a *App) pluginMaterializeLock(name string) *sync.Mutex {
	v, _ := a.materializeLocks.LoadOrStore(name, &sync.Mutex{})
	return v.(*sync.Mutex)
}

// parkedRepoPath is where a soft-deleted plugin's bare repo waits for a
// restore. It is keyed by the plugin's id, not its name: a new plugin may take
// the name meanwhile, and the parked history belongs to the deleted one. The
// directory is a sibling of <DataDir>/repos, so the /git handler, which only
// serves repos directly under <DataDir>/repos (gitReadOnlyFilter), can never
// reach it.
func (a *App) parkedRepoPath(pluginID string) string {
	return filepath.Join(a.Cfg.DataDir, "repos-deleted", pluginID+".git")
}

// parkableIDRe keeps a plugin id usable as one path segment. Ids are database
// UUIDs; anything else is not parked.
var parkableIDRe = regexp.MustCompile(`^[A-Za-z0-9-]{1,64}$`)

// removeRepo takes a soft-deleted plugin off every git surface: the internal
// repo is parked (parkInternalRepo) and the plugin is removed from the
// external mirror.
func (a *App) removeRepo(p *Plugin) {
	if err := a.parkInternalRepo(p.ID, p.Name); err != nil {
		log.Printf("WARN: remove internal git repo %q: %v", p.Name, err)
	}
	if err := a.syncExternalDeletePlugin(context.Background(), p.Name); err != nil {
		log.Printf("WARN: external git delete %q: %v", p.Name, err)
	}
}

// parkInternalRepo stops serving a soft-deleted plugin's repo but keeps its
// history: the bare repo moves to parkedRepoPath, and a restore moves it back
// (unparkInternalRepo), so the restored state is a fast-forward of what
// clients already cloned. Wiping it instead made the restore start a new root
// commit, and every existing clone then failed to pull. The work tree is
// removed; it is re-seeded from the bare repo on the next materialize.
//
// Whatever cannot be parked is removed, as before: a soft-deleted plugin must
// not stay cloneable.
func (a *App) parkInternalRepo(pluginID, name string) error {
	mu := a.pluginMaterializeLock(name)
	mu.Lock()
	defer mu.Unlock()

	var errs []error
	bare := a.repoPath(name)
	if _, err := os.Stat(filepath.Join(bare, "HEAD")); err == nil {
		if err := a.moveBareRepoAside(bare, pluginID); err != nil {
			log.Printf("WARN: plugin %q: could not keep its git history for a restore: %v", name, err)
			errs = append(errs, err)
		}
	}
	if err := os.RemoveAll(bare); err != nil {
		errs = append(errs, err)
	}
	if err := os.RemoveAll(a.workPath(name)); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func (a *App) moveBareRepoAside(bare, pluginID string) error {
	if !parkableIDRe.MatchString(pluginID) {
		return fmt.Errorf("plugin id %q cannot name a directory", pluginID)
	}
	dst := a.parkedRepoPath(pluginID)
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	// An older parked copy of the same plugin is superseded: the repo being
	// parked now is what clients saw last.
	if err := os.RemoveAll(dst); err != nil {
		return err
	}
	return os.Rename(bare, dst)
}

// unparkInternalRepo moves a restored plugin's parked repo back to
// <DataDir>/repos/<name>.git, so the restore's materialize commits on top of
// the old history. It reports whether it did. Nothing parked (a delete from
// before parking existed, or a data dir that does not persist) is no error:
// the materialize then starts a new repo, as restores always did. A repo that
// already exists under the name is never overwritten; the parked history then
// stays where it is and the restore goes on without it.
func (a *App) unparkInternalRepo(ctx context.Context, pluginID, name string) (bool, error) {
	if !parkableIDRe.MatchString(pluginID) {
		return false, nil
	}
	mu := a.pluginMaterializeLock(name)
	mu.Lock()
	defer mu.Unlock()

	parked := a.parkedRepoPath(pluginID)
	if _, err := os.Stat(filepath.Join(parked, "HEAD")); err != nil {
		return false, nil
	}
	bare := a.repoPath(name)
	if _, err := os.Stat(filepath.Join(bare, "HEAD")); err == nil {
		log.Printf("WARN: restore plugin %q: a git repo already exists under that name; "+
			"its parked history stays at %s and the restore continues without it", name, parked)
		return false, nil
	}
	// No HEAD: at most a leftover of a half-created repo, nothing published.
	if err := os.RemoveAll(bare); err != nil {
		return false, err
	}
	if err := os.MkdirAll(filepath.Dir(bare), 0o755); err != nil {
		return false, err
	}
	if err := os.Rename(parked, bare); err != nil {
		return false, err
	}
	// A work tree left under the name would be reset onto the restored tip
	// anyway; removing it makes the next materialize start from that tip.
	if err := os.RemoveAll(a.workPath(name)); err != nil {
		return true, err
	}
	// Same config as every other served repo, also for one parked before a
	// setting was added (hardenExistingBareRepos only sees <DataDir>/repos).
	return true, configureBareRepo(ctx, bare)
}

func (a *App) materializePlugin(ctx context.Context, p *Plugin) error {
	start := time.Now()
	err := a.materializePluginInner(ctx, p)
	metrics.GitMaterializeDuration.Observe(time.Since(start).Seconds())
	metrics.GitMaterializeTotal.WithLabelValues(metrics.ResultLabel(err)).Inc()
	return err
}

// materializeTimeout bounds a single post-commit git rebuild. Generous because
// a rebuild runs several git ops (each already capped by gitOpTimeout) plus an
// optional external push; the cap only exists so the detached work can't run
// forever.
const materializeTimeout = 5 * time.Minute

// materializePluginDetached rebuilds a plugin's git repo on a context that is
// independent of the caller's request/MCP context. Use this for the
// materialization that happens AFTER a DB transaction commits: the DB change is
// already durable, so a client disconnect or tool-call timeout must not be able
// to abort the git rebuild and leave /git/... and marketplace.json diverged
// from the database. The bounded timeout still guarantees forward progress.
func (a *App) materializePluginDetached(p *Plugin) error {
	ctx, cancel := context.WithTimeout(context.Background(), materializeTimeout)
	defer cancel()
	return a.materializePlugin(ctx, p)
}

func (a *App) materializePluginInner(ctx context.Context, p *Plugin) error {
	if err := a.publishWorkTree(ctx, p.Name, func(work, prev string) error {
		return a.renderPluginInto(ctx, p, work, prev)
	}); err != nil {
		return err
	}
	return a.syncExternalPushPlugin(ctx, p)
}

// publishWorkTree runs the git half of a materialize under the plugin's lock:
// it makes sure the bare repo and a seeded work tree exist, lets render rewrite
// the emptied tree from the database, then commits and pushes.
//
// render receives the (emptied) work tree path and prev, a directory holding
// the tree as it was last published. It is called with the per-plugin lock
// held; it must be self-contained (no further git calls on the same plugin).
// prev exists so render can carry an item over unchanged instead of rendering
// it from the database — which is how audit-pending content stays unpublished.
func (a *App) publishWorkTree(ctx context.Context, name string, render func(work, prev string) error) error {
	mu := a.pluginMaterializeLock(name)
	mu.Lock()
	defer mu.Unlock()

	if err := a.ensureBareRepo(ctx, name); err != nil {
		return err
	}
	if err := a.ensureWorkTree(ctx, name); err != nil {
		return err
	}
	work := a.workPath(name)

	// The seeded work tree is the last published state. Move it aside rather
	// than deleting it, so render can read from it, then drop it.
	prev := work + ".prev"
	if err := moveWorkTreeAside(work, prev); err != nil {
		return err
	}
	defer os.RemoveAll(prev)
	if err := render(work, prev); err != nil {
		return err
	}

	if _, err := runGit(ctx, work, "add", "-A"); err != nil {
		return err
	}
	out, err := runGit(ctx, work, "status", "--porcelain")
	if err != nil {
		return err
	}
	switch {
	case strings.TrimSpace(out) != "":
		if _, err := runGit(ctx, work, "commit", "-m", "Update plugin contents"); err != nil {
			return err
		}
	case !workTreeHasCommit(ctx, work):
		// Nothing rendered and no history at all — there is nothing to publish.
		return nil
	}
	// Pushed even when the content was unchanged: bare main can be missing or
	// behind while the work tree still holds the content (a lost or partially
	// removed bare repo), and that state is otherwise unrecoverable — every
	// later materialize would short-circuit on the same clean status.
	//
	// Deliberately not --force. ensureWorkTree reseeds from bare every call and
	// materialize is serialized per plugin, so HEAD is bare's tip or a
	// descendant of it and legitimate pushes fast-forward. A rejection here
	// means something outside this process rewrote the bare tip (or a bug left
	// the work tree diverged mid-flight). Failing loudly surfaces that;
	// --force silently discarded published history instead.
	if _, err := runGit(ctx, work, "push", "origin", "HEAD:refs/heads/main"); err != nil {
		return err
	}
	return nil
}

// workTreeHasCommit reports whether the work tree has any commit on HEAD, i.e.
// whether there is a tip a push could publish.
func workTreeHasCommit(ctx context.Context, work string) bool {
	_, err := runGit(ctx, work, "rev-parse", "--verify", "HEAD")
	return err == nil
}

// renderPluginInto writes the full plugin file tree (manifest, skills,
// supporting files, agents, .mcp.json, hooks, README) into targetDir. The caller is responsible for
// emptying targetDir first if a clean slate is desired — renderPluginInto
// only creates and overwrites, it does not delete stale files.
//
// prevDir is the tree as it was last published, or "" when there is none. A
// skill or agent that is audit-pending (see audit_gate.go) is NOT rendered from
// the database: its last published files are copied from prevDir, and an item
// that was never published is left out. The pending flag is read from the same
// row as the content, so there is no window in which unchecked content can be
// rendered.
func (a *App) renderPluginInto(ctx context.Context, p *Plugin, targetDir, prevDir string) error {
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		return err
	}
	manifestDir := filepath.Join(targetDir, ".claude-plugin")
	if err := os.MkdirAll(manifestDir, 0o755); err != nil {
		return err
	}
	// Only approved hook text is rendered (see hooks.go). Loaded before the
	// manifest, which names a types file only once that file is published.
	hookFiles, err := queryHookFiles(ctx, a.DB, p.ID)
	if err != nil {
		return err
	}
	// The userConfig texts are read here, next to the hook files, rather than
	// taken from p: a caller may hold p from before an approve or withdraw
	// moved the snapshot, and plugin.json must match the rendered hooks.
	uc, err := loadHooksUserConfig(ctx, a.DB, p.ID)
	if err != nil {
		return err
	}
	mp := *p
	mp.UserConfig, mp.hooksApprovedUserConfig = json.RawMessage(uc.Live), uc.Approved
	manifest := a.manifestOf(&mp, hookFiles)
	mb, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(manifestDir, "plugin.json"), append(mb, '\n'), 0o644); err != nil {
		return err
	}

	skills, err := a.loadSkillsForPlugin(ctx, p.ID)
	if err != nil {
		return err
	}
	if len(skills) > 0 {
		skillsRoot := filepath.Join(targetDir, "skills")
		if err := os.MkdirAll(skillsRoot, 0o755); err != nil {
			return err
		}
		for _, s := range skills {
			// Locked skills are withdrawn from every git surface (internal repo
			// and the external mirror, which both render through here). They stay
			// in the DB and the web UI, just never get committed.
			if s.Locked {
				continue
			}
			// A skill whose stored extra frontmatter fails today's rules (a
			// "hooks" key saved before it was refused, say) is withdrawn the
			// same way. Nothing is carried over from prevDir either: the last
			// published copy may be the very content the rule exists to stop.
			extra, err := validateSkillExtraFrontmatter(s.ExtraFrontmatter)
			if err != nil {
				log.Printf("WARN: plugin %q skill %q withdrawn from git: %v", p.Name, s.Name, err)
				continue
			}
			s.ExtraFrontmatter = extra
			// Names are slug-validated on write; the name becomes a folder, so
			// a bad stored one withdraws only this skill.
			if !slugRe.MatchString(s.Name) {
				log.Printf("WARN: plugin %q skill %q withdrawn from git: invalid name", p.Name, s.Name)
				continue
			}
			dir := filepath.Join(skillsRoot, s.Name)
			if s.AuditPending {
				if prevDir != "" {
					if _, err := copyPublished(filepath.Join(prevDir, "skills", s.Name), dir); err != nil {
						return err
					}
				}
				continue
			}
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return err
			}
			content := buildSkillMarkdown(s)
			if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(content), 0o644); err != nil {
				return err
			}
			files, err := a.loadSkillFiles(ctx, s.ID)
			if err != nil {
				return err
			}
			if err := writeSkillFilesToWorkTree(p.Name, s.Name, dir, files); err != nil {
				return err
			}
		}
	}

	agents, err := a.loadAgentsForPlugin(ctx, p.ID)
	if err != nil {
		return err
	}
	if err := writeAgentsToWorkTree(targetDir, prevDir, agents); err != nil {
		return err
	}

	mcpServers, err := a.loadMCPServersForPlugin(ctx, p.ID)
	if err != nil {
		return err
	}
	if err := writeMCPJSONToWorkTree(targetDir, mcpServers); err != nil {
		return err
	}

	if err := writeHooksToWorkTree(targetDir, hookFiles); err != nil {
		return err
	}

	readme := fmt.Sprintf("# %s\n\n%s\n\nGenerated by self-hosted marketplace.\n", p.Name, p.Description)
	return os.WriteFile(filepath.Join(targetDir, "README.md"), []byte(readme), 0o644)
}

// moveWorkTreeAside empties work (keeping .git) by moving everything else into
// prev, which is created fresh. prev is a sibling of work, so the moves are
// cheap renames on the same file system.
func moveWorkTreeAside(work, prev string) error {
	entries, err := os.ReadDir(work)
	if err != nil {
		return err
	}
	if err := os.RemoveAll(prev); err != nil {
		return err
	}
	if err := os.MkdirAll(prev, 0o755); err != nil {
		return err
	}
	for _, e := range entries {
		if e.Name() == ".git" {
			continue
		}
		if err := os.Rename(filepath.Join(work, e.Name()), filepath.Join(prev, e.Name())); err != nil {
			return err
		}
	}
	return nil
}

// copyPublished copies a previously published file or directory tree from src
// to dst and reports whether src existed. Only regular files and directories
// are copied — the rendered tree never holds anything else.
func copyPublished(src, dst string) (bool, error) {
	info, err := os.Stat(src)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.IsDir() {
		return true, copyPublishedFile(src, dst)
	}
	err = filepath.WalkDir(src, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		if d.IsDir() {
			return os.MkdirAll(filepath.Join(dst, rel), 0o755)
		}
		if !d.Type().IsRegular() {
			return nil
		}
		return copyPublishedFile(path, filepath.Join(dst, rel))
	})
	return true, err
}

func copyPublishedFile(src, dst string) error {
	data, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	return os.WriteFile(dst, data, 0o644)
}

// writeSkillFilesToWorkTree writes a skill's supporting files under skillDir.
// A problem with the stored content of one file (a path that fails today's
// rules, a file and a folder on the same path, undecodable content) skips that
// file with a WARN instead of failing the render: one bad row must never stop
// the whole plugin from publishing, which would freeze every later edit, lock
// and withdraw of it. Errors of the work tree itself (disk full, permissions)
// still fail the render.
func writeSkillFilesToWorkTree(pluginName, skillName, skillDir string, files []SkillFile) error {
	paths := make([]string, len(files))
	for i, f := range files {
		paths[i] = f.Path
	}
	skips := skillFileRenderSkips(paths)
	for _, f := range files {
		if other, ok := skips[f.Path]; ok {
			log.Printf("WARN: plugin %q skill %q: file %q not published: it conflicts with %q (%s)",
				pluginName, skillName, f.Path, other, skillPathFileFolderReason)
			continue
		}
		if _, err := validateSkillFilePath(f.Path); err != nil {
			log.Printf("WARN: plugin %q skill %q: file %q not published: %v", pluginName, skillName, f.Path, err)
			continue
		}
		err := writeSkillFileToWorkTree(skillDir, f)
		var bad *skillFileContentError
		switch {
		case err == nil:
		case errors.As(err, &bad):
			log.Printf("WARN: plugin %q skill %q: file %q not published: %v", pluginName, skillName, f.Path, err)
		case errors.Is(err, syscall.ENOTDIR) || errors.Is(err, syscall.EISDIR):
			// The up-front check covers every clash of stored paths; this is
			// the last line should the tree still disagree with one path.
			log.Printf("WARN: plugin %q skill %q: file %q not published: %v", pluginName, skillName, f.Path, err)
		default:
			return err
		}
	}
	return nil
}

// skillFileContentError is a stored file whose content cannot be published.
type skillFileContentError struct{ err error }

func (e *skillFileContentError) Error() string { return e.err.Error() }
func (e *skillFileContentError) Unwrap() error { return e.err }

// writeSkillFileToWorkTree decodes a SkillFile (text or base64-binary) and
// writes it under skillDir at its relative path, creating intermediate dirs
// as needed. Path safety has already been enforced at upload time, but we
// re-anchor under skillDir here as a defence in depth.
func writeSkillFileToWorkTree(skillDir string, f SkillFile) error {
	rel := filepath.FromSlash(f.Path)
	full := filepath.Join(skillDir, rel)
	var data []byte
	if f.IsBinary {
		decoded, err := base64.StdEncoding.DecodeString(f.Content)
		if err != nil {
			return &skillFileContentError{fmt.Errorf("decode %s: %w", f.Path, err)}
		}
		data = decoded
	} else {
		data = []byte(f.Content)
	}
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		return err
	}
	return os.WriteFile(full, data, 0o644)
}

// buildSkillMarkdown renders skills/<name>/SKILL.md. name and description are
// written as proper YAML scalars: a description such as "Use when: …",
// "[beta] …" or "… #1 …" is not valid (or not the same text) as a plain
// scalar, and folding every kind of line break first keeps a description from
// starting a frontmatter key of its own. The extra frontmatter is expected to
// have passed validateSkillExtraFrontmatter.
func buildSkillMarkdown(s Skill) string {
	var b strings.Builder
	b.WriteString("---\n")
	b.WriteString("name: " + yamlScalar(s.Name) + "\n")
	b.WriteString("description: " + yamlScalar(foldWhitespace(s.Description)) + "\n")
	if extra := strings.TrimSpace(s.ExtraFrontmatter); extra != "" {
		b.WriteString(extra)
		b.WriteString("\n")
	}
	b.WriteString("---\n\n")
	body := s.Body
	if body == "" {
		body = "## " + s.Name + "\n\n" + s.Description + "\n"
	}
	if !strings.HasSuffix(body, "\n") {
		body += "\n"
	}
	b.WriteString(body)
	return b.String()
}

// RematerializeAll re-builds the git repo for every non-deleted plugin from
// the database. It is intended to be called in a background goroutine on
// startup when the data dir is ephemeral (REMATERIALIZE_ON_STARTUP=true).
func (a *App) RematerializeAll(ctx context.Context) {
	// Always flip readiness on the way out: a failure to list or rebuild must
	// not leave /readyz wedged at false until a restart. Individual plugin
	// failures are logged below; the process is still able to serve traffic.
	defer a.MarkReady()

	plugins, err := a.queryPlugins(ctx, `WHERE p.deleted_at IS NULL`)
	if err != nil {
		log.Printf("rematerialize: list plugins: %v", err)
		return
	}
	log.Printf("rematerialize: rebuilding %d plugin repo(s)", len(plugins))
	start := time.Now()
	for i := range plugins {
		if err := a.materializePlugin(ctx, &plugins[i]); err != nil {
			log.Printf("rematerialize: plugin %q: %v", plugins[i].Name, err)
		}
	}
	log.Printf("rematerialize: done in %s", time.Since(start).Round(time.Millisecond))
}

func (a *App) gitHandler() http.Handler {
	reposDir := filepath.Join(a.Cfg.DataDir, "repos")
	service := gitkit.New(gitkit.Config{
		Dir:        reposDir,
		AutoCreate: false,
		Auth:       false,
	})
	if err := service.Setup(); err != nil {
		panic(fmt.Sprintf("gitkit setup: %v", err))
	}
	a.hardenExistingBareRepos(context.Background())
	return http.StripPrefix("/git", gitReadOnlyFilter(service))
}

// gitInfoRefsRe and gitUploadPackRe are the only two paths a clone or fetch
// over git smart HTTP needs (protocol v0 and v2 alike; v2 only adds a
// Git-Protocol header). The repo name follows the plugin slug rule, so the
// patterns admit no "/", ".", "%" or empty segment and nothing can point
// outside <DataDir>/repos.
var (
	gitInfoRefsRe   = regexp.MustCompile(`^/[a-z0-9][a-z0-9-]{1,62}[a-z0-9]\.git/info/refs$`)
	gitUploadPackRe = regexp.MustCompile(`^/[a-z0-9][a-z0-9-]{1,62}[a-z0-9]\.git/git-upload-pack$`)
)

// gitReadOnlyFilter lets only clone/fetch requests reach gitkit. gitkit runs
// git receive-pack itself for POST .../git-receive-pack and advertises it on
// info/refs, ignoring http.receivepack (only git http-backend honours that),
// and it joins the URL path onto its repo dir without cleaning it. So the
// allowlist here is what keeps the served repos read-only and confined to
// <DataDir>/repos. Both the decoded and the escaped path must match, so an
// encoded "..", "/" or other escape is refused rather than decoded later.
func gitReadOnlyFilter(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, raw := r.URL.Path, r.URL.EscapedPath()
		allowed := false
		switch r.Method {
		case http.MethodGet:
			allowed = gitInfoRefsRe.MatchString(p) && p == raw &&
				r.URL.RawQuery == "service=git-upload-pack"
		case http.MethodPost:
			allowed = gitUploadPackRe.MatchString(p) && p == raw && r.URL.RawQuery == ""
		}
		if allowed {
			next.ServeHTTP(w, r)
			return
		}
		if strings.Contains(raw, "receive-pack") || strings.Contains(r.URL.RawQuery, "receive-pack") {
			http.Error(w, "push is not supported; this repository is read-only", http.StatusForbidden)
			return
		}
		http.Error(w, "forbidden", http.StatusForbidden)
	})
}

// manifestOf builds the plugin.json a plugin publishes. hookFiles are its hook
// files: "types" is named only once that file is published, and while hooks
// are published the userConfig is the one approved with them
// (hooks_user_config.go). The internal repo and the external mirror both
// render through here.
func (a *App) manifestOf(p *Plugin, hookFiles []HookFile) pluginManifest {
	return pluginManifest{
		Schema:      PluginManifestSchemaURL,
		Name:        p.Name,
		DisplayName: p.DisplayName,
		Description: p.Description,
		Version:     p.Version,
		Author:      manifestAuthorOf(p),
		Homepage:    p.Homepage,
		License:     p.License,
		Keywords:    p.Keywords,
		Repository:  a.pluginRepoURL(p.Name),
		UserConfig:  userConfigRaw(hooksUserConfigOf(p).published(hookFiles)),
		Types:       publishedTypesPath(p.TypesPath, hookFiles),
	}
}
