# Known issues

This file lists open defects and limits. It does not list fixed defects.
Remove an entry in the change that fixes it.
Each entry was checked against the source on 2026-12-07.
The checks were source reading and test runs, not live tests against Google, iCloud, or an OIDC provider.

## Accounts and sign-in

- **Many failed logins from many addresses lock password sign-in for an account.**
  Ten failed password attempts for one account from one source address in 15
  minutes block that address only. One hundred failed attempts for one account
  from all addresses block password sign-in for that account. A person who
  controls ten addresses can cause it. Behind a proxy that is not in
  `UPKEEPD_TRUSTED_PROXIES`, all users share one address, so ten failures
  block the account for everyone. Passkey and SSO sign-in are not affected.

- **There is no session list.**
  A user cannot see their sessions or revoke one of them. Workaround: change
  the password. That revokes every other session of the account.

- **An unverified account loses its credentials when another person proves its address.**
  This happens when somebody signs in with SSO at that address, or completes a
  password reset for it. Sessions, API tokens, passkeys, two-factor, the
  password, and linked identities are all revoked. On an instance with no
  mail relay, no self-registered account can verify its address, so this
  applies to each of them. Workaround: configure a mail relay.

- **A disabled account does not withdraw completion links.**
  While an account is disabled, its feeds return 404 and its calendar accounts
  do not sync. Completion links stay valid, because a link belongs to the
  household and not to a feed. Events already written to its calendars stay
  there. Workaround: remove the member from the household, or revoke a feed
  that carries completion links.

## Instance administration

- **An administrator's grant does not reach back into what it created.**
  A grant to open a household expires after an hour. Records that the
  administrator creates during that hour stay when the grant ends.
  Connecting an integration and creating a feed are refused for this reason,
  so the gap is narrow. A grant limits access, not consequences.

## Scheduling

- **The time zone correction needs a readable tzdb version.**
  After a time zone database update, future occurrences move so that their
  local time stays the same. The check compares the release name. When the
  host has no `+VERSION` or `tzdata.zi` file, the name is `unknown` and never
  changes, so no correction runs. The container image has the file.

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

- **A meter reset does not restart the count.**
  The threshold is counted from a stored reading. When a meter is replaced and
  its reading is reset to a lower value, the count still starts at the old
  reading, so the task comes due late. Workaround: complete or skip the task
  after the reset.

- **A deleted meter can make an old completion value look valid.**
  A completion value becomes the baseline only when the task watched one
  meter at that time. When a task watched two meters and one is deleted, the
  old completion looks like a one-meter completion. Its value can then
  become the baseline of the meter that remains.

- **Creating a meter task while its asset is deleted can deadlock.**
  Postgres aborts one of the two requests, and that request returns an
  error. Send the request again.

## Calendar sync

- **An import does not keep a meter baseline or a calendar move.**
  An imported meter task with no completion counts from the latest imported
  reading. An occurrence that was moved in Google Calendar or Google Tasks returns to the date
  its schedule gives.

- **A CalDAV object deleted on the server can stay deleted.**
  When the server has no sync-collection report, the sync does not detect a
  deletion, so the event stays deleted while its chore is open.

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

- **A field removed by mistake cannot be added back with the same key.**
  When assets hold values under the key of a removed field, a save that adds
  a field with that key returns 409 `asset_field_key_in_use`. The values stay
  under Former details. There is no way to attach them to a field again.

- **A catalog update can add a field whose key holds former values.**
  `PUT /asset-types/{id}` refuses such a key.
  `PUT /asset-types/{id}/catalog-definition` does not, so former values can
  show under a field that a catalog update adds.

## Import and export

- **An import is not atomic.**
  One transaction writes the household, its categories, asset types, assets,
  and meters. Tasks, their history, and links are written after that commit,
  one at a time. When the client disconnects or the server stops in that
  phase, the new household stays with only part of its tasks. Workaround:
  delete the new household and import the file again.

## Frontend

- **Modals do not trap focus.**
  The Tab key can move focus to the page behind an open modal.

- **Requests are not sequenced.**
  When two requests for the same view are in flight, a slow earlier response
  can replace the result of a later one. Reload the view to correct it.

## Test gaps

The source handles this case, but no test fails if that changes:

- The wait for the job worker in `serve()` at shutdown. `Worker.Run` is
  tested. The `select` on `workerDone` in `cmd/upkeepd/main.go` is not.
