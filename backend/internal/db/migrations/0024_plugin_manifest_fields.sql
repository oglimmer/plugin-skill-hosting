-- More plugin.json fields
--
-- display_name, author_url and keywords are plain manifest metadata.
--
-- user_config is the manifest's "userConfig": the settings Claude Code asks
-- the user for when they enable the plugin (strings, numbers, booleans, paths;
-- secrets go to the user's keychain, never to this server). Values reach hooks
-- as $CLAUDE_PLUGIN_OPTION_<KEY>, mod modules as their options, and MCP
-- servers, skills and agents through ${user_config.KEY}.
--
-- keywords and user_config are JSON stored as TEXT, not JSONB: JSONB reorders
-- object keys, and the order of user_config is the order Claude Code asks in.
-- The application validates both before it writes them.

ALTER TABLE plugins
    ADD COLUMN IF NOT EXISTS display_name TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS author_url TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS keywords TEXT NOT NULL DEFAULT '[]',
    ADD COLUMN IF NOT EXISTS user_config TEXT NOT NULL DEFAULT '{}';
