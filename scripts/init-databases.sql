-- Runs once on first Postgres volume initialization only.
-- Existing volumes are not re-initialized; changing POSTGRES_* env values
-- does not rewrite credentials or recreate databases inside an existing volume.
-- Development DB is created by POSTGRES_DB (default qtrs_dev).
CREATE DATABASE qtrs_test OWNER qtrs;
