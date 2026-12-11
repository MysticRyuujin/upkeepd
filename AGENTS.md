# Repository Guidelines

## Project structure

`cmd/upkeepd` contains the Go executable. `internal/api` handles HTTP requests; `internal/service` owns application operations. `internal/domain` defines scheduling rules. `internal/store` contains SQL queries, the schema migration, and generated `dbgen` code. Calendar clients, workers, and the MCP bridge have separate internal packages.

`web/src` contains React and TypeScript source and colocated tests. Vite builds frontend assets into `internal/web/static/dist` for Go embedding. That directory is not tracked. `api/openapi.yaml` defines the API contract. Start with `docs/README.md` for maintained documentation.

## Build, test, and development commands

- `make web`: install frontend dependencies and build the app and Swagger UI.
- `make build`: build `./upkeepd` with the existing embedded frontend.
- `make test`: run Go tests with race detection. Database tests skip without `TEST_DATABASE_URL`.
- `make test-integration`: run tests against temporary Postgres and CalDAV containers. Requires Docker.
- `make lint`: run gofmt, golangci-lint, TypeScript, ESLint, frontend tests, shellcheck, and actionlint.
- `make dbgen`: regenerate query code with sqlc. Do not edit `dbgen` manually.
- `cd web && npm run dev`: start Vite with the backend on port 8080.

See `docs/DEVELOPMENT.md` for local Compose configuration.

## Coding style and naming

Format Go with `gofmt`, which uses tabs. Match the frontend's two-space indentation. Use PascalCase for React components and camelCase for functions and variables.

`make lint` must pass. Fix the finding rather than suppressing it. When a
finding is a false positive for the whole repository, turn the rule off in
`.golangci.yml` or `web/eslint.config.js` with the reason; when it is one
deliberate line, mark that line and say why.

Prefer clear names over comments. Comment only non-obvious constraints or tradeoffs. Write short, active sentences in documentation. Do not use em dashes. Use `uv`, `uvx`, or `mise` instead of system Python.

## Testing guidelines

Use Go's testing package with `*_test.go` files and `Test...` functions. Frontend tests use Vitest, Testing Library, and jsdom in `*.test.ts` or `*.test.tsx` files.

Add regression tests for fixes. Test authorization and household isolation when changing data access. Run integration tests for SQL changes. Report skipped checks; no numeric coverage threshold is prescribed here.

## Commits and pull requests

History uses short, imperative subjects, such as `Update README for the completed feature set`. Keep commits focused. Do not add AI mentions or co-author trailers.

Changes reach `main` through pull requests, merged by squash. CI must pass first. Repository admins can bypass the rules, including force pushes, for emergencies.

PR descriptions should explain the change, link relevant issues, and list test results. Include screenshots for visible UI changes.

## Releases

Release notes are the pull requests merged since the last tag, grouped by label as `.github/release.yml` sets. Give each pull request a title a user can understand and one label: `enhancement`, `bug`, `security`, `dependencies` or `documentation`. Nothing in the repository collects notes, so pull requests never conflict over them.

To release, push an annotated tag `vX.Y.Z` on a commit of `main`. Text after the tag message's first line is put above the list as a summary: `git tag -a v0.2.0 -m v0.2.0 -m "Summary."`.

## Security and schema changes

Keep tokens and local configuration out of commits. Never decrypt SOPS files in place; use `sops -d <file>`.

Until the first public release, the schema is one file, `internal/store/migrations/00001_schema.sql`. Change the schema in that file and do not add numbered files. Goose does not run an applied file again, so a database that exists is not changed: say so when a change needs an existing deployment to be migrated by hand. After the first release, add the next numbered file and never edit an applied one. Use fresh, isolated test databases. Preserve existing working-tree changes and local data. Update OpenAPI and LLM documentation when API behavior changes.
