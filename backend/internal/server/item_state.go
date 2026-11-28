package server

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"sort"
	"time"

	"marketplace/internal/metrics"
	"marketplace/internal/semver"
)

// Lock, unlock and the release of a gated change all change the published
// tree without touching the item's text: a lock takes a skill or agent out of
// git, an unlock or a release puts it (back) in. Claude Code only pulls a
// plugin again when its version changes, so each of these bumps the plugin
// version in the same transaction as the state change. Otherwise every client
// that installed the version before would keep the locked (possibly harmful)
// item, or never receive the released one.
//
// Bump kinds follow the README rules for what the change means to a client: a
// lock removes an item (major, like a delete), an unlock adds one back (major,
// like an add), and a release publishes the content of an edit (patch).

// itemStateChange runs change in one transaction that holds the row lock of
// the skill or agent and then of its plugin, and, when change reports that it
// changed something, bumps the plugin version by kind in that transaction too.
//
// The item row is locked before the plugin row because that is the order the
// content writes take them (they write the item, then bump the plugin), so the
// two cannot deadlock. The version is read after the plugin row lock, never
// taken from a plugin loaded earlier: every other writer that holds that lock
// has committed by then, so two bumps cannot produce the same version or move
// it backwards.
//
// It returns the id of the plugin that holds the item now (the item may have
// been moved since the caller loaded it) and whether change applied. A missing
// item is no error: changed is false. When changed is false nothing commits.
func (a *App) itemStateChange(ctx context.Context, kind, itemID string, bump semver.BumpKind,
	change func(tx *sql.Tx) (bool, error)) (pluginID string, changed bool, err error) {
	tx, err := a.DB.BeginTx(ctx, nil)
	if err != nil {
		return "", false, err
	}
	defer func() { _ = tx.Rollback() }()

	err = tx.QueryRowContext(ctx,
		`SELECT plugin_id FROM `+auditTable(kind)+` WHERE id = $1 FOR UPDATE`, itemID).Scan(&pluginID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if err := lockPluginRow(ctx, tx, pluginID); err != nil {
		return "", false, err
	}
	changed, err = change(tx)
	if err != nil || !changed {
		return pluginID, false, err
	}
	if err := a.bumpLockedPluginVersion(ctx, tx, pluginID, bump); err != nil {
		return "", false, err
	}
	if err := tx.Commit(); err != nil {
		return "", false, err
	}
	return pluginID, true, nil
}

// bumpLockedPluginVersion bumps the version of a plugin whose row tx already
// holds locked, starting from the version stored now.
func (a *App) bumpLockedPluginVersion(ctx context.Context, tx *sql.Tx, pluginID string, bump semver.BumpKind) error {
	cur := Plugin{ID: pluginID}
	if err := tx.QueryRowContext(ctx, `SELECT version FROM plugins WHERE id = $1`, pluginID).Scan(&cur.Version); err != nil {
		return err
	}
	return a.bumpAndPersistPluginVersion(ctx, tx, &cur, bump)
}

// bumpPluginsLocked locks each plugin row and bumps its version by kind, in a
// stable order so two such transactions cannot deadlock on each other.
func (a *App) bumpPluginsLocked(ctx context.Context, tx *sql.Tx, pluginIDs []string, bump semver.BumpKind) error {
	ids := append([]string(nil), pluginIDs...)
	sort.Strings(ids)
	for _, id := range ids {
		if err := lockPluginRow(ctx, tx, id); err != nil {
			return err
		}
		if err := a.bumpLockedPluginVersion(ctx, tx, id, bump); err != nil {
			return err
		}
	}
	return nil
}

// errPluginGone stops a render whose plugin was soft-deleted meanwhile.
var errPluginGone = errors.New("plugin is gone")

// livePluginByID loads an active plugin by id; nil when it is missing or
// soft-deleted.
func (a *App) livePluginByID(ctx context.Context, pluginID string) (*Plugin, error) {
	plugins, err := a.queryPlugins(ctx, `WHERE p.id = $1 AND p.deleted_at IS NULL`, pluginID)
	if err != nil || len(plugins) == 0 {
		return nil, err
	}
	return &plugins[0], nil
}

// materializePluginByID re-materializes a plugin as it is in the database now,
// so the rendered plugin.json carries the version just bumped and the current
// metadata, not those of a plugin loaded before the change. The plugin row is
// read again inside each render, under the publish lock: two state changes of
// one plugin can commit in one order and reach the publish lock in the other,
// and the later render must not put the older version back. It returns the
// plugin as last rendered; a soft-deleted or missing plugin is skipped
// (nil, nil). Detached from the caller's context, like
// materializePluginDetached: the database change is already committed.
func (a *App) materializePluginByID(pluginID string) (*Plugin, error) {
	ctx, cancel := context.WithTimeout(context.Background(), materializeTimeout)
	defer cancel()
	p, err := a.livePluginByID(ctx, pluginID)
	if err != nil || p == nil {
		return nil, err
	}
	render := func(work, prev string) error {
		fresh, err := a.livePluginByID(ctx, pluginID)
		if err != nil {
			return err
		}
		if fresh == nil {
			return errPluginGone
		}
		p = fresh
		return a.renderPluginInto(ctx, fresh, work, prev)
	}
	start := time.Now()
	err = a.publishWorkTree(ctx, p.Name, render)
	metrics.GitMaterializeDuration.Observe(time.Since(start).Seconds())
	metrics.GitMaterializeTotal.WithLabelValues(metrics.ResultLabel(err)).Inc()
	if errors.Is(err, errPluginGone) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if a.ExternalSync != nil {
		if err := a.ExternalSync.pushPlugin(ctx, p.Name, render); err != nil && !errors.Is(err, errPluginGone) {
			log.Printf("WARN: external git sync %q: %v", p.Name, err)
		}
	}
	return p, nil
}

// rowsChanged turns an Exec result into "did it change a row".
func rowsChanged(res sql.Result, err error) (bool, error) {
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}
