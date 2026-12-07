# Security

Upkeepd is a pre-1.0 personal project provided as-is. There are no maintenance,
response-time, support, disclosure, or security-fix commitments.

If you find something you think is a security issue, please **do not open a
public GitHub issue.** Report it privately through GitHub:
[Report a vulnerability](https://github.com/MysticRyuujin/upkeepd/security/advisories/new).
Reports are reviewed on a best-effort basis. There is no bug bounty.

Include the affected revision, configuration, impact, and reproduction steps.
Say whether the behavior lets one household read or change another
household's data, or only affects the reporting user.

By reporting an issue you accept that triage, fixes, and disclosure timing are
entirely at the maintainer's discretion, and that running Upkeepd is at your
own risk.

## Trust boundaries operators must preserve

- `instance.key` in the data directory decrypts every stored secret: calendar
  credentials, the mail relay password, the sign-on and Google client
  secrets, and two-factor seeds. Completion links are derived from it too.
  Protect it like a password. `scripts/backup.sh` puts it in the same archive
  as the database, because a restore needs both. Store that archive like a
  password database.
- Published feed URLs and completion links are bearer credentials. Anyone who
  has one can read the feed or complete the chore. Revoke a feed to take its
  URL back. Revoking a feed that carried completion links, or removing a
  member, also withdraws every completion link the household has issued.
  Calendars that sync or subscribe pick up new links on their next refresh, so
  a calendar that refreshes slowly shows dead links until then.
- Removing a member revokes the feeds they made, and disconnects the calendar
  accounts they connected. The events and tasks written through those accounts
  are removed by a background job. If the provider cannot be reached, the job
  gives up after its retries and deletes the stored credentials anyway.
  Deleting an account as an instance administrator does the same in every
  household the account belongs to.
- Disabling an account revokes its sessions and API tokens. Its feeds stop
  answering and its calendar accounts stop syncing until the account is
  enabled. Enabling restores the feeds and the sync. The user then signs in
  again and creates new tokens. Completion links belong to the household, not
  to the account, so disabling does not affect them. To retire them, revoke a
  feed that carried links or remove the member. Both withdraw every completion
  link of the household.
- Set `UPKEEPD_TRUSTED_PROXIES` only to your reverse proxy's network. A wider
  range lets clients forge their address and get around the per-address login
  throttle. The throttle allows 10 wrong passwords in 15 minutes for one
  account from one address, 50 from one address for all accounts, and 100 for
  one account from all addresses. A client that forges addresses is thus
  held only by the limit of 100, and it can use that limit to block password
  sign-in for an account.
- A reverse proxy's access log must not record query strings, the Referer
  header, or paths that contain `/d/` or `/feed/`. These carry completion
  links, feed URLs, invite tokens, and sign-in callback codes. Upkeepd redacts
  them from its own log, but a proxy logs the original URI.
  [`deploy/nginx/upkeepd.conf`](deploy/nginx/upkeepd.conf) shows how to leave
  them out. nginx and Caddy also write the request URI to their error logs
  when the upstream fails, and Upkeepd cannot change that. Treat proxy error
  logs as sensitive.
- `UPKEEPD_REGISTRATION=open` lets anyone who can reach the server create an
  account. With a public OpenID Connect issuer such as Google, that means
  anyone with an account there.
- The address in `UPKEEPD_ADMIN_EMAIL` is reserved, because a restart makes
  whichever account holds it an administrator. Do not set it to an address
  that an existing non-administrator account holds unless you mean to promote
  that account.
- Without an SMTP relay, an account's address is never confirmed. Such an
  account is taken over, with all its earlier credentials revoked, by the
  first person who proves the address through single sign-on or a password
  reset. Configure a relay on an instance where users do not trust each other.
- CalDAV accounts refuse private network addresses unless the operator sets
  `UPKEEPD_CALDAV_ALLOW_PRIVATE=true` and a household administrator also turns
  on `allow_private` for the account. With the setting on, every household
  administrator can make Upkeepd send requests to hosts on its own network.
  Leave it off on an instance whose households you do not all trust.
- A CalDAV server URL must use HTTPS. Plain HTTP is accepted only for an
  account that may use a private network, and Upkeepd then connects only to a
  private, loopback, or link-local address. Basic auth sends the password in
  clear over HTTP.
- The MCP bridge sends its API token only over HTTPS, or over plain HTTP to a
  loopback address. Set `UPKEEPD_ALLOW_HTTP=true` to send the token over plain
  HTTP to another host.
- Upkeepd sends a CalDAV password only to the scheme, host, and port of the
  server URL the account was connected with. The one exception is a calendar
  home that the server names on another host when the account is connected,
  which is how iCloud works.
- Put public deployments behind TLS.

The credentials in the Compose development files and `deploy/radicale` are
test defaults, not production examples.
