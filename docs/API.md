# API guide

Upkeepd exposes a JSON API for assets, maintenance tasks, schedules, and completed work.
The API uses the same household permissions as the WebUI.

## Documentation

- Open `/docs` on your instance for Swagger UI.
- Download `/openapi.json` for a schema with the instance's configured path prefix.
- The repository contract is [api/openapi.yaml](../api/openapi.yaml).
- Read [the LLM guide](LLM_GUIDE.md) for automation workflows and MCP setup.
- `/llms.txt` links to machine-readable documentation. `/llms-full.txt` contains the full LLM guide.

All paths above include the instance's path prefix when one is configured.
For `https://example.com/upkeep`, Swagger is at `https://example.com/upkeep/docs`.
The API root is `https://example.com/upkeep/api/v1`.

## Authentication

Open Settings, then API tokens. Enter a name and choose an expiry.
Create the token and save its secret before leaving the page.
The server stores a hash and cannot show the secret again.

Send `Authorization: Bearer <token>` on each request. Do not put tokens in URLs.
Use HTTPS outside local development.
Supply the token through your client's secret configuration rather than an LLM conversation.

```sh
export UPKEEPD_URL=https://upkeepd.example.com
# Supply UPKEEPD_TOKEN from your secret store.
curl --fail-with-body \
  -H "Authorization: Bearer $UPKEEPD_TOKEN" \
  "$UPKEEPD_URL/api/v1/me"
```

`GET /me` returns the caller and their household memberships, roles, timezones, and unit systems.
Use the returned `household_id` in household paths.
An API token does not grant access to another user's household.
Membership changes take effect on later requests. Disabled accounts cannot use tokens.
Revoke a token in Settings when its automation no longer needs access.

| Method | API path | Purpose |
| --- | --- | --- |
| GET | `/tokens` | List your tokens without secrets. |
| POST | `/tokens` | Create a token. |
| DELETE | `/tokens/{tokenID}` | Revoke your token. |

Creation accepts `name`, `scopes`, and `expires_in_days`.
Use `0` or omit expiry for no expiry. Otherwise use an integer from 1 through 3650.
`scopes` is required and names at least one of `read`, `write`, or `admin`.
`write` includes reads. `admin` permits security operations but does not grant administrator status.
A token stored with no scopes predates the requirement and reads as `read` and `write`.

Token requests need no session cookie or second-factor prompt.
Browser login and second-factor completion use their existing browser flows.
A malformed Authorization header fails authentication even if a valid cookie is present.

## Swagger UI

Open `/docs`, select Authorize, and paste the token into `bearerToken` without the `Bearer` prefix.
Expand an operation and select Try it out.
Swagger sends requests to this instance. Writes change real data.
The page omits session cookies and keeps the token only in memory.
Reload the page to clear it. The page does not use an external schema validator.

## Domain model

| Object | Meaning |
| --- | --- |
| Household | A sharing boundary with members, timezone, and units. |
| Asset | A thing or place, such as a house, car, or furnace. It can have a parent asset. |
| Asset type | A household's field definitions for an asset. Every asset has one type. |
| Catalog entry | An optional built-in type definition. Install it before using its household type ID. |
| Task category | A label for work, such as Home maintenance. It does not define asset fields. |
| Task | Work to track, optionally linked to an asset and assigned to a member. |
| Schedule | The rule that generates a task's dated occurrences. |
| Occurrence | One dated instance of a task. Complete, skip, or snooze this ID. |
| Meter | An asset's measured usage, with a unit and readings. |

## Common operations

All paths below follow `/api/v1`.

