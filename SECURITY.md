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

- `instance.key` in the data directory decrypts every stored calendar and
  notification credential. Protect it like a password, and back it up apart
  from the database.
- Published feed URLs and emailed completion links are bearer credentials.
  Anyone who has one can read the feed or complete the chore.
- Set `UPKEEPD_TRUSTED_PROXIES` only to your reverse proxy's network. A wider
  range lets clients forge their address and get around the per-address login
  throttle.
- `UPKEEPD_REGISTRATION=open` lets anyone who can reach the server create an
  account. With a public OpenID Connect issuer such as Google, that means
  anyone with an account there.
- The address in `UPKEEPD_ADMIN_EMAIL` is reserved, because a restart makes
  whichever account holds it an administrator. Do not set it to an address
  that an existing non-administrator account holds unless you mean to promote
  that account.
- Without an SMTP relay, an account's address is never confirmed. Such an
  account is taken over, with all its earlier credentials revoked, by the
  first person who proves the address through single sign-on. Configure a
  relay on an instance where users do not trust each other.
- Notification channels and CalDAV accounts refuse private network addresses
  unless a household or user turns on `allow_private`. Turn it on only for
  servers you control.
- Put public deployments behind TLS.

The credentials in the Compose development files and `deploy/radicale` are
test defaults, not production examples.
