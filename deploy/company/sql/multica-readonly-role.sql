-- The sandbox gateway's read-only role on Multica's database, run by its
-- administrator with psql against that database. The password comes in on
-- stdin, never in argv:
--
--   { printf "\\set password '%s'\n" "$(cat gateway-multica-password)";
--     cat deploy/company/sql/multica-readonly-role.sql; } | psql -v ON_ERROR_STOP=1 -d multica
--
-- Rerunning it changes nothing but the password. deploy/locked/up.sh runs
-- this file in kind.
SELECT 'CREATE ROLE sandbox_gateway LOGIN' WHERE NOT EXISTS (SELECT FROM pg_roles WHERE rolname = 'sandbox_gateway')\gexec
ALTER ROLE sandbox_gateway PASSWORD :'password';
ALTER ROLE sandbox_gateway SET default_transaction_read_only = on;
GRANT SELECT ON task_token, agent_task_queue, issue, "user", project_resource, workspace TO sandbox_gateway;
