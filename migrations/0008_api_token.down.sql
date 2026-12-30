ALTER TABLE service_resource
    DROP COLUMN IF EXISTS changed_by,
    DROP COLUMN IF EXISTS created_by;
ALTER TABLE invite DROP COLUMN IF EXISTS created_by;
DROP INDEX IF EXISTS api_token_live_name_scope_key;
DROP TABLE IF EXISTS api_token;
