# Architecture

Upkeepd is a Go service with an embedded React frontend and a PostgreSQL database.
The same binary serves HTTP, runs background workers, initializes the schema, or runs the stdio MCP bridge.
The schema is a goose migration. Until the first release it is one file, edited in place.

## Code boundaries

| Path | Responsibility |
| --- | --- |
| `cmd/upkeepd` | `serve`, `migrate`, `version`, `healthcheck`, and `mcp` commands. |
| `internal/api` | HTTP routing, authentication, request validation, response views, and documentation routes. |
| `internal/service` | Asset, task, account, attachment, and integration workflows. |
| `internal/domain` | Recurrence, occurrence transitions, and clock abstractions. |
| `internal/store` | Transactions, tenant scope, schema checks, and migrations. |
| `internal/store/queries` | SQL input for sqlc. |
| `internal/store/dbgen` | Generated query code. |
| `internal/jobs` | PostgreSQL queue, the occurrence tick, prune, sync, and attachment cleanup. |
| `internal/calendar` | Google, CalDAV, and ICS clients and formats. |
| `internal/auth` | Passwords, sessions, API tokens, TOTP, passkeys, and OIDC primitives. |
| `internal/config` | Environment settings, the instance secret, and the startup administrator. |
| `internal/mail` | SMTP delivery and templates for account and invitation email. |
| `internal/notify` | HTTP client with an SSRF guard for user-supplied URLs. |
| `internal/mcpbridge` | MCP tools that call the public HTTP API with a user token. |
| `internal/web` | Embedded frontend files and static serving. |
| `web` | React application and separate Swagger UI entry point. |
| `api` | Embedded OpenAPI contract. |
| `docs` | Maintained guides, including the embedded API and LLM guides. |

## Assets and sharing

A household is a sharing boundary. Every household-owned record carries its household ID.
Buildings, rooms, vehicles, appliances, and components are assets, not separate households by default.
Assets form a parent tree within a household.

Every asset has one flat asset type. A type defines typed attribute fields and required values.
New households receive broad default types. An optional catalog supplies more specific types.
Installing a catalog entry copies its definition into a household. The installed type remains editable.
Catalog updates require an explicit action. They update definitions without replacing stored asset values.
There is no type inheritance or asset subtype field.

An asset's former attribute values remain stored when its type no longer defines those keys.
A type cannot gain a field whose key holds former values on its assets.
`needs_details` is derived from missing or invalid active fields.
Archiving permits incomplete details. Normal active writes enforce required fields.
Task categories classify work. They have no role in asset field definitions.

## Tasks and time

A task owns schedule revisions. A revision describes one of five schedule kinds:

| Kind | Rule |
| --- | --- |
| `unscheduled` | No dated occurrence. |
| `one_time` | One due date. |
| `fixed` | Calendar recurrence expressed as an RRULE. |
| `after_completion` | An interval from actual completion. |
| `meter` | Usage thresholds, optionally with a time limit. |

Occurrences are materialized schedule results. Completions record work and its actual time.
Fixed schedules project into a finite window. Other schedules generally know only their next occurrence.
Schedule replacement creates a revision and supersedes unresolved occurrences from the old revision.
Snooze defers an occurrence in the agenda until a later time. It does not move the due date or change the recurrence rule.
Overdue state is derived from due time, completion state, snooze, and any due window.

Instants use PostgreSQL `timestamptz`. Local wall time and an IANA zone are stored beside occurrences.
Each revision records the time zone database release that projected it. When the release changes, the tick recomputes the instant of each future occurrence from its local wall time.
A meter threshold counts from the last completion. A stored baseline replaces it for a task with no completion, and after a skip.
Recurrence uses the schedule's zone, not the browser or request's location.
See [known issues](KNOWN_ISSUES.md) for current projection and meter limits.

## Authentication and isolation

Browser sessions use HTTP-only cookies and origin checks for state changes.
Users can authenticate with passwords, second factors, passkeys, or configured OIDC.
Automation uses API tokens. The server stores hashes and checks the current user on each authenticated request.
Tokens use their owner's household access. Each token carries at least one scope: `read`, `write`, or `admin`. The scope limits its operations.
Token-authenticated requests bypass browser origin checks after authentication succeeds.

Household handlers check membership before opening a scoped transaction.
Composite foreign keys block references between households.
PostgreSQL row-level security uses transaction-local settings and forced policies.
User, token lookup, maintenance, and instance admin modes admit specific global lookups.
Readiness rejects unsafe database roles or missing isolation enforcement.

## Instance administration

Instance administration is a different thing from a household role.
An owner runs one household. An administrator runs the server.

Administration always sees the household registry: every household, its member
count, and who is in each one. It reads no domain table, because the scope it
runs under admits none. The registry exists for a household whose last member is
gone. Every household-scoped policy keys on membership, so such a household has
no route of its own left, and nothing else can list it, grant it a member, or
delete it.

Reading a household's contents is a separate act with three bounds. It expires
after an hour. It requires a stated reason. It writes an entry into that
household's own audit log, which the household's members can read.

A grant does not cover what would outlive it. Membership changes, deleting a
household, exporting one whole, connecting an integration, and creating a
calendar feed all need somebody who is really in the household. The feed is the
sharpest: the URL is the credential and a private feed carries completion links,
so one minted during the window would outlast it entirely.

Those refusals key on real membership, so an administrator who genuinely belongs
to the household keeps their own role whether or not they also hold a grant.

Both the grant and the routes that issue one refuse API tokens, so a credential
in a configuration file cannot carry access to every household on the instance.

The audit log records what administration did. Its instance-wide view keys on a
column that only the administration service sets, not on a prefix of the action
name, so a household-scoped writer cannot put a row into it.

## Background work and integrations

Workers use PostgreSQL jobs, leases, fencing tokens, retries, and `SKIP LOCKED` claims.
`LISTEN` wakes workers. Polling provides a fallback when notifications are missed.
The queue runs in the application process. It requires no Redis service.

ICS feeds publish occurrences. Private feeds can include anonymous completion links.
Shared feeds cannot include those write capabilities.
A completion link's GET renders a confirmation page. POST records the action.
Retiring an occurrence revokes its completion links and marks provider events for removal.

Google Calendar and Tasks use an OAuth client configured for the instance.
Upkeepd writes events and tasks to Google. It reads back an event or a task that is moved, and a task that is ticked.
A moved event or task moves that one occurrence. A task has only a date, so the occurrence keeps its time of day. The occurrence records the date the schedule gave, and projection does not fill that date again.
CalDAV connections store the user's provider credential encrypted under the instance secret.
Upkeepd writes events to a CalDAV calendar and writes over an edit made on the server.
Tests point the Google client at a stub server through `google.Endpoints`. See [known issues](KNOWN_ISSUES.md) for open defects.

## Files and documentation

PostgreSQL stores attachment and avatar metadata. The data directory stores their bytes and the instance encryption key.
Backups require both database and files. Stop the application during a backup, or accept the limits of `--live`.

Swagger UI is bundled locally and reads the embedded OpenAPI JSON endpoint.
The API and LLM guides are embedded directly from their repository sources.
The MCP bridge uses the same OpenAPI request schemas and public API permissions.
It exposes selected domain operations and no arbitrary HTTP or shell tool.
The bridge is a local stdio command, not a remotely hosted MCP endpoint.

See [development](DEVELOPMENT.md), [operations](OPERATIONS.md), and [API usage](API.md) for commands and workflows.
