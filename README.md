# Upkeepd

A free, self-hosted tracker for the recurring tasks and maintenance of
everyday life. Home, vehicles, appliances, pets.

Upkeepd is **not another calendar to manage**. It owns your recurring tasks
and projects them into the calendar you already use.

> **Status: alpha.** Core workflows have automated tests. A smoke test drives
> the built container through its public API. The app has limited production
> use, so back it up and expect interface changes. The architecture and its
> reasoning are in [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md).

## Why it exists

Calendars are good at appointments and bad at tasks. An appointment happens
at a fixed time. A task is different:

- The oil change is due 6 months after you _actually_ did it, not 6 months
  after you meant to.
- The cabin filter is due at 5000 km or 6 months, whichever comes first.
- Missing bin day does not move next week's bin day.

No RRULE expresses the second and third of those. Upkeepd models them
properly, then publishes the result to Google Calendar, Apple Calendar,
Proton Calendar, or any CalDAV server.

## Features

- Recurring tasks: one-time, unscheduled, fixed schedule, "N days after
  completion", and meter or odometer thresholds, with seasonal ranges,
  business-day shifting, and due windows
- Assets as a tree, so a home contains an HVAC system which contains a filter,
  each with typed details you define: model numbers, serial numbers, filter
  sizes, warranty dates
- Editable asset types, seeded with six broad types and backed by a searchable
  catalog of exact types. Installed catalog types remain editable, and you can
  add custom types. The server checks every value against its type, and
  removing a field keeps what it held
- Photos and documents on any asset or task: the manual, the receipt, a photo
  of the model plate
- Meters, so a car or a water heater is a first-class thing, with reading
  corrections and rollover handling
- Households with invitations by email, editable roles, and shared assignable
  tasks. Invitations need an SMTP relay. A household is who you share with,
  not where a thing is: locations are assets, and one agenda covers all of
  them
- Profiles with a name, an address, and a picture, pulled from your identity
  provider where you sign in with one
- Installable PWA with an agenda grouped by what is actually late, a month
  calendar, and a dark theme that follows your system
- Published ICS feeds every calendar can subscribe to, Proton included
- Two-way sync with Google Calendar and Google Tasks: move an event or a
  Google Task to reschedule a task, tick a Google Task to complete it
- Events written to CalDAV servers including Nextcloud, Fastmail, Radicale,
  and iCloud. Upkeepd owns those events and writes over edits made on the
  server
- Complete a task straight from your calendar
- Local accounts with TOTP set up by QR code, backed by recovery codes and,
  if you want it, a code by email that you can switch off per account;
  passkeys and security keys
  (YubiKey and the like) that sign you in with no password or stand in for a
  code; single sign-on through any OpenID Connect provider (Google, Authelia,
  Authentik, Keycloak); and user API tokens for automation
- Instance administration from the app: account list, admin roles, enable and
  disable, resetting two-factor for somebody locked out of it, plus the mail
  relay and the sign-on provider, so neither needs a redeploy
- Whole-household export and import as JSON, so your data is never trapped
- REST API with an OpenAPI 3.1 spec, for add-ons and scripts
- A library of maintenance templates, each explaining its interval

## Deployment

For automation, create a token in Settings. Open `/docs` for Swagger UI.
See [API usage](docs/API.md) and [LLM workflows and MCP setup](docs/LLM_GUIDE.md).
The [documentation index](docs/README.md) links to development, operations, and known issues.

One container plus a database. `docker compose up` bundles Postgres, so a
fresh install needs no database setup. Compose needs an `.env` file first.
Copy `.env.example` to `.env`, and set `UPKEEPD_BASE_URL` to your external
URL. Set `POSTGRES_ADMIN_PASSWORD` and `UPKEEPD_DB_PASSWORD` to two different
values from `openssl rand -hex 24`. Then start the stack:

```sh
cp .env.example .env
# Edit .env: set UPKEEPD_BASE_URL, POSTGRES_ADMIN_PASSWORD and UPKEEPD_DB_PASSWORD.
docker compose up -d
```

If you already run Postgres, or use a managed service, edit
`docker-compose.yml`. Delete the `db` service and the `depends_on` block of the
`upkeepd` service. Replace the bundled connection string in `DATABASE_URL` with
one for your server. That role must not be a superuser and must not have
`BYPASSRLS`, because Postgres exempts both from row-level security. Upkeepd's
isolation check fails for such a role. See
[`deploy/postgres/init/10-app-role.sh`](deploy/postgres/init/10-app-role.sh)
for the role it expects.

The administrator account is created at startup when the instance has no
enabled administrator, not by whoever registers first. Set
`UPKEEPD_ADMIN_EMAIL` and `UPKEEPD_ADMIN_PASSWORD`, or leave the password
empty and read the generated one from the log once. If an account already
holds that address, a restart makes it an administrator, and nobody else can
take the address. Registration is
invitation-only by default; `UPKEEPD_REGISTRATION` and **Admin -> Who may
join** change that.

Two optional pieces are worth setting up, both in
[`.env.example`](.env.example) and both explained in
[docs/OPERATIONS.md](docs/OPERATIONS.md):

- **SMTP**, without which invitations, password resets, and email confirmation
  all refuse rather than failing silently. Upkeepd sends account mail only. It
  does not send reminders by email or push.
- **OpenID Connect**, for "sign in with Google" or with your own identity
  provider.

Designed to sit behind Caddy, nginx, or any reverse proxy. Examples are in
[`deploy/`](deploy/).

## What Upkeepd cannot do

Honesty about third-party limits, because the alternative is bug reports for
things nobody can fix:

- **Proton Calendar** has no API and no CalDAV. Upkeepd can publish a feed
  Proton subscribes to. It cannot sync two-way. Proton refreshes that feed
  every 4 to 16 hours.
- **Google Calendar** refreshes subscribed ICS feeds only every 8 to 24
  hours, with no manual refresh. Connect the Google integration for prompt
  updates. Feed subscriptions alone will always lag.
- **Apple Reminders** upgraded on your primary iCloud account are not
  reachable over CalDAV. Upkeepd writes events to iCloud, not reminders.

## Contributing

Contributions are welcome. There is no CLA.

`./scripts/integration-test.sh` runs everything against a throwaway Postgres
and a real Radicale, using the same non-superuser database role the compose
stack creates, so tenant isolation is exercised rather than bypassed. The live
CalDAV tests are required, so the script fails when Radicale cannot start. To
skip them on a local machine, set `UPKEEPD_SKIP_CALDAV=1`.
`./scripts/smoke-test.sh` drives a running instance through its public API.

## License

[AGPL-3.0-or-later](LICENSE). If you run a modified Upkeepd as a network
service, you must offer your users its source.
