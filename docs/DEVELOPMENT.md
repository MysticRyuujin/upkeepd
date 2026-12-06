# Development

Use the Go version in `go.mod` and an npm version supported by the frontend dependencies.
PostgreSQL and Docker are needed for integration tests.
Use `uv`, `uvx`, or `mise` if a development task needs Python.

## Build and test

```sh
make web
make build
make test
make lint
make test-integration
```

`make web` installs frontend dependencies and builds the app and Swagger UI into `internal/web/static/dist`.
`make build` embeds those files in the Go binary.
The build output is not tracked. A binary built without it still serves the API,
but every page answers 503 with a message to run `make web`.
`make test` runs Go tests with the race detector. Database tests skip without `TEST_DATABASE_URL`.
`make test-integration` creates temporary Postgres and CalDAV containers and runs database tests with tenant isolation enabled.
`make lint` runs the static checks and frontend tests.
It has four parts you can run alone: `make lint-go` (gofmt and golangci-lint),
`make lint-web` (TypeScript, ESLint, and frontend tests), `make lint-shell`
(shellcheck), and `make lint-actions` (actionlint).

CI also runs these checks:

- a check that generated query code is current (`make dbgen-check` locally)
- `govulncheck` on the Go module, and `npm audit --omit=dev` on the frontend
- CodeQL on Go and TypeScript
- an image build, a smoke test, and a Grype scan of the image

`lint-go` needs no installed tool. It runs the pinned golangci-lint through
`go run`, so the version matches CI. `lint-shell` needs `shellcheck` on the
path.

Go linters are configured in `.golangci.yml` and the frontend's in
`web/eslint.config.js`. Both files record why a rule is off, so change the
config rather than scattering suppressions through the code. Add a `//nolint`
or `eslint-disable` comment only for a single deliberate case, with the reason.

## Schema changes

Until the first public release, the schema is one file:
`internal/store/migrations/00001_schema.sql`. Change the schema in that file.
sqlc reads the same directory as its schema, so run `make dbgen` after a schema
or a query change. Do not edit `internal/store/dbgen` by hand.

An existing database does not pick the change up. Nothing warns you: goose sees
version 1 applied and does nothing, and `/readyz` reports `"schema":"ok"`
because the version it checks has not moved. The instance then runs new code
against the old tables and fails only where the new ones are touched. Start
from an empty database, or apply the same change to the existing one by hand.

After the first release, each schema change goes in the next numbered file,
with `-- +goose Up` and `-- +goose Down` sections, and an applied file is never
edited.

To start the local stack from an empty database, remove its data:

```sh
docker compose --env-file .env.local \
  -f docker-compose.yml -f docker-compose.local.yml down -v
sudo rm -rf /data/upkeepd
```

`down -v` removes named volumes and not the bind mounts the local file uses, and
the directories under `/data/upkeepd` belong to the container users, so the
`rm` needs root. Without it the old database survives a rebuild that looks
clean.

## Frontend development

Start the backend on port 8080, then run:

```sh
cd web
npm ci
npm run dev
```

Vite proxies API and documentation requests to the backend.
Open `/api-docs.html` on the Vite origin for Swagger UI during development.
Run `npm test` for frontend tests, `npm run check` for type checking, and `npm run lint` for ESLint.
TypeScript build metadata and compiled bundles are build artifacts, not source files.

## Local Compose deployment

The local override builds this checkout and adds Mailpit.
It expects an ignored `.env.local` with the variables required by the Compose files.
Use `.env.example` as the variable reference. Choose local passwords rather than relying on a seeded demo account.
The administrator is created at startup. Set `UPKEEPD_ADMIN_EMAIL` and
`UPKEEPD_ADMIN_PASSWORD` in `.env.local`, or read the generated password from
`docker compose logs upkeepd`.
Registration defaults to invitation-only, so set `UPKEEPD_REGISTRATION=open`
locally if you want to make extra accounts through the sign-in screen.

```sh
docker compose --env-file .env.local \
  -f docker-compose.yml -f docker-compose.local.yml up -d --build
```

The app port comes from `UPKEEPD_PORT`. Mailpit is at `http://localhost:8025`.
The local override stores database files under `/data/upkeepd/postgres` and application files under `/data/upkeepd/app`.
Set `UPKEEPD_UID` and `UPKEEPD_GID` to match the bind-mount owner.
Mailpit catches outbound mail and does not deliver it externally.

Stop the local stack with:

```sh
docker compose --env-file .env.local \
  -f docker-compose.yml -f docker-compose.local.yml down
```

Stopping the stack preserves its data. Do not delete it as part of a routine source cleanup.
See [operations](OPERATIONS.md) for backups and [the LLM guide](LLM_GUIDE.md) for MCP client configuration.
