# Known issues

This file lists open defects and limits. It does not list fixed defects.
Remove an entry in the change that fixes it.
Each entry was checked against the source on 2026-12-06.
The checks were source reading and test runs, not live tests against Google, iCloud, or an OIDC provider.

## Accounts and sign-in

- **Failed logins lock password sign-in for an account.**
  Ten failed password attempts for one address in 15 minutes block password
  sign-in for that account. The block ends when the failures are older than
  15 minutes. Anyone who knows the address can cause it. Passkey and SSO
  sign-in are not affected.

- **Sensitive changes do not ask for the credential again.**
  A signed-in session can change the email address, turn off two-factor, add
  or delete a passkey, and create an API token with no further proof. Only a
  password change asks for the current password.

- **There is no session list.**
  A user cannot see their sessions or revoke one of them. Workaround: change
  the password. That revokes every other session of the account.

- **An unverified account loses its credentials when another person proves its address.**
  This happens when somebody signs in with SSO at that address, or completes a
  password reset for it. Sessions, API tokens, passkeys, two-factor, the
  password, and linked identities are all revoked. On an instance with no
  mail relay, no self-registered account can verify its address, so this
  applies to each of them. Workaround: configure a mail relay.

- **An email change sends mail with no rate limit.**
  Each `PATCH /me` with a new `email` sends a confirmation message to that
  address. The 2-minute limit on `POST /auth/email/send-verification` does not
  apply to it. A signed-in user can send many messages to one address.

- **A disabled account keeps its feeds and calendar accounts.**
  Disabling an account revokes its sessions and blocks sign-in and API tokens.
  The feeds it created stay readable, and the calendar accounts it connected
  continue to sync. Workaround: remove the member from the household, or
  delete the account.

- **Members removed by an earlier build keep their feeds and calendar accounts.**
  Removal now revokes both. A member who was removed before that change keeps
  the feeds and calendar accounts they created. Nothing cleans these up later.
  Workaround: revoke those feeds and disconnect those accounts in Settings.

## Instance administration

- **An administrator's grant does not reach back into what it created.**
  A grant to open a household expires after an hour. Records that the
  administrator creates during that hour stay when the grant ends.
  Connecting an integration and creating a feed are refused for this reason,
  so the gap is narrow. A grant limits access, not consequences.

## Scheduling

- **`due_local` and `tzdb_version` have no drift detector.**
  The `due_local` column ([`localStamp`](../internal/service/occurrence_time.go))
  and the revision's `tzdb_version`
  ([schema](../internal/store/migrations/00001_schema.sql)) exist so that a
  time zone database update can be detected. Nothing compares a stored value
  with a recomputed one, and nothing reads `tzdb_version`. A tzdb change thus
  moves stored occurrences with no report. A detector needs a product
  decision first: move the chores, or report the change and let the user
  choose.

- **Projection top-up can starve.**
  Each tick tops up at most 50 fixed-schedule tasks in a household, in a fixed
  order. A task whose rule gives no later date stays in that list. When a
  household has 50 or more such tasks, its other tasks can stop gaining new
  occurrences. Workaround: archive or reschedule tasks whose rule has ended.

- **A recurrence rule that can never match is slow to evaluate.**
  A rule such as `FREQ=YEARLY;BYMONTH=2;BYMONTHDAY=31` passes validation. Each
  evaluation costs between about 40 and 400 ms of CPU, and the top-up
  evaluates the rule again on each tick. Workaround: reschedule or archive the
  task.

## Meter tasks

- **A meter task with no completion measures from zero.**
  The threshold is counted from the reading at the last completion. Before
  the first completion the baseline is 0, not the reading when the task was
  created. A task on a meter that already reads more than the threshold is
  due at once. Workaround: complete the first occurrence.

- **Skip does not move a meter task that is past its threshold.**
  A skip records no completion, so the baseline stays the same and the task
  is due again at once. Workaround: complete the occurrence, or change the
  schedule.

- **A meter occurrence moved in Google Calendar does not keep its new date.**
  The next reading on that meter retires the moved occurrence and projects
  the forecast date.

- **A shifted meter task that is due now can change date around a weekend.**
  A due-now forecast on a weekend shifts to a business day. Each later
  reading can retire that occurrence and project another date.

- **A deleted meter can make an old completion value look valid.**
  A completion value becomes the baseline only when the task watched one
  meter at that time. When a task watched two meters and one is deleted, the
  old completion looks like a one-meter completion. Its value can then
  become the baseline of the meter that remains.

- **Creating a meter task while its asset is deleted can deadlock.**
  Postgres aborts one of the two requests, and that request returns an
  error. Send the request again.

## Calendar sync

- **A fixed-schedule occurrence moved in Google Calendar is projected again on its original date.**
  The move changes the due date of that occurrence. A later projection sees
  no occurrence on the original date and creates one, so the chore shows
  twice. Workaround: skip the extra occurrence.

- **CalDAV sync writes every event on every sync.**
  There is no check for an unchanged event, and the sync reads the stored
  mapping of each occurrence in a separate query. A large household makes
  each sync slow and loads the server.

- **CalDAV sync is write-only for dates and text.**
  An event that is moved or edited on the server is written over at the next
  sync. Upkeepd writes events, not to-dos, so most CalDAV clients cannot mark
  a chore done. Use the completion link in the event.

- **The calendar home on another origin is not tested against iCloud.**
  Upkeepd lets a CalDAV server name a calendar home on another host when the
  account is connected. iCloud needs this rule. The tests use a stub server
  and Radicale only.

- **A provider change that cannot be applied is dropped after 8 attempts.**
  A sync job that cannot apply one change from Google or a CalDAV server
  fails and runs again. On the eighth attempt it logs the change at the error
  level and continues without it.

## Feeds and completion links

- **Revoking a feed withdraws completion links only when that feed carried them.**
  Revoking a feed with no completion links leaves every completion link of
  the household valid. To withdraw the links, revoke a feed that carries
  them, or remove a member.

## Asset types

- **A new field can take the key of a field that was removed earlier.**
  A field key comes from its label. When a new field has the label of a field
  that was removed in an earlier save, it gets the same key. Assets keep the
  values of removed fields, so the old values show under the new field.

## Operations

- **`scripts/restore.sh` passes the admin database URL on the command line.**
  Other local users can read the URL, with its password, in the process list
  while the restore runs. `scripts/backup.sh` does not have this problem.
  Workaround: put the password in `PGPASSWORD` or `~/.pgpass` and leave it out
  of `UPKEEPD_ADMIN_DATABASE_URL`.

## Frontend

- **Modals do not trap focus.**
  The Tab key can move focus to the page behind an open modal.

- **Requests are not sequenced.**
  When two requests for the same view are in flight, a slow earlier response
  can replace the result of a later one. Reload the view to correct it.

## Test gaps

The source handles these cases, but no test fails if that changes:

- The occurrence row lock in complete, skip, and snooze.
- The sync cursor held back by an apply failure, on the Google Calendar pull
  and the Google Tasks pull.
- The shared batch deadline in the job worker.
- The wait for the job worker at shutdown.
- The credential-epoch check on passkey sign-in.
