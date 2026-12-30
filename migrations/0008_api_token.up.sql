-- Named API tokens, and who made each invite and edge resource (SERV-551).
--
-- Only the SHA-256 of a token is stored. A row is revoked, never deleted: that
-- any token was ever issued is what keeps /v1 checked after all are revoked.
CREATE TABLE IF NOT EXISTS api_token (
    id           UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    name         TEXT NOT NULL CHECK (name ~ '^[a-z0-9-]{1,32}$'),
    scope        TEXT NOT NULL CHECK (scope IN ('read', 'invite', 'edge')),
    token_sha256 TEXT NOT NULL UNIQUE CHECK (token_sha256 ~ '^[0-9a-f]{64}$'),
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    revoked_at   TIMESTAMPTZ
);

-- A name holds at most one live token per scope.
CREATE UNIQUE INDEX IF NOT EXISTS api_token_live_name_scope_key
    ON api_token (name, scope) WHERE revoked_at IS NULL;

-- Nullable, with no default and no CHECK: the release before this one inserts
-- without these columns, and must go on working after a rollback. NULL means
-- unknown. The code requires an actor on every write.
ALTER TABLE invite ADD COLUMN IF NOT EXISTS created_by TEXT;
ALTER TABLE service_resource
    ADD COLUMN IF NOT EXISTS created_by TEXT,
    ADD COLUMN IF NOT EXISTS changed_by TEXT;