| Purpose | Method and path |
| --- | --- |
| Discover access | `GET /me` |
| Read all work | `GET /agenda?days=90` |
| See what deleting a household destroys | `GET /households/{householdID}/delete-impact` |
| Delete a household | `DELETE /households/{householdID}?confirm_name=` |
| Read asset fields | `GET /households/{householdID}/asset-types` |
| Find assets | `GET /households/{householdID}/assets` |
| Create an asset | `POST /households/{householdID}/assets` |
| Read asset details | `GET /households/{householdID}/assets/{assetID}` |
| Replace an asset | `PUT /households/{householdID}/assets/{assetID}` |
| Find tasks | `GET /households/{householdID}/tasks` |
| Create a task | `POST /households/{householdID}/tasks` |
| Read task details | `GET /households/{householdID}/tasks/{taskID}` |
| Edit task details | `PATCH /households/{householdID}/tasks/{taskID}` |
| Preview a schedule | `POST /households/{householdID}/schedule/preview` |
| Replace a schedule | `PUT /households/{householdID}/tasks/{taskID}/schedule` |
| Record completed work | `POST /households/{householdID}/occurrences/{occurrenceID}/complete` |
| Read a household's own record | `GET /households/{householdID}/audit` |

See the OpenAPI contract for exact fields, response shapes, and the remaining endpoints.
Task detail responses contain a stored schedule revision. They are not valid schedule write bodies without conversion.
Asset PUT replaces writable fields. Read the asset first and preserve values you are not changing.
Task PATCH retains omitted fields. Re-read the result to verify the intended values.
Attachment PATCH retains an omitted `title` or `note`. Send `null` or an empty string to clear one.

## Example: create an unscheduled task

Use household and asset IDs from previous responses. An asset is optional for this example.

```sh
curl --fail-with-body \
  -H "Authorization: Bearer $UPKEEPD_TOKEN" \
  -H 'Content-Type: application/json' \
  --data '{"title":"Inspect the garage door","schedule":{"kind":"unscheduled","all_day":true}}' \
  "$UPKEEPD_URL/api/v1/households/$HOUSEHOLD_ID/tasks"
```

For recurring work, read the schedule examples in the LLM guide and preview before saving.

## Errors and retries

Errors use this envelope:

```json
{"error":{"code":"invalid_input","message":"A useful explanation.","field":"optional_field"}}
```

Some conflicts include extra fields such as asset deletion impact.

| Status | Client action |
| --- | --- |
| 400 | Correct the payload. Read the error message and schema. |
| 401 | Replace an invalid, expired, or revoked credential. |
| 403 | Check the token scope or required authentication step. |
| 404 | Check the ID and membership. Inaccessible household objects also return 404. So does a write that refers to a record that does not exist, and a path that names no API route. |
| 405 | Use a method from the `Allow` header. |
| 409 | Read the conflict details and current state before trying again. A delete of a record that is still in use returns `in_use`. |
| 429 | Respect `Retry-After` when supplied. |
| 5xx or network error | Read current state before retrying a write with an unknown outcome. |

Most requests must finish in 30 seconds. An attachment upload or download, a household export, and a household import have 15 minutes.

Account routes add these cases:

- `PATCH /me` with a new `email` stores it as `pending_email` when the instance can send mail. `email` changes when the confirmation link is followed.
- `PATCH /me` applies `display_name` and `email` together. When the address is refused, the name does not change.
- `PATCH /admin/accounts/{userID}` applies `is_admin` and `disabled` together. When one is refused, neither changes.
- Disabling an account revokes its sessions and API tokens. Enabling it does not restore them. The user signs in again and creates new tokens.
- While an account is disabled, the feeds it created or that are scoped to it return 404, and the calendar accounts it connected do not sync. Enabling the account restores both.
- Completion links belong to the household, so disabling an account does not affect them. To retire them, revoke a feed that carried links or remove the member. Both withdraw every completion link of the household.
- `POST /auth/email/verify` needs a session of the account that asked for the link. Another account gets 403 `wrong_account`.
- 409 `email_reserved` means the address is the one `UPKEEPD_ADMIN_EMAIL` names. No account can take it.
- `POST /auth/2fa/verify` returns 429 `throttled` after five wrong codes in 15 minutes. A recovery code is still accepted.
- A password reset revokes every API token of the account. Create a new token after one.
- `POST /auth/password/forgot` returns 202 before it looks the address up. It sends at most one link per account in 2 minutes.
- `POST /auth/email/send-verification` returns 429 `link_just_sent` when a link was sent in the last 2 minutes.
- `PATCH /me` with a new `email` returns 429 `link_just_sent` when the instance can send mail and a link was sent in the last 2 minutes. Nothing changes. The current address as `email` is still accepted.
- `POST /households/{householdID}/invites` returns 400 when the household has 20 invitations waiting. Revoke one, or wait for one to be accepted or to expire.

