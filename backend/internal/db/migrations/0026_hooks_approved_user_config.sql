-- userConfig is part of the reviewed hooks bundle
--
-- An approved hook can run a userConfig value: ${user_config.KEY} in an exec
-- form hook, $CLAUDE_PLUGIN_OPTION_<KEY> in a script, a mod module's options.
-- A default the owner changes after the approval would change what the
-- approved hook runs. So userConfig is approved together with the hook files:
--
--   user_config                  the live (latest saved) userConfig; the
--                                owner edits it
--   hooks_approved_user_config   the userConfig the admin approved together
--                                with the hook files
--
-- While a plugin has published hooks (a hook file with approved_content),
-- plugin.json carries hooks_approved_user_config, and a live userConfig that
-- differs from it leaves the hooks pending until an admin approves again.
-- Without published hooks no hook can read the values, and plugin.json
-- carries user_config as before.
--
-- Values: NULL means "never snapshotted". A snapshot is always a JSON object
-- text, so "approved with no options" is '{}', never NULL. An approve that
-- publishes hook files sets the snapshot in the same transaction; a withdraw
-- (also by the security scan) clears it back to NULL with the approvals.
-- So, apart from rows older than this column, a snapshot is set exactly
-- while hooks are published.
--
-- Backfill: hooks published before this column existed are grandfathered,
-- their current userConfig counts as approved. Every migration runs on every
-- boot, so the backfill only fills a NULL snapshot: an existing snapshot (the
-- approved state, which may differ from a later user_config edit that waits
-- for review) is never overwritten. A plugin without published hooks keeps
-- NULL; its first approve sets the snapshot.

ALTER TABLE plugins
    ADD COLUMN IF NOT EXISTS hooks_approved_user_config TEXT;

UPDATE plugins p
   SET hooks_approved_user_config = p.user_config
 WHERE p.hooks_approved_user_config IS NULL
   AND EXISTS (SELECT 1 FROM hook_files h
                WHERE h.plugin_id = p.id AND h.approved_content IS NOT NULL);
