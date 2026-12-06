#!/bin/sh
# Creates the role Upkeepd connects as.
#
# It is deliberately NOT a superuser. Postgres exempts superusers and roles
# with BYPASSRLS from row-level security, so an instance connected as one has
# no tenant isolation at all while appearing to work normally. The role does
# own its tables, which would also bypass RLS, except that the migrations set
# FORCE ROW LEVEL SECURITY. Upkeepd verifies both at startup and refuses
# readiness if either is wrong.
set -eu

: "${UPKEEPD_DB_USER:=upkeepd}"
: "${UPKEEPD_DB_NAME:=upkeepd}"

if [ -z "${UPKEEPD_DB_PASSWORD:-}" ]; then
    echo "10-app-role.sh: UPKEEPD_DB_PASSWORD is required" >&2
    exit 1
fi

psql -v ON_ERROR_STOP=1 --username "$POSTGRES_USER" --dbname postgres <<SQL
CREATE ROLE "$UPKEEPD_DB_USER" LOGIN PASSWORD '$UPKEEPD_DB_PASSWORD' NOSUPERUSER NOCREATEDB NOCREATEROLE NOBYPASSRLS;
CREATE DATABASE "$UPKEEPD_DB_NAME" OWNER "$UPKEEPD_DB_USER";
SQL

psql -v ON_ERROR_STOP=1 --username "$POSTGRES_USER" --dbname "$UPKEEPD_DB_NAME" <<SQL
-- Revoke the default public create right so only the owner shapes the schema.
REVOKE ALL ON SCHEMA public FROM PUBLIC;
GRANT ALL ON SCHEMA public TO "$UPKEEPD_DB_USER";
SQL
