-- Hooks: security scan and version history (see 0022_hook_files.sql).
--
-- Security scan. The audit model reads all hook files of a plugin as one
-- bundle and returns the same verdict shape as for skills and agents. A
-- verdict is tied to the exact state it read, named by its digest (the same
-- digest the approve call names), so a result never counts for files it did
-- not see. scope says which state was read:
--
--   pending    the live files, scanned after a change, for the admin review
--   published  the approved files, scanned by the scheduled sweep
--
-- One row per scan; the latest row for a digest is the current verdict.

CREATE TABLE IF NOT EXISTS hook_audit_results (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    plugin_id   UUID NOT NULL REFERENCES plugins(id) ON DELETE CASCADE,
    digest      TEXT NOT NULL,
    scope       TEXT NOT NULL CHECK (scope IN ('pending', 'published')),
    audited_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    model       TEXT NOT NULL DEFAULT '',
    risk_score  INT NOT NULL DEFAULT 0,
    risk_level  TEXT NOT NULL DEFAULT 'low',
    categories  JSONB NOT NULL DEFAULT '[]'::jsonb,
    summary     TEXT NOT NULL DEFAULT '',
    findings    JSONB NOT NULL DEFAULT '[]'::jsonb,
    -- Non-empty when the scan itself failed; such a row is never "clean".
    error       TEXT NOT NULL DEFAULT '',
    alerted     BOOLEAN NOT NULL DEFAULT FALSE
);

CREATE INDEX IF NOT EXISTS hook_audit_results_plugin_idx
    ON hook_audit_results (plugin_id, digest, audited_at DESC);

-- Version history. Every change of what git holds is one version: an
-- approval (files = the published bundle after it), a withdraw by an admin,
-- or an automatic withdraw by the security scan (no files). seq counts per
-- plugin from 1.
--
-- audit_override is set when the admin approved although the scan of that
-- state was missing, failed or flagged it. The scheduled sweep then does not
-- withdraw that same state again on its own: a human already decided.

CREATE TABLE IF NOT EXISTS hook_versions (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    plugin_id       UUID NOT NULL REFERENCES plugins(id) ON DELETE CASCADE,
    seq             INT NOT NULL,
    action          TEXT NOT NULL CHECK (action IN ('approve', 'withdraw', 'auto-withdraw')),
    -- Digest of the published files after this version; '' when none.
    digest          TEXT NOT NULL DEFAULT '',
    plugin_version  TEXT NOT NULL DEFAULT '',
    audit_override  BOOLEAN NOT NULL DEFAULT FALSE,
    note            TEXT NOT NULL DEFAULT '',
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    -- NULL for an automatic withdraw (or a deleted user).
    created_by      UUID REFERENCES users(id) ON DELETE SET NULL,
    UNIQUE (plugin_id, seq)
);

CREATE TABLE IF NOT EXISTS hook_version_files (
    version_id  UUID NOT NULL REFERENCES hook_versions(id) ON DELETE CASCADE,
    path        TEXT NOT NULL,
    content     TEXT NOT NULL,
    PRIMARY KEY (version_id, path)
);