Task routes add these cases:

- A `fixed` schedule refuses an `rrule` longer than 512 characters, one with `BYHOUR`, `BYMINUTE`, or `BYSECOND`, and one with more than 4 `BYSETPOS` positions. `local_time` carries the time of day.
- `POST /households/{householdID}/occurrences/{occurrenceID}/snooze` takes `days` from 1 through 3650, or `until`, a time in the future. A larger `days` returns 400.

Membership and calendar routes add these cases:

- `assigned_to` on a task must name a member of the household. Another user gets 400.
- `DELETE /households/{householdID}/members/{userID}` revokes the feeds the member created or that are scoped to them, clears their task assignments, and disconnects the calendar accounts they connected. A background job removes the events and tasks written through those accounts.
- `DELETE /admin/accounts/{userID}` does the same in every household the account belongs to, before it deletes the account.
- A request from a member whose removal completes while the request runs returns 403. This applies to `POST /households/{householdID}/feeds` and to the routes that connect a calendar account.
- `user_id` on a feed must name a member of the household. Another user gets 400.
- The same removal, and `DELETE /households/{householdID}/feeds/{feedID}` for a feed with completion links, withdraws every completion link of the household. An old link returns 410. Feeds and synced calendars carry new links after their next read or sync.
- `POST /households/{householdID}/calendar-accounts/caldav` with `allow_private: true` returns 400 unless the instance sets `UPKEEPD_CALDAV_ALLOW_PRIVATE`. `capabilities.caldav_private` on `GET /me` reports the setting.
- A connected calendar account carries `sync_error` when its last sync failed for a cause an administrator must fix at the provider, such as a Google API that is not enabled. The next sync that works removes it.
- `server_url` must use HTTPS. An `http` URL returns 400 unless `allow_private` is true, and then Upkeepd connects only to a private, loopback, or link-local address.
- A CalDAV server must answer on the origin of `server_url`. A redirect or an href to another scheme, host, or port is refused. The calendar home is the one exception, and only when the account is connected.

Creation requests have no general idempotency key. A blind retry can create duplicates.
List endpoints can cap results. Do not assume an agenda response contains every historical or future occurrence.
The global agenda caps dated entries at 1000. A household agenda caps them at 500.
Use task detail endpoints for focused reads. There is no general pagination cursor.

## Current limits

The project is alpha. Read [known issues](KNOWN_ISSUES.md) before you run unattended writes.

## Instance administration

Administration is a different thing from a household role. An owner runs one
household. An administrator runs the server.

| Purpose | Method and path |
| --- | --- |
| List every household | `GET /admin/households` |
| Read one household's counts and members | `GET /admin/households/{householdID}` |
| Add somebody to a household | `POST /admin/households/{householdID}/members` |
| Delete a household | `DELETE /admin/households/{householdID}?confirm_name=` |
| Open a household for an hour | `POST /admin/households/{householdID}/open` |
| Close it early | `DELETE /admin/households/{householdID}/open` |
| Read what administration did | `GET /admin/audit` |

The registry reads names, counts and membership. It reaches no asset or task.
It exists for a household whose last member is gone: every household-scoped
route checks membership first, so such a household has no route of its own left.

Reading a household's contents needs an explicit grant, which expires after an
hour, requires a stated reason, and writes an entry into that household's own
audit log. A grant does not cover membership changes, deletion, whole-household
export, connecting an integration, or creating a calendar feed. Those return
`grant_insufficient`, and they key on real membership, so an administrator who
genuinely belongs to the household keeps their own role regardless.

These routes refuse API tokens, including a token owned by an administrator.
So do the writes to the mail relay and the sign-on provider:
`PUT` and `DELETE` on `/admin/settings/smtp` and `/admin/settings/sso`.

A save with an empty `password` or `client_secret` keeps the stored one. The
stored secret does not follow the settings to another destination. Send the
password again when the relay `host`, `port`, or `tls` changes, or when
`insecure_skip_verify` is set. Send the client secret again when the `issuer`
changes.
