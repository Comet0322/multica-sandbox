-- The members' LiteLLM keys: a table the administrator keeps, one row per
-- member (the email Multica has for them, and their virtual key), and the
-- gateway's role, which may only read it. Run by the administrator with
-- psql against the database chosen for it; the role's password on stdin:
--
--   { printf "\\set password '%s'\n" "$(cat gateway-keys-password)";
--     cat deploy/company/sql/llm-keys.sql; } | psql -v ON_ERROR_STOP=1 -d <database>
--
-- The administrator then adds a member's key (the key on stdin too):
--
--   INSERT INTO llm_key (email, key) VALUES ('ana@example.com', 'sk-...')
--     ON CONFLICT ((lower(btrim(email)))) DO UPDATE SET key = excluded.key, updated_at = now();
--
-- and removes it with DELETE FROM llm_key WHERE lower(email) = 'ana@example.com'.
-- The gateway reads the table on every LLM call: a change counts at once.
-- Rerunning this file changes nothing but the password. deploy/locked/up.sh
-- runs it in kind.
CREATE TABLE IF NOT EXISTS llm_key (
	email      text NOT NULL,
	key        text NOT NULL,
	updated_at timestamptz NOT NULL DEFAULT now()
);
-- One key per member, whatever the email's case.
CREATE UNIQUE INDEX IF NOT EXISTS llm_key_member ON llm_key ((lower(btrim(email))));
SELECT 'CREATE ROLE sandbox_gateway_keys LOGIN' WHERE NOT EXISTS (SELECT FROM pg_roles WHERE rolname = 'sandbox_gateway_keys')\gexec
ALTER ROLE sandbox_gateway_keys PASSWORD :'password';
ALTER ROLE sandbox_gateway_keys SET default_transaction_read_only = on;
REVOKE ALL ON llm_key FROM sandbox_gateway_keys;
GRANT SELECT ON llm_key TO sandbox_gateway_keys;
