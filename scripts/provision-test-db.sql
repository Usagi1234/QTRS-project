-- QTRS-P2-001/r3 — proposed privileged disposable-test provisioning
-- OWNER APPROVAL GATE: do not execute until the Project Owner approves this exact script.
-- Purpose: create an independently provisioned disposable database, a least-privilege
-- runner role, and a provisioning-owned marker the runner cannot create/alter/repair.
--
-- Required privileges to run this script: a role able to CREATE ROLE / CREATE DATABASE
-- and own objects the runner cannot modify (typically a local superuser).
-- Target identifiers (local compose defaults; adjust only with Owner approval):
--   host/port: 127.0.0.1:5433
--   disposable database: qtrs_test_disposable
--   runner role: qtrs_test_runner
--   marker schema/table: qtrs_isolation.disposable_marker
--   development database that must remain untouched: qtrs_dev
--
-- After Owner approval and successful execution, set (outside git /.env.example):
--   TEST_DATABASE_URL=postgres://qtrs_test_runner:<password>@127.0.0.1:5433/qtrs_test_disposable?sslmode=disable
--   QTRS_TEST_DB_APPROVED_IDENTITY=127.0.0.1:5433/qtrs_test_disposable/qtrs_test_runner
-- Never write those values into the tracked .env.example defaults.
--
-- Execution notes:
--   CREATE DATABASE cannot run inside a transaction block.
--   After creating the database, reconnect before creating the marker objects.

-- 1) Dedicated non-administrative runner (run against any maintenance DB, e.g. postgres)
DO $$
BEGIN
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'qtrs_test_runner') THEN
    CREATE ROLE qtrs_test_runner LOGIN PASSWORD 'change-me-test-runner'
      NOSUPERUSER NOCREATEDB NOCREATEROLE NOINHERIT;
  ELSE
    RAISE EXCEPTION 'qtrs_test_runner already exists; Owner must approve reuse or rename';
  END IF;
END $$;

-- 2) Disposable database (not qtrs_dev / postgres / template*)
CREATE DATABASE qtrs_test_disposable OWNER CURRENT_USER TEMPLATE template0;

-- 3) Database-level grants (still on the maintenance session)
REVOKE ALL ON DATABASE qtrs_test_disposable FROM PUBLIC;
GRANT CONNECT, TEMP ON DATABASE qtrs_test_disposable TO qtrs_test_runner;

-- 4) Inside qtrs_test_disposable only (psql: \c qtrs_test_disposable)
-- BEGIN marker + runner workspace setup
REVOKE CREATE ON DATABASE qtrs_test_disposable FROM PUBLIC;
REVOKE CREATE ON DATABASE qtrs_test_disposable FROM qtrs_test_runner;

CREATE SCHEMA qtrs_isolation AUTHORIZATION CURRENT_USER;
REVOKE ALL ON SCHEMA qtrs_isolation FROM PUBLIC;
GRANT USAGE ON SCHEMA qtrs_isolation TO qtrs_test_runner;

CREATE TABLE qtrs_isolation.disposable_marker (
  singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
  database_name name NOT NULL,
  approved_role name NOT NULL,
  marker_version text NOT NULL,
  issued_at timestamptz NOT NULL DEFAULT now(),
  CONSTRAINT disposable_marker_version_ck CHECK (marker_version = 'qtrs-disposable-v1')
);

INSERT INTO qtrs_isolation.disposable_marker (singleton, database_name, approved_role, marker_version)
VALUES (true, 'qtrs_test_disposable', 'qtrs_test_runner', 'qtrs-disposable-v1');

REVOKE ALL ON TABLE qtrs_isolation.disposable_marker FROM PUBLIC;
GRANT SELECT ON TABLE qtrs_isolation.disposable_marker TO qtrs_test_runner;
REVOKE INSERT, UPDATE, DELETE, TRUNCATE, REFERENCES, TRIGGER
  ON TABLE qtrs_isolation.disposable_marker FROM qtrs_test_runner;

-- Application schema: runner may migrate/DML in public only; cannot forge qtrs_isolation.
GRANT USAGE, CREATE ON SCHEMA public TO qtrs_test_runner;
ALTER DEFAULT PRIVILEGES FOR ROLE qtrs_test_runner IN SCHEMA public
  GRANT SELECT, INSERT, UPDATE, DELETE, TRUNCATE ON TABLES TO qtrs_test_runner;
ALTER DEFAULT PRIVILEGES FOR ROLE qtrs_test_runner IN SCHEMA public
  GRANT USAGE, SELECT, UPDATE ON SEQUENCES TO qtrs_test_runner;
-- END marker + runner workspace setup

-- Post-provision read-only verification (run as provisioner, then as runner):
--   SELECT datname, datistemplate FROM pg_database WHERE datname = 'qtrs_test_disposable';
--   SELECT nspname, pg_get_userbyid(nspowner) FROM pg_namespace WHERE nspname = 'qtrs_isolation';
--   SELECT * FROM qtrs_isolation.disposable_marker;
--   SELECT has_table_privilege('qtrs_test_runner', 'qtrs_isolation.disposable_marker', 'INSERT'); -- expect false
--   SELECT has_schema_privilege('qtrs_test_runner', 'qtrs_isolation', 'CREATE'); -- expect false
--
-- DO NOT grant qtrs_test_runner membership in administrative roles.
-- DO NOT point TEST_DATABASE_URL at qtrs_dev, postgres, template0, or template1.
-- DO NOT execute this script against production or shared non-disposable data.
