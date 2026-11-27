-- Plugin hooks
--
-- A plugin can ship Claude Code hooks. Claude Code reads them from
-- hooks/hooks.json at the plugin root; the commands in it usually run scripts
-- that ship next to it (${CLAUDE_PLUGIN_ROOT}/hooks/...). Every file under the
-- plugin's hooks/ folder is one row here: path is relative to hooks/, so the
-- config itself is the row with path 'hooks.json'.
--
-- A hook runs a command on the machine of every user who installs the plugin,
-- so nothing here reaches git without a human admin's approval. The files are
-- approved together, as one bundle: the admin reviews the whole diff and
-- approves the exact state they saw (a digest of it). Each row keeps two
-- copies:
--
--   content           the live (latest saved) text; NULL = deleted, waiting
--                     for approval to be removed from git
--   approved_content  the text that is rendered into git; NULL = never
--                     approved (not rendered)
--
-- A row whose content differs from approved_content is pending. Approval
-- copies content into approved_content for every row and drops the deleted
-- ones. A withdraw clears approved_content, so nothing is rendered until the
-- next approval. No write path approves on its own, also not for an admin.
--
-- Only UTF-8 text is stored: an admin must be able to read what they approve.

CREATE TABLE IF NOT EXISTS hook_files (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    plugin_id UUID NOT NULL REFERENCES plugins(id) ON DELETE CASCADE,
    path TEXT NOT NULL,
    content TEXT,
    approved_content TEXT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    created_by UUID REFERENCES users(id) ON DELETE SET NULL,
    updated_by UUID REFERENCES users(id) ON DELETE SET NULL,
    approved_at TIMESTAMPTZ,
    approved_by UUID REFERENCES users(id) ON DELETE SET NULL,
    -- A row that is neither live nor published has no reason to exist.
    CHECK (content IS NOT NULL OR approved_content IS NOT NULL),
    UNIQUE (plugin_id, path)
);

CREATE INDEX IF NOT EXISTS hook_files_plugin_idx ON hook_files(plugin_id);
