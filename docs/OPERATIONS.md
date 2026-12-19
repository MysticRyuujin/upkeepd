# Operations

## Backup

Stop application writers before running the current backup script. Keep PostgreSQL running for the dump.
Copying files and dumping the database while uploads continue can produce an inconsistent archive.

Three things must be saved together:

1. **The database.** Everything Upkeepd knows.
2. **The instance secret**, `instance.key` in the data directory. It decrypts
   every stored provider credential.
3. **The uploaded files**, `attachments/` and `avatars/` in the data
   directory: photos, manuals, receipts, and profile pictures.

A database restored without its instance secret still holds every Google
refresh token and iCloud app password, but encrypted under a key that no
longer exists. Every calendar integration then has to be reconnected by hand.

Attachment metadata is in the database and the bytes are on the data volume,
so a database-only backup restores rows whose files are missing. `backup.sh`
takes all three. The secret and the files live under `UPKEEPD_DATA_DIR`. The
script refuses to run unless that directory holds `instance.key`,
`attachments/` and `avatars/`, so a wrong directory fails and writes nothing.
It also refuses an `instance.key` that Upkeepd could not start with: the
file must hold the base64 of 32 bytes.

With the bundled compose stack, the data directory is the `upkeepd-data`
volume, and the database is reachable only on the stack network. Run the
script in a one-off `postgres:18` container that joins both. Run these
commands in the directory that holds `docker-compose.yml` and `.env`:

```sh
docker compose stop upkeepd
export PGPASSWORD="$(sed -n 's/^POSTGRES_ADMIN_PASSWORD=//p' .env)"
docker run --rm --network upkeepd_default \
  -v upkeepd_upkeepd-data:/data \
  -v "$PWD/scripts:/scripts:ro" \
  -v "$PWD/backups:/backups" \
  -e PGPASSWORD \
  -e UPKEEPD_ADMIN_DATABASE_URL=postgres://postgres@db:5432/upkeepd \
  postgres:18 /scripts/backup.sh /backups
docker compose start upkeepd
```

The names `upkeepd_default` and `upkeepd_upkeepd-data` come from the compose
project name, `upkeepd`. The container runs as root, so root owns the archive
in `./backups`.

For any other deployment, run the script on a host with `zstd` and the
PostgreSQL 18 client tools. Give it an admin connection and the directory that Upkeepd uses
as `UPKEEPD_DATA_DIR`:

```sh
export UPKEEPD_ADMIN_DATABASE_URL=postgres://postgres:PASSWORD@db.example.internal:5432/upkeepd
export UPKEEPD_DATA_DIR=/srv/upkeepd/data
./scripts/backup.sh /backups
```

The script builds the archive under a hidden name in the output directory and
reads it back. Only then does it give the archive its final name, so a failed
run leaves no archive. The archive is written with mode 600. It contains the
key to every provider credential, so store it as you would a password
database.

The script takes the password out of `UPKEEPD_ADMIN_DATABASE_URL` and gives it
to `pg_dump` and `psql` as `PGPASSWORD`, so it does not show in the process
list. It refuses a URL with a `password` parameter, because that copy would
stay on the command line. Set `UPKEEPD_DB_USER` when the application role is
not `upkeepd`.

### Stop the app first

`backup.sh` refuses to run while anything is connected as the application role.
This is not caution for its own sake. An upload writes its file and then its
row; a delete removes its row and then its file. A backup copies the files and
then dumps the database, so work that lands between those two steps can put a
row in the archive whose file is not there. No ordering of the two steps closes
both cases: dumping first only moves the gap from uploads to deletes.

The result is a restored attachment that points at nothing, and nothing notices
until somebody opens it, long after the backup that caused it.

Pass `--live` to take the backup anyway:

```sh
./scripts/backup.sh --live /backups
```

Use it when taking the instance down costs more than the risk. An archive taken
that way is still worth having: only files written or deleted during the run
are affected.

### Scheduled backups

The `upkeepd-backup` image runs `backup.sh --live` once a day. It can encrypt
each archive and copy it off the host. With the bundled compose stack:

```sh
docker compose --profile backup up -d
```

The first backup runs at once, and the next ones at `UPKEEPD_BACKUP_HOUR`.
Archives go to `./backups`.

