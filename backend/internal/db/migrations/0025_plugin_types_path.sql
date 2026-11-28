-- plugin.json "types": the .d.ts file that declares a mod's state and the
-- nouns it adds to the $ API (Claude Code checks a mod's state writes against
-- it). Must be a hook file ("./hooks/..."); rendered only once that file is
-- published. '' when unset.

ALTER TABLE plugins
    ADD COLUMN IF NOT EXISTS types_path TEXT NOT NULL DEFAULT '';
