#!/bin/sh
# Embedded by plat5 CLI. Local only: fixed passwords, and Postgres is not published.
# One Postgres for the local stack, one database per plane: plat5 (control_plane,
# identity, audit), auth (customer sign-in), and the operator module's operator
# (operator audit log) and operator_auth (operator sign-in). Each stateful service
# gets its own isolated owner role (migrate) and least-privilege runtime role (serve).
# Runs on every start and creates only what is missing.
set -eu

psql() { command psql -v ON_ERROR_STOP=1 -h postgres -U plat5 "$@"; }

for db in auth operator operator_auth; do
  psql -d plat5 -tc "SELECT 1 FROM pg_database WHERE datname = '$db'" | grep -q 1 ||
    psql -d plat5 -c "CREATE DATABASE $db"
done

for role in \
  control_plane_owner control_plane_app \
  identity_owner identity_app \
  audit_owner audit_writer \
  auth_owner auth_app \
  operator_auth_owner operator_auth_app; do
  psql -d plat5 -tc "SELECT 1 FROM pg_roles WHERE rolname = '$role'" | grep -q 1 ||
    psql -d plat5 -c "CREATE ROLE $role LOGIN PASSWORD '$role'"
done

psql -d plat5 -c "CREATE SCHEMA IF NOT EXISTS control_plane AUTHORIZATION control_plane_owner"
psql -d plat5 -c "CREATE SCHEMA IF NOT EXISTS identity AUTHORIZATION identity_owner"
psql -d plat5 -c "CREATE SCHEMA IF NOT EXISTS audit AUTHORIZATION audit_owner"

psql -d operator -c "CREATE SCHEMA IF NOT EXISTS audit AUTHORIZATION audit_owner"

psql -d auth -c "CREATE SCHEMA IF NOT EXISTS users AUTHORIZATION auth_owner"
psql -d operator_auth -c "CREATE SCHEMA IF NOT EXISTS users AUTHORIZATION operator_auth_owner"