| Variable | Default | Meaning |
| --- | --- | --- |
| `UPKEEPD_BACKUP_HOUR` | `3` | Hour of the daily backup, in the `TZ` of the container |
| `UPKEEPD_BACKUP_KEEP_DAILY` | `14` | Newest archives to keep |
| `UPKEEPD_BACKUP_KEEP_MONTHLY` | `6` | Months whose first archive is also kept |
| `UPKEEPD_BACKUP_AGE_RECIPIENTS` | none | [age](https://age-encryption.org) public keys, separated by commas or spaces |
| `UPKEEPD_BACKUP_REMOTE` | none | [rclone](https://rclone.org) remote and path for a second copy |

**Encryption.** Run `age-keygen -o identity.txt` on another computer. Set
`UPKEEPD_BACKUP_AGE_RECIPIENTS` to its public key. The host can then write
archives but cannot open them. Keep `identity.txt` somewhere that survives the
loss of the host. Nobody can open the archives without it.

**A copy off the host.** Put an `rclone.conf` in `./rclone`, and set
`UPKEEPD_BACKUP_REMOTE`, for example `gdrive:Upkeepd`. The service refuses a
remote without a recipient, because an archive holds the key to every stored
credential. The rotation applies to both copies. It deletes only files with
the name of an archive, and only after rclone has compared the copies.

**Failures.** The container is unhealthy when the last run failed, or when the
last good run is more than 26 hours old. A failed run is tried again after an
hour. A failed upload keeps the local archive, and the next run uploads it.
Monitor the health of the container, because nothing else reports a failure.

To make an extra archive, for example before an upgrade:

```sh
docker compose --profile backup exec backup /opt/upkeepd/backup-service.sh now
```

To restore an encrypted archive, stop Upkeepd and run the same image with the
identity file:

```sh
docker compose stop upkeepd
export PGPASSWORD="$(sed -n 's/^POSTGRES_ADMIN_PASSWORD=//p' .env)"
docker run --rm --network upkeepd_default \
  -v upkeepd_upkeepd-data:/data \
  -v "$PWD/backups:/backups:ro" \
  -v "$PWD/identity.txt:/identity:ro" \
  -e PGPASSWORD \
  -e UPKEEPD_ADMIN_DATABASE_URL=postgres://postgres@db:5432/upkeepd \
  -e UPKEEPD_DATA_OWNER=65532:65532 \
  ghcr.io/mysticryuujin/upkeepd-backup:latest \
  restore /backups/upkeepd-20260901T120000Z.tar.zst.age &&
  docker compose start upkeepd
```

Delete `identity.txt` from the host after that. [Restore](#restore) explains
what the script does and how to undo it.

### Why backup needs an admin connection

Upkeepd connects as a role that row-level security applies to. `pg_dump`
cannot read through that, and refuses rather than writing a partial backup:

```
pg_dump: error: query would be affected by row-level security policy
```

That refusal is Postgres protecting you. Use a superuser or `BYPASSRLS`
connection for backups. With the bundled compose stack that is the `postgres`
user and `POSTGRES_ADMIN_PASSWORD`.

## Restore

Stop the application before restoring. `restore.sh` refuses to run while
anything is connected to the database as the application role.

With the bundled compose stack, use the same kind of one-off container as for
a backup:

```sh
docker compose stop upkeepd
export PGPASSWORD="$(sed -n 's/^POSTGRES_ADMIN_PASSWORD=//p' .env)"
docker run --rm --network upkeepd_default \
  -v upkeepd_upkeepd-data:/data \
  -v "$PWD/scripts:/scripts:ro" \
  -v "$PWD/backups:/backups:ro" \
  -e PGPASSWORD \
  -e UPKEEPD_ADMIN_DATABASE_URL=postgres://postgres@db:5432/upkeepd \
  -e UPKEEPD_DATA_OWNER=65532:65532 \
  postgres:18 /scripts/restore.sh /backups/upkeepd-20260901T120000Z.tar.zst &&
  docker compose start upkeepd
```

On a new host, run `docker compose up -d` and then `docker compose stop
upkeepd` before the restore. This creates the database, its application role
and the data volume. `UPKEEPD_DATA_OWNER` gives the restored files to the
user that the Upkeepd image runs as. Without it, a restore that runs as root
gives them to the owner of the data directory.

For any other deployment:

```sh
export UPKEEPD_ADMIN_DATABASE_URL=postgres://postgres:PASSWORD@db.example.internal:5432/upkeepd
export UPKEEPD_DATA_DIR=/srv/upkeepd/data
./scripts/restore.sh /backups/upkeepd-20260901T120000Z.tar.zst
```

The script changes nothing live until it has staged the backup and saved the
current state:

1. It copies the files and the instance secret from the archive into a
   `.restore-*` directory in the data directory. An archive from an older
   `backup.sh` can lack `attachments/` or `avatars/`. The script then keeps
   the current one and prints a warning.
2. It dumps the current database into a `.pre-restore-*` directory in the
   data directory. Beside the dump it writes `rollback.sh`, `finish.sh` and
   `RECOVERY.txt`, which explains them.
3. It restores the database in one transaction. If this step fails, the
   database, the files and the instance secret are unchanged.
4. It moves the current files and instance secret into `.pre-restore-*`, and
   moves the staged ones into their place.

The data directory needs free space for a second copy of the files and a dump
of the current database.

The instance secret must match the database, because the database holds
credentials encrypted with it. The script refuses a key that is not the
base64 of 32 bytes. When an archive has no `instance.key`, set
`UPKEEPD_INSTANCE_KEY` to the `instance.key` of the instance that the backup
came from. Without it, the script refuses, because the current key, such as
one a fresh instance made, cannot decrypt the restored credentials.

`restore.sh` restores only a database whose one schema is `public`, which is
the layout Upkeepd creates. It refuses a database or an archive with another
schema before it changes anything, because its rollback would not be exact.
For such a database, restore `upkeepd.dump` from the archive by hand with
`pg_restore`.

Then start Upkeepd and check `/readyz` before letting anyone in. When the
restore is good, delete the `.pre-restore-*` directory. To undo the restore,
stop Upkeepd, set `PGPASSWORD` to the admin password, and run `rollback.sh` in
that directory. It empties the database before it loads the saved dump, so
nothing from the backup stays behind. It also removes restored files that did
not exist before. To finish a restore that stopped after step 3, run
`finish.sh`. With the bundled stack, reach the directory through a one-off
container that mounts the volume.

As in `backup.sh`, the script takes the password out of
`UPKEEPD_ADMIN_DATABASE_URL` and gives it to the PostgreSQL client tools as
`PGPASSWORD`, so it does not show in the process list. It refuses a URL with
a `password` parameter, so `RECOVERY.txt` and `rollback.sh` hold no
password.

The restore drops the ownership recorded in the dump. It makes the application
role, `UPKEEPD_DB_USER` or `upkeepd`, the owner of every object, so a dump from
a deployment whose role had another name restores too. It also forces
row-level security on every tenant table, and rolls back if one of them has no
policy. If the isolation check fails after a restore, the application role is
a superuser or has `BYPASSRLS`. See [The isolation check](#the-isolation-check).

### After a restore, calendars are ahead of you

A restore rolls Upkeepd back while Google and any CalDAV server still hold
newer events. Upkeepd writes a private marker into every event it owns and
reconciles against it on the next sync. Press **Sync** on each calendar
account in Settings → Integrations before trusting the calendar state, and
expect the first sync to be slower than usual. A Google event for a task
that the restored database does not have stays in the calendar. Delete it by
hand.

## Verifying backups

`scripts/restore-test.sh` runs the whole cycle against a throwaway Postgres:
seed, back up, destroy, restore, then check the data, the tenant isolation,
and the instance secret. CI runs it on every change.

Run it yourself after changing anything about the database or the deployment:

```sh
./scripts/restore-test.sh
```

`scripts/backup-image-test.sh` does the same for the `upkeepd-backup` image:
schedule, encryption, upload, rotation, a failed upload, and a restore.

An untested backup is a guess.

## Upgrades

Back up before you upgrade. After the first release, a new version can add
numbered schema migrations, and goose does not run them in reverse.

Migrations run automatically at startup, under a Postgres advisory lock, so
several replicas starting together cannot race on the schema.

To run them as a separate step instead:

```sh
UPKEEPD_AUTO_MIGRATE=false   # on the server
upkeepd migrate              # as a job, before rollout
```

With automatic migration disabled, an instance whose schema does not match the
binary fails `/readyz` rather than serving against a schema it does not
understand.

### A database from before the first release

Until the first release, the schema is one file,
`internal/store/migrations/00001_schema.sql`, and it changes in place. Goose
sees that file as applied and does not run it again. A database that exists
is thus not changed by an upgrade, and `/readyz` still reports
`"schema":"ok"`. Migrate such a database by hand:

- Compare its schema with `00001_schema.sql` and apply the difference, or
- Start from an empty database and import a JSON export of each household.
  An export carries assets, tasks, meters, and history. It does not carry
  accounts, members, feeds, or calendar connections.

The current schema has no reminder tables. `notification_settings`,
`push_subscriptions`, and `reminder_log` are not read by anything. Drop them
from a database that still has them.

### Changes an upgrade makes visible

- CalDAV servers on a private network stop syncing until you set
  `UPKEEPD_CALDAV_ALLOW_PRIVATE=true`. See the next section.
- A CalDAV account with an `http` server URL syncs only when it may use a
  private network, and only to a private address. Reconnect any other such
  account with an `https` URL.
- Disabling an account now revokes its API tokens. At each start, Upkeepd
  also revokes any token that a disabled account still holds, so an account
  disabled by an older version does not get its tokens back when it is
  enabled. The user creates new tokens.
- The address in `UPKEEPD_ADMIN_EMAIL` is reserved. See [first run](#first-run).
- The service worker cache has a new name for each mount path. An installed
  app builds this cache and downloads the app again at its next start, which
  needs a connection to the server. The worker keeps the old shared cache,
  `upkeepd-shell-v2`, because another installation on the same origin can
  still use it.
- Upkeepd does not send reminders by email or push.

### CalDAV servers on a private network

A version that reads `UPKEEPD_CALDAV_ALLOW_PRIVATE` treats it as off when it is
not set. CalDAV accounts that were connected with "Allow a server on this
private network" then stop syncing: each sync fails with "destination address
is not allowed". Set `UPKEEPD_CALDAV_ALLOW_PRIVATE=true` before you upgrade to
keep them. The accounts keep their own setting, so they sync again as soon as
the variable is on.

## Upgrading PostgreSQL

The compose file runs PostgreSQL 18. A new major version cannot read the data
directory of an older one, and the image refuses to start on it rather than
lose data. Move the data with a dump and a restore.

The 18 image also stores data in `/var/lib/postgresql/18/docker`, so the
volume mounts at `/var/lib/postgresql`. The compose file uses a new volume,
`upkeepd-postgres`, for this. The old `upkeepd-db` volume stays untouched,
so you can go back to it until you delete it.

These steps move a compose deployment from PostgreSQL 17. Run them with the
compose file you deployed before the upgrade, until step 3.

```sh
# 1. Stop the app. The database keeps running.
docker compose stop upkeepd

# 2. Dump with the old server's own tools. Owners and grants stay in the dump.
docker compose exec -T db pg_dump -U postgres -d upkeepd --format=custom > upkeepd.dump

# 3. Stop the old stack. Volumes are kept.
docker compose down
```

Update to the new compose file, then continue:

```sh
# 4. Start only the new database. It creates an empty upkeepd-postgres
#    volume and the application role.
docker compose up -d db

# 5. Restore as the admin role.
docker compose exec -T db pg_restore -U postgres -d upkeepd --exit-on-error < upkeepd.dump

# 6. Start the app.
docker compose up -d
```

Check `/readyz` before letting anyone in. It must report `"isolation":"ok"`,
which confirms that every tenant table kept its forced row-level security and
its policies. Startup refuses to serve when this check fails. The data volume,
with the instance secret and uploads, is not part of this move.

When the instance works, delete the old volume:

```sh
docker volume rm upkeepd_upkeepd-db
```

Keep `upkeepd.dump` until then. It holds every household's data, so store it
as you would a backup.

## Email

Four flows arrive by email. The first three refuse with a clear message when
no relay is configured rather than accepting a request whose message would
never be sent. The fourth is not offered without a relay.

- household invitations
- password resets
- email address confirmation
- sign-in codes by email, for an account that has them on

Upkeepd sends no other mail. It does not send reminders.

Set it up either way:

**From the app.** Admin → Email. The password is encrypted with a key derived
from the instance secret, the same way the calendar provider credentials are,
and is never sent back to the browser. Editing the host later does not mean
retyping it.

**From the environment.** Only the host and the from address are required:

```sh
UPKEEPD_SMTP_HOST=smtp.example.com
UPKEEPD_SMTP_FROM=upkeepd@example.com
```

The environment wins where it is set, and the admin screen shows it read-only
rather than offering an edit that would be refused. A half-file half-database
configuration is the kind nobody can debug, so it is one or the other.

The port defaults to 587 for `starttls` and 465 for `implicit`.
`UPKEEPD_SMTP_TLS=none` sends in the clear, which is only sane for a relay on
your own network; credentials are refused over an unencrypted connection
rather than being put on the wire.

Admin → Email sends a test message, which is the fastest way to find out
whether the relay actually accepts mail from this host.

Whether mail is configured is logged at every startup, because an instance
that silently cannot send invitations looks identical to one that can until
somebody tries.

With a relay, a user who changes their address keeps the current one until
they follow the link sent to the new one. The link works only while they are
signed in to the account that asked for it. An account gets at most one
confirmation link in 2 minutes, so a second change inside that time is
refused. Without a relay the change applies at once and the address stays
unconfirmed.

An unconfirmed address proves nothing about who owns the account. When a
password reset link for such an account is followed, every credential the
account had is revoked, not only the password: sessions, API tokens, passkeys,
the two-factor enrolment, and linked sign-on identities. A reset on a confirmed
account revokes its sessions and API tokens.

Wrong passwords block password sign-in while a count is at its limit. Three
counts apply, each over the last 15 minutes:

- 10 wrong passwords for one account from one source address block that
  account from that address. Other addresses can still sign in to it.
- 50 wrong passwords from one source address block that address for all
  accounts.
- 100 wrong passwords for one account from all addresses block that account
  from all addresses.

A person who knows an email address thus blocks only their own address, unless
they send 100 wrong passwords from more than 10 addresses. Passkey and
single sign-on are not affected. The source address comes from
`UPKEEPD_TRUSTED_PROXIES`, as "Reverse proxies" below describes. Behind a
proxy that is not listed there, all users share the address of the proxy and
so share its counts.

Five wrong two-factor codes inside 15 minutes lock app codes for that account
until 15 minutes after the last wrong one. Recovery codes and emailed codes
still work, and an administrator can reset the enrolment in **Admin ->
Accounts**. This count is separate from the login throttle.

## Single sign-on

Any provider publishing an OpenID Connect discovery document works through the
same path: Google, Authelia, Authentik, Keycloak. One provider per instance.

Set it up in Admin → Single sign-on, which prints the redirect URI to paste
into the provider's console, or from the environment. As with SMTP, the
environment wins where it is set. A provider saved from the screen takes
effect at the next sign-in rather than the next restart: saving drops the
cached discovery document.

```sh
UPKEEPD_OIDC_ISSUER=https://accounts.google.com
UPKEEPD_OIDC_CLIENT_ID=...
UPKEEPD_OIDC_CLIENT_SECRET=...
UPKEEPD_OIDC_LABEL=Sign in with Google
UPKEEPD_OIDC_ALLOW_SIGNUP=false
```

The provider must be told to allow this exact redirect URI, which the Admin
screen also prints so it can be copied:

```
<UPKEEPD_BASE_URL>/api/v1/auth/sso/callback
```

`UPKEEPD_OIDC_ALLOW_SIGNUP=false` means SSO only signs in accounts that
already exist here. That is usually what a private instance wants: your
identity provider may have far more users than this Upkeepd should.

Accounts are linked on the provider's subject claim rather than the email
address, so somebody who changes their address keeps their account. An
unverified address is refused outright: matching a local account on one would
let anyone who can set their own email at the provider take that account over.

The first sign-in of an identity matches a local account by address. When
that account's address was never confirmed, the sign-in revokes every
credential the account had: sessions, API tokens, passkeys, the two-factor
enrolment, the password, and other linked identities. The provider has proved
who holds the address, and nobody had before. A person who registered with a
password on an instance with no mail relay, and then signs in with SSO, must
set a password again with a reset link or keep using SSO.

Only RS256 ID tokens are accepted. `openid` is added to
`UPKEEPD_OIDC_SCOPES` when the list leaves it out. A sign-in must finish in
the browser that started it, so the provider must return the browser with a
top-level redirect.

## Google Calendar and Tasks

Calendar and Tasks sync use their own OAuth client, set by an administrator in
Settings → Integrations or with `PUT /api/v1/integrations/google`. It is a
different setting from single sign-on, so the two can share one Google client
or use two. Register this redirect URI on whichever client syncs:

```
<UPKEEPD_BASE_URL>/api/v1/oauth/google/callback
```

Google treats the Calendar and Tasks scopes as sensitive, which decides the
layout:

| Layout | Who can connect a calendar | Google's terms |
| --- | --- | --- |
| One External client for both, in **Testing** | Listed test users | Refresh tokens expire every 7 days, so sync needs reconnecting weekly |
| One External client for both, **verified** | Anyone | Google's verification review: scope justification, a demo video, a privacy policy, days to weeks |
| SSO on an External client in **production**, sync on a **Personal** client | Only the Google account that created the Personal project | No review and no expiry |

The third suits a household where one person owns the shared calendar.
Single sign-on asks only for `openid`, `email` and `profile`, which Google
neither reviews nor expires, so that client can be published at once. A
Personal project is created at
`https://console.cloud.google.com/auth/overview/personal`. Other members still
sign in with Google, and see Upkeepd's events when the owner shares the
**Upkeepd** calendar with them or when they subscribe to the household feed.
Move to the second layout when each member needs their own sync.

A project cannot be switched to or from Personal mode after it is created.

Enable both the Google Calendar API and the Google Tasks API in the project.
When an API is not enabled, Google refuses each request for it. The account
stays connected, its sync fails, and Settings → Integrations shows Google's
message, which names the API and the page that enables it. The message goes
away after the next sync that works.

A spent quota or a rate limit also leaves the account connected. The sync job
fails and runs again later with a longer wait each time. Upkeepd disconnects
an account only when Google rejects the grant or reports a missing permission.

A completed task keeps its event, with a check mark in front of the title.
Upkeepd also sets the event color to Graphite (grey), so done tasks stand
back from open ones. A task ticked off in Google Tasks is marked on the same
sync. Upkeepd keeps the event of the latest completion of each task and
deletes the older ones.

Events always go to a calendar of their own, named **Upkeepd**, never to the
account's primary calendar. An account that starts with Tasks only gets that
calendar at the first sync after events are turned on. Each member hides it in
their own view, or shares it, with one toggle.

A missed task's event stays on the day it was due. Turn on **Move overdue
tasks to today in calendars** in the household settings to show open overdue
tasks on today instead. It applies to Google Calendar, CalDAV, and calendar
feeds. Google Tasks needs no help: it lists overdue tasks itself.

Upkeepd never deletes the **Upkeepd** calendar or the **Upkeepd** Tasks list.
Disconnecting an account revokes the grant, and wiping the database loses the
token, so both leave the calendar and the list in Google. Delete them in
Google by hand. Otherwise a new connection creates a second **Upkeepd**
calendar beside the first. It reuses the Tasks list by name, and the old tasks
stay in it, unknown to Upkeepd.

## First run

Upkeepd appoints its administrator at startup rather than handing the job to
whoever registers first. On a public URL that was a race the operator could
not win.

If the instance has no enabled administrator, one is created from
`UPKEEPD_ADMIN_EMAIL` (default `admin@upkeepd.local`). Set
`UPKEEPD_ADMIN_PASSWORD` to choose the password. Leave it empty and one is
generated and written to the log once:

```text
level=WARN msg="created an administrator account with a generated password"
  email=admin@upkeepd.local password=<generated-password>
  action="sign in and change it now; it is not shown again"
```

Read it with `docker compose logs upkeepd`, sign in, and change it. Until you
do, the account is frozen to two routes: reading itself, and setting a new
password. That is enforced by the server rather than by the interface, so it
cannot be stepped around with `curl` or by minting an API token. The password
is in a log file, and it stops working as soon as you replace it.

Only a generated password sets that flag. One you supplied in
`UPKEEPD_ADMIN_PASSWORD` does not, because it was never written to a log.

Four further points, all deliberate:

- The password is applied only when the account is created. Changing it in the
  app is not undone by the next restart.
- The check is "no enabled administrator", not "no users". So if the last
  administrator is demoted, disabled, or deleted, a restart is the way back
  in: the configured account is re-enabled and granted the flag, with its
  existing password untouched.
- The app refuses to demote, disable, or delete the account
  `UPKEEPD_ADMIN_EMAIL` names, even for another administrator, and
  **Admin -> Accounts** says why. The restart above restores it only when no
  administrator is left, so an account removed in the app would stay removed.
  To retire it, point `UPKEEPD_ADMIN_EMAIL` at another existing account and
  restart. That account is made an administrator. The old one keeps its admin
  flag but loses the protection, so you can then demote or delete it.
- The address `UPKEEPD_ADMIN_EMAIL` names is reserved. Nobody can register
  with it, change their own address to it, or create an account with it
  through single sign-on. A restart promotes whichever account holds it, so
  it must not be an address a user can take. Point the setting at the address
  an account already has; do not plan to move an account to it afterwards.

## Who may join

`UPKEEPD_REGISTRATION` is `open`, `invite`, or `closed`, defaulting to
`invite`. `UPKEEPD_HOUSEHOLD_CREATION` is `anyone` or `admins`, defaulting to
`anyone`. Both are also settable from **Admin -> Who may join**; a field set in
the environment is shown there read-only rather than offering an edit that
would be refused. They are independent, so pinning one in a compose file
leaves the other editable.

Under `invite`, an account can be created only by following a household
invitation, and only at the address it was sent to. The link does both jobs:
it authorizes the account and joins the household in the same transaction, so
it cannot be spent twice and a failed registration leaves neither behind.
Following it also marks the address verified, since reaching the mailbox is
what the confirmation email would have proved.

This governs single sign-on too. `UPKEEPD_OIDC_ALLOW_SIGNUP` can only narrow
it further. That matters with a public issuer: under `open` with Google as the
provider, anyone holding a Google account can create one here.

## Administration

An instance administrator manages accounts and the instance-wide settings:
the account list, the admin flag, enabling and disabling, deletion, the mail
relay, the sign-on provider, and the Google OAuth client.

Administration also sees the household registry: every household, its member
count, and who is in it. That covers a household whose last member is gone,
which nothing else can reach. The registry reads no tasks or assets.

To read a household's contents, an administrator opens it from the registry.
The grant needs a stated reason, expires after an hour, and writes an entry to
that household's own audit log. It does not cover membership changes,
deletion, export, integrations, or calendar feeds. The registry and the grant
refuse API tokens. See [architecture](ARCHITECTURE.md#instance-administration).

Four guards stop an instance locking itself out, each returning 409:

- you cannot demote, disable, or delete your own account
- you cannot remove the last administrator
- you cannot demote, disable, or delete the account `UPKEEPD_ADMIN_EMAIL`
  names
- you cannot delete an account that is the only owner of a household

Disabling an account bars login and revokes its sessions and API tokens.
Enabling the account does not bring them back: the user signs in again and
creates new tokens.

While an account is disabled, the feeds it created and the feeds scoped to it
answer 404, and the calendar accounts it connected do not sync. Neither is
deleted. Enabling the account restores the feeds at once and the sync at the
next scheduled run. The events already written to its calendars stay.

Completion links belong to the household, not to the account, so disabling
does not affect them. To retire them, revoke a feed that carried links, or
remove the member from the household. Both withdraw every completion link of
the household.

## CalDAV

| Variable | Default | Meaning |
| --- | --- | --- |
| `UPKEEPD_CALDAV_ALLOW_PRIVATE` | `false` | Let a household connect a CalDAV server on a private network. |

`docker-compose.yml` passes this variable through. An account reaches a
private address only when this is on and a household administrator also chose
"Allow a server on this private network" for that account. Both are checked
when the account is connected and again at every sync. Turn the variable on
only when you trust every household administrator on the instance: the server
address is theirs to type, and Upkeepd sends requests to it from inside your
network.

Upkeepd owns the events it writes to a CalDAV calendar:

- An event that is moved or edited on the server is written over at the next
  sync. Upkeepd does not read a move back as a new due date.
- An event that is deleted on the server is written again while its task is
  open.
- A task that is skipped, rescheduled, archived, or deleted loses its event at
  the next sync.
- A completed task keeps its event. Upkeepd keeps the event of the latest
  completion of each task and deletes the older ones.

Upkeepd disconnects a CalDAV account only when the server answers 401. A 403
on one event fails that event and the sync continues.

A sync job that cannot apply a change from a provider fails and runs again, 8
times in all. On the last attempt it logs the change at the error level and
drops it, so one bad event does not stop every later sync of that account.
This applies to Google and CalDAV accounts.

Upkeepd sends the account password only to the scheme, host, and port of the
server URL. It refuses a redirect or a link to anywhere else. Give the address
the server finally answers on: `https://`, not an `http://` address that
redirects. One exception exists. When the server names a calendar home on
another host as the account is connected, Upkeepd uses that host from then on.
iCloud does this.

## Other settings

These are read by the binary, but `docker-compose.yml` does not pass them
through. Add them under the service's `environment` to use them.

| Variable | Default | Meaning |
| --- | --- | --- |
| `UPKEEPD_LISTEN_ADDR` | `:8080` | Address the HTTP server binds. |
| `UPKEEPD_DATA_DIR` | `/data` | Instance secret, attachments, and avatars. |
| `UPKEEPD_LOG_LEVEL` | `info` | `debug`, `info`, `warn`, or `error`. |
| `UPKEEPD_LOG_FORMAT` | `json` | `json` or `text`. |
| `UPKEEPD_AUTO_MIGRATE` | `true` | Run migrations at startup. See [upgrades](#upgrades). |
| `UPKEEPD_OIDC_SCOPES` | `openid,email,profile` | Comma-separated scopes for single sign-on. |

## Attachments and avatars

Photos and documents are written under `UPKEEPD_DATA_DIR/attachments`, keyed by
household. Profile pictures go beside them in `UPKEEPD_DATA_DIR/avatars`, named
by a content hash so a replaced picture is a different URL and never served
from a stale cache. Only the metadata is in the database, which keeps a dump
small enough to restore quickly.

A picture supplied by an identity provider is fetched once, server-side, at the
first sign-in that carries one. It is not hot-linked: that would leak every
viewer's address to the provider, and the content security policy blocks it.

```sh
UPKEEPD_ATTACHMENT_MAX_MB=10     # per file
UPKEEPD_ATTACHMENT_QUOTA_MB=512  # per household
```

Uploads are served with `X-Content-Type-Options: nosniff` and a `sandbox`
content security policy, so an uploaded file cannot run script on this origin.

## Health endpoints

| Path       | Meaning                                                                                          |
| ---------- | ------------------------------------------------------------------------------------------------ |
| `/healthz` | The process is alive. Touches no dependency, so a database outage does not cause a restart loop. |
| `/readyz`  | Safe to send traffic: the database answers, the schema matches, and tenant isolation is active.  |

`/readyz` reports each check as `ok` or `failed`. The reason for a failure is
in the server log, not in the response: the endpoint needs no sign-in.

### The isolation check

The check fails in these cases:

- Upkeepd is connected as a Postgres superuser or as a role with `BYPASSRLS`.
- A table has row-level security enabled without `FORCE`.
- A tenant table is missing, has row-level security disabled, lacks `FORCE`,
  or has no policy.

Each case silently disables tenant isolation while the instance looks healthy.
`upkeepd serve` runs the check at startup and exits with the error before it
starts workers or listens. `/readyz` runs it again on each request.

If the role is the cause, the role in `DATABASE_URL` is wrong. See
`deploy/postgres/init/10-app-role.sh` for the role Upkeepd expects. If a table
is the cause, the database came from an incomplete restore. Restore it again
from a complete backup.

## The external URL

`UPKEEPD_BASE_URL` is the one thing Upkeepd never guesses, and every absolute
link is built from it:

- OAuth redirect URIs, for Google and for single sign-on
- published ICS feed URLs, which live in other people's calendars
- completion links, which arrive from a calendar days later
- the links in invitation, password reset, and confirmation emails
- the session cookie's `Secure` flag, set when the scheme is `https`

Set it to the URL people actually type:

```sh
UPKEEPD_BASE_URL=https://upkeepd.example.com
```

Startup logs the URLs it derives, so there is no guessing about what to paste
into a provider's console:

```
level=INFO msg="external URLs" base=https://upkeepd.example.com
  sso_callback=https://upkeepd.example.com/api/v1/auth/sso/callback
  google_callback=https://upkeepd.example.com/api/v1/oauth/google/callback
  feeds=https://upkeepd.example.com/feed/{token}
```

Guessing the host from a request header instead would be worse than useless
here: a feed URL that changes depending on which hostname the browser happened
to use is a feed that breaks when someone subscribes from the other one.

### Reaching it from inside and outside your network

Use one hostname with split-horizon DNS, so `upkeepd.example.com` resolves to
the LAN address indoors and the public address outdoors. Both paths then match
`UPKEEPD_BASE_URL`, and one certificate covers both.

Reaching the same instance at a second address, such as
`http://192.168.1.10:8080`, mostly works but has one real limit: with an
`https` base URL the session cookie is marked `Secure`, and a browser will not
send a `Secure` cookie over plain http. Signing in on the plain address then
appears to do nothing. That is the cookie behaving correctly, not a bug, and
split-horizon DNS is the fix rather than weakening the cookie.

Callbacks need nothing special. The provider redirects the browser to the
external URL, and the browser reaches Upkeepd through whichever route your DNS
gives it. Cross-site protection uses the `Sec-Fetch-Site` header, which is
relative to the origin the browser used, so it is unaffected by the proxy.

### What needs a public address

Most of Upkeepd works on a private network. Two features are called by other
companies' servers, not by a browser, so they work only when the internet can
reach `UPKEEPD_BASE_URL`:

- Google Calendar sends change notifications to
  `<UPKEEPD_BASE_URL>/api/v1/webhooks/google`. Without them, sync falls back to
  polling, and edits made in Google reach Upkeepd later.
- A calendar that subscribes to a published feed fetches `/feed/{token}` from
  its own servers. A feed URL on a private address never updates there.

Exposing the instance does not expose the data. Without a session, only the
sign-in page, the feed URLs, the completion links, and these callbacks answer.
Feed URLs and completion links are credentials, as `SECURITY.md` describes.
Keep registration on `invite` on a public instance.

## Reverse proxies

Set `UPKEEPD_TRUSTED_PROXIES` to the network your proxy connects from, as a
comma-separated list of CIDR blocks or addresses. Only then is
`X-Forwarded-For` believed.

Leaving it empty is safe: every request appears to come from the proxy, which
is inconvenient but not exploitable. Setting it too wide is not safe, because
any client inside that range can then forge its own source address for rate
limiting and the audit log.

A CDN proxy in front of your own proxy, such as Cloudflare, adds a hop.
`X-Forwarded-For` then carries the CDN's edge address, and rate limiting and
the audit log group all outside visitors together. To fix this, have your
proxy take the client address from the CDN's own header. Do this only for
requests that come from the CDN's published address ranges. Do not widen
`UPKEEPD_TRUSTED_PROXIES` to cover the CDN.

Examples for Caddy and nginx are in `deploy/`.

When you use a sub-path, keep that prefix in the request sent to Upkeepd.
For example, use Caddy's `handle`, not `handle_path`. Upkeepd mounts its
routes at the path in `UPKEEPD_BASE_URL`.
