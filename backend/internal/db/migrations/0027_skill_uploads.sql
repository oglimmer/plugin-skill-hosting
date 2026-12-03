-- Staged uploads for skill files (MCP tools create_skill_upload_url and
-- write_skill_files). A client uploads large files with curl to a link, so the
-- file bytes never pass through the model. An upload only stages the files;
-- write_skill_files with the uploadId publishes them as one plugin version.
-- Only the sha256 of the link token is stored. An upload is bound to one user
-- and one skill and expires; expired rows are removed when a new one is made.
CREATE TABLE IF NOT EXISTS skill_uploads (
    id         UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    token_hash TEXT UNIQUE NOT NULL,
    user_id    UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    skill_id   UUID NOT NULL REFERENCES skills(id) ON DELETE CASCADE,
    expires_at TIMESTAMPTZ NOT NULL
);

CREATE TABLE IF NOT EXISTS skill_upload_files (
    upload_id  UUID NOT NULL REFERENCES skill_uploads(id) ON DELETE CASCADE,
    path       TEXT NOT NULL,
    content    BYTEA NOT NULL,
    is_binary  BOOLEAN NOT NULL,
    size_bytes INTEGER NOT NULL,
    PRIMARY KEY (upload_id, path)
);
