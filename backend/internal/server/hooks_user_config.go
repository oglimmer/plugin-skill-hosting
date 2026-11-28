package server

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
)

// userConfig is part of the reviewed hooks bundle. An approved hook can run a
// userConfig value (${user_config.KEY} in exec-form args, $CLAUDE_PLUGIN_OPTION_
// <KEY> in a script, a mod module's options filled with the defaults), so a
// default changed after the approval would change what the approved hook runs.
// While a plugin has published hooks, plugin.json therefore carries the
// userConfig the admin approved together with the hook files, and a different
// live userConfig leaves the hooks pending until an admin approves again.
// Without published hooks no hook can read the values, so the live userConfig
// is published at once, as before. See migrations/0026.
//
// Everything that publishes, digests or reports the userConfig goes through
// hooksUserConfig, so the rule lives in one place.

const (
	hooksUserConfigUnchanged = "unchanged"
	hooksUserConfigChanged   = "changed"
)

// hooksUserConfig holds the two userConfig texts of one plugin.
type hooksUserConfig struct {
	// Live is plugins.user_config: what the owner saved last.
	Live string
	// Approved is plugins.hooks_approved_user_config: the userConfig approved
	// together with the published hook files. nil when it was never
	// snapshotted (no hooks published since the last withdraw).
	Approved *string
}

// HooksUserConfigState is how the hooks review reports the userConfig.
type HooksUserConfigState struct {
	// Status: unchanged (the approve would publish the userConfig git already
	// has) or changed (the approve publishes a different userConfig).
	Status string `json:"status"`
	// Approved is the userConfig published with the hooks (JSON text), null
	// while no hooks are published.
	Approved *string `json:"approved"`
	// Live is the saved userConfig (JSON text), "{}" when there are no options.
	Live *string `json:"live"`
}

// storedUserConfig reads a stored userConfig column. The application writes
// normalized JSON (normalizeUserConfig), so the bytes are canonical; bad data
// reads as no options, the same way everywhere.
func storedUserConfig(s string) string {
	if !json.Valid([]byte(s)) {
		return "{}"
	}
	return s
}

func hooksUserConfigOf(p *Plugin) hooksUserConfig {
	return hooksUserConfig{Live: string(p.UserConfig), Approved: p.hooksApprovedUserConfig}
}

// loadHooksUserConfig reads a plugin's two userConfig texts. q is the DB or a
// transaction; in a transaction the caller holds the plugin row lock.
func loadHooksUserConfig(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...interface{}) *sql.Row
}, pluginID string) (hooksUserConfig, error) {
	var live string
	var approved sql.NullString
	if err := q.QueryRowContext(ctx,
		`SELECT user_config, hooks_approved_user_config FROM plugins WHERE id = $1`, pluginID).
		Scan(&live, &approved); err != nil {
		return hooksUserConfig{}, err
	}
	u := hooksUserConfig{Live: storedUserConfig(live)}
	if approved.Valid {
		s := storedUserConfig(approved.String)
		u.Approved = &s
	}
	return u, nil
}

// hooksPublished reports whether git holds any hook file: the "hooks are
// published" notion every userConfig rule keys on.
func hooksPublished(files []HookFile) bool {
	for _, f := range files {
		if f.approved != nil {
			return true
		}
	}
	return false
}

// published returns the userConfig plugin.json carries: the approved snapshot
// while hooks are published, else the live one. A published bundle without a
// snapshot only exists for rows older than the column (the migration fills
// them on boot); it publishes the live userConfig, as it did before.
func (u hooksUserConfig) published(files []HookFile) string {
	if hooksPublished(files) && u.Approved != nil {
		return *u.Approved
	}
	return u.Live
}

// pending reports a userConfig change that waits for the hooks review.
func (u hooksUserConfig) pending(files []HookFile) bool {
	return hooksPublished(files) && u.Approved != nil && *u.Approved != u.Live
}

// state is the review's view of the userConfig; nil for a plugin without
// hook files, which the hooks review does not cover.
func (u hooksUserConfig) state(files []HookFile) *HooksUserConfigState {
	if len(files) == 0 {
		return nil
	}
	live := u.Live
	st := &HooksUserConfigState{Status: hooksUserConfigUnchanged, Live: &live}
	cmp := "{}" // nothing published: an approve publishes the live options
	if hooksPublished(files) {
		pub := u.published(files)
		st.Approved = &pub
		cmp = pub
	}
	if cmp != live {
		st.Status = hooksUserConfigChanged
	}
	return st
}

// hooksBundlePending: a hook file or the userConfig waits for approval.
func hooksBundlePending(files []HookFile, u hooksUserConfig) bool {
	return hasPendingHook(files) || u.pending(files)
}

// hooksBundleDigest names a hook bundle together with the userConfig it is
// published with: hooksDigest of the files, then the userConfig text. A
// plugin without hook files has the plain (empty) files digest, so the
// userConfig of a plugin without hooks never touches the hooks state. The
// userConfig is length-prefixed after a NUL, which no file record starts
// with (paths are never empty and hold no NUL), so the encoding is
// unambiguous. The stored text is normalized, so its bytes are hashed as is.
func hooksBundleDigest(files []HookFile, userConfig string) string {
	if len(files) == 0 {
		return hooksDigest(files)
	}
	h := sha256.New()
	h.Write([]byte(hooksDigest(files)))
	fmt.Fprintf(h, "\x00U%d:", len(userConfig))
	h.Write([]byte(userConfig))
	return hex.EncodeToString(h.Sum(nil))
}
