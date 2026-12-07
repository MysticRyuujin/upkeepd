// Typed client for the Upkeepd API. The shapes mirror api/openapi.yaml.

export type Role = "owner" | "admin" | "member";

export interface APIToken {
  id: string;
  name: string;
  prefix: string;
  scopes: string[];
  created_at: string;
  last_used_at?: string;
  expires_at?: string;
}

export type ScheduleKind =
  "one_time" | "unscheduled" | "fixed" | "after_completion" | "meter";

export type OccurrenceState =
  | "planned"
  | "open"
  | "snoozed"
  | "completed"
  | "skipped"
  | "cancelled"
  | "superseded";

export interface User {
  id: string;
  email: string;
  display_name: string;
  is_admin: boolean;
  email_verified: boolean;
  /** Set on GET /me only: the account holds a password it was told to
      replace, which is how a generated bootstrap password is retired. */
  must_change_password?: boolean;
  /** Set on your own account only: an address change that waits for the
      link mailed to it. `email` stays the current address until then. */
  pending_email?: string | null;
  /** When the profile picture last changed, or null when there is none. */
  avatar_updated_at: string | null;
}

export interface Household {
  id: string;
  name: string;
  timezone: string;
  unit_system: string;
  /* The server has always sent these; the type simply never said so, which
     is why the edit form had to read them back off the update payload. */
  locale: string;
  week_start: number;
  /** Show open overdue chores on today in synced and subscribed calendars. */
  roll_overdue_events: boolean;
}

export interface Membership {
  household_id: string;
  name: string;
  role: Role;
  timezone?: string;
  unit_system?: string;
  /** An instance administrator's temporary access rather than membership.
   *  The role reads as owner, but it expires and the household can see it, so
   *  the interface says so rather than presenting it as belonging here. */
  granted?: boolean;
  grant_reason?: string;
  grant_expires_at?: string;
}

export interface Capabilities {
  mail: boolean;
  sso: boolean;
  passkeys: boolean;
  /** Whether the instance lets a CalDAV server sit on a private network. */
  caldav_private: boolean;
}

export interface TotpStatus {
  enabled: boolean;
  confirmed_at: string | null;
  recovery_codes_remaining: number;
  /** Whether this account accepts a code by email as a fallback. Independent
   *  of whether the instance can send mail at all. */
  email_backup: boolean;
}

export interface TotpEnrolment {
  /** The base32 seed, for an app that cannot scan. */
  secret: string;
  uri: string;
  /** The otpauth URI as a PNG data URI, ready for an img src. */
  qr: string;
}

/** A task category answers "what area of work is this?". It groups tasks, and
 *  it does not apply to assets. */
export interface TaskCategory {
  id: string;
  name: string;
  icon: string | null;
  color: string | null;
  seeded_slug: string | null;
  sort_order: number;
}

/** What deleting a task category would change. Unlinking tasks is harmless;
 *  deleting a scoped feed breaks whatever calendar subscribes to it. */
export interface TaskCategoryUse {
  tasks: number;
  feeds: number;
}

/** The field types an asset type may declare. Each maps to one control. */
export type FieldType =
  | "text"
  | "number"
  | "date"
  | "url"
  | "boolean"
  | "select"
  | "note"
  | "address";

export interface AssetTypeField {
  key: string;
  label: string;
  type: FieldType;
  options?: string[];
  required?: boolean;
  hint?: string;
}

/** An asset type answers "what is this?" and defines the asset's details. */
export interface AssetType {
  id: string;
  name: string;
  fields: AssetTypeField[];
  catalog_slug: string | null;
  catalog_revision: number | null;
  catalog_update_available: boolean;
}

export interface AssetTypeCatalogEntry {
  slug: string;
  revision: number;
  family: string;
  name: string;
  fields: AssetTypeField[];
  installed_asset_type_id: string | null;
  installed_revision: number | null;
}

export interface AssetTypeCatalogFieldChange {
  kind: "added" | "changed" | "removed";
  key: string;
  before?: AssetTypeField;
  after?: AssetTypeField;
}

export interface AssetTypeCatalogUpdatePreview {
  available: boolean;
  installed_revision: number | null;
  target_revision: number | null;
  changes: AssetTypeCatalogFieldChange[];
  affected_asset_count: number;
  former_value_count: number;
  invalid_value_count: number;
  counts_capped: boolean;
}

export interface Asset {
  id: string;
  name: string;
  notes: string | null;
  asset_type_id: string;
  parent_id: string | null;
  attributes: Record<string, unknown>;
  archived: boolean;
  /** Derived by the server: a required value is missing or an active value no
   *  longer fits its field. Archived assets never report it. */
  needs_details?: boolean;
}

export interface AssetWrite {
  name: string;
  notes?: string | null;
  asset_type_id: string;
  parent_id?: string | null;
  attributes?: Record<string, unknown>;
  archived?: boolean;
}

/** What deleting a household destroys. Nothing survives it, so every count
 *  here is permanent. `members` includes the caller. */
export interface HouseholdDeleteImpact {
  assets: number;
  tasks: number;
  readings: number;
  attachments: number;
  members: number;
}

/** What deleting an asset would change. Children and tasks survive unlinked;
 *  meters, readings, and attachments do not. */
export interface DeleteImpact {
  children: number;
  tasks: number;
  meters: number;
  readings: number;
  attachments: number;
}

export interface Meter {
  id: string;
  asset_id: string;
  name: string;
  unit: string;
  cumulative: boolean;
}

export interface MeterReading {
  id: string;
  value: number;
  observed_at: string;
  source: string;
  note: string | null;
}

/** A stored file or a link to one somewhere else. The file columns are null
 *  on a link, which is what `is_link` says without checking each of them. */
export interface Attachment {
  id: string;
  asset_id: string | null;
  task_id: string | null;
  filename: string | null;
  content_type: string | null;
  byte_size: number | null;
  checksum: string | null;
  link_url: string | null;
  is_link: boolean;
  /** What to call it in a list. Null falls back to the filename, which is
   *  whatever the camera named it. */
  title: string | null;
  note: string | null;
  created_at: string;
}

export interface AttachmentLimits {
  max_bytes: number;
  quota_bytes: number;
  accepted_types: string[];
}

export interface Task {
  id: string;
  title: string;
  notes: string | null;
  task_category_id: string | null;
  asset_id: string | null;
  assigned_to: string | null;
  archived_at: string | null;
  snooze_default_days: number | null;
}

export interface Occurrence {
  id: string;
  task_id: string;
  due_at: string;
  due_timezone: string;
  all_day: boolean;
  window_end_at: string | null;
  snoozed_until: string | null;
  state: OccurrenceState;
  terminal_reason: string | null;
}

export interface AgendaEntry {
  occurrence: Occurrence;
  task: Task;
  /** Derived server-side from the due date and the clock, never stored. */
  overdue: boolean;
  actionable: boolean;
  household_id: string;
  household_name?: string;
  /** The asset this chore is about, if any. */
  asset?: { id: string; name: string };
  /** The top-level asset that asset sits under: the house, the cabin, the
   *  truck. Absent when the chore names no asset, which is a real answer
   *  rather than a gap. */
  location?: { id: string; name: string };
  category?: { id: string; name: string; color: string | null };
}

export type UnscheduledAgendaEntry = Omit<
  AgendaEntry,
  "occurrence" | "overdue" | "actionable"
>;

/** One agenda across every household, with the values its filters need. */
export interface GlobalAgenda {
  entries: AgendaEntry[];
  unscheduled: UnscheduledAgendaEntry[];
  locations: {
    id: string;
    name: string;
    household_id: string;
  }[];
  task_categories: {
    id: string;
    name: string;
    color: string | null;
    household_id: string;
  }[];
  households: { id: string; name: string; timezone: string }[];
}

export interface MeterCondition {
  meter_id: string;
  threshold: number;
}

export interface Schedule {
  kind: ScheduleKind;
  timezone?: string;
  all_day?: boolean;
  local_time?: string;
  rrule?: string;
  due_on?: string;
  interval_days?: number;
  window_days?: number;
  shift?: "none" | "next_business_day" | "previous_business_day";
  season_start?: string;
  season_end?: string;
  meter_conditions?: MeterCondition[];
  meter_interval_days?: number;
}

/** The stored schedule as the server returns it, which is shaped by the
 *  database columns rather than by the write API. */
export interface ScheduleRevision {
  kind: ScheduleKind;
  timezone: string;
  all_day: boolean;
  /** "HH:MM", the same form the write API takes. */
  local_time: string | null;
  rrule: string | null;
  /** "YYYY-MM-DD". */
  due_on: string | null;
  interval_days: number | null;
  window_days: number;
  shift: string;
  season_start: string | null;
  season_end: string | null;
}

export interface Completion {
  id: string;
  occurrence_id: string;
  task_id: string;
  /** When the work happened, which is not always when it was recorded. */
  performed_at: string;
  recorded_at: string;
  note: string | null;
  source: string;
}

export interface TaskDetail {
  task: Task;
  schedule?: ScheduleRevision;
  /** The thresholds live in their own table, so editing a meter schedule
   *  without them would save the form's default over what was configured. */
  meter_conditions?: MeterCondition[];
  occurrences: Occurrence[];
  /** Absent until the chore has been done once. */
  last_completion?: Completion;
}

export interface AssetDetail {
  asset: Asset;
  asset_type: AssetType;
  /** Labels the asset still needs, so the form can name them rather than
   *  making the user hunt for the empty control. */
  missing_details: string[] | null;
  ancestors: Asset[];
  children: Asset[];
  meters: Meter[];
  latest_readings: Record<string, { value: number; observed_at: string }>;
  attachments: Attachment[];
  tasks: Task[];
  delete_impact: DeleteImpact;
}

export interface CompleteResult {
  occurrence: Occurrence;
  already_complete: boolean;
  next_due?: string;
}

export interface ProviderLimits {
  provider: string;
  two_way: boolean;
  completion_via: string;
  caveats: string[];
}

export type CalendarSurface = "events" | "tasks" | "both";

export interface CalendarAccount {
  id: string;
  provider: string;
  display_name: string;
  connected?: boolean;
  created_at?: string;
  needs_reconnect_because?: string;
  /** Why the last sync failed, for a fault a reconnect does not fix. */
  sync_error?: string;
  limits: ProviderLimits;
  /** Which surfaces this account writes to. Google only. */
  surfaces?: CalendarSurface;
  /** What Google granted, which bounds what surfaces may become: widening
   *  past it needs the consent screen rather than this API. */
  surfaces_permitted?: CalendarSurface;
}

export interface CalendarFeed {
  id: string;
  name: string;
  scope: "household" | "user" | "category";
  visibility: "private" | "shared";
  action_links: boolean;
  created_at?: string;
  last_read_at?: string;
}

export interface GoogleGuide {
  redirect_uri: string;
  steps: string[];
  notes: string[];
  configured: boolean;
  push_supported: boolean;
}

export interface Invite {
  id: string;
  email: string;
  role: Role;
  expires_at: string;
  created_at: string;
}

export interface InvitePreview {
  household_name: string;
  email: string;
  role: Role;
  account_exists: boolean;
}

export interface AuthOptions {
  password_reset: boolean;
  passkeys: boolean;
  /** Who may create an account here. "invite" needs the token from an
      invitation link; "closed" means nobody self-serves. */
  registration: "open" | "invite" | "closed";
  sso: { enabled: boolean; label: string };
}

/** WebAuthn ceremony options, passed to the browser as-is once its binary
 *  members are decoded. The inner shape is the spec's, not ours. */
export interface PublicKeyOptions {
  publicKey: {
    challenge: string;
    user: { id: string; name: string; displayName: string };
    allowCredentials?: { id: string; type: string; transports?: string[] }[];
    excludeCredentials?: { id: string; type: string; transports?: string[] }[];
    [key: string]: unknown;
  };
}

export interface Passkey {
  id: string;
  name: string;
  transports: string[];
  /** Whether the credential survives losing the device. */
  synced: boolean;
  /** Whether it can sign in without the account being named first. */
  discoverable: boolean;
  created_at: string;
  last_used_at: string | null;
}

export interface AccountSummary {
  id: string;
  email: string;
  display_name: string;
  is_admin: boolean;
  /** Named by UPKEEPD_ADMIN_EMAIL. The server refuses to demote, disable,
   *  or delete it. */
  configured_admin: boolean;
  disabled: boolean;
  email_verified: boolean;
  /** A completed TOTP enrolment. An abandoned half-setup reads as false. */
  second_factor: boolean;
  household_count: number;
  created_at: string;
  last_seen_at: string | null;
}

export interface HouseholdSummary {
  id: string;
  name: string;
  timezone: string;
  members: number;
  owners: number;
  created_at: string;
  /** No members at all. Every household-scoped route checks membership first,
   *  so such a household has no route of its own left and can only be reached
   *  from the administration screen. */
  orphaned: boolean;
}

export interface AdminMember {
  user_id: string;
  email: string;
  display_name: string;
  role: Role;
  joined_at: string;
}

export interface HouseholdDeleteImpact {
  assets: number;
  tasks: number;
  readings: number;
  attachments: number;
  members: number;
}

export interface AdminHouseholdDetail {
  household: { id: string; name: string; timezone: string };
  impact: HouseholdDeleteImpact;
  members: AdminMember[];
}

export interface AdminGrant {
  household_id: string;
  reason: string;
  granted_at: string;
  expires_at: string;
}

export interface AuditEntry {
  household_id: string | null;
  actor_name: string;
  /** A stable identifier to branch on, such as `admin.household.open`. */
  action: string;
  subject: string;
  subject_id: string | null;
  by_instance_admin: boolean;
  detail: Record<string, unknown>;
  occurred_at: string;
}

export interface SMTPSettings {
  host: string;
  port: number;
  username: string;
  from: string;
  from_name: string;
  tls: "starttls" | "implicit" | "none";
  insecure_skip_verify: boolean;
  /** The password itself is never sent back. */
  has_password: boolean;
}

export interface SSOSettings {
  issuer: string;
  client_id: string;
  label: string;
  allow_signup: boolean;
  /** The client secret itself is never sent back. */
  has_secret: boolean;
}

export interface AdminOverview {
  stats: {
    users: number;
    admins: number;
    mail_configured: boolean;
    sso_configured: boolean;
  };
  version: string;
  mail: {
    configured: boolean;
    from: string;
    /** Pinned by an environment variable, so the screen shows it read-only. */
    from_env: boolean;
    settings: SMTPSettings;
  };
  sso: {
    configured: boolean;
    label: string;
    redirect_uri: string;
    from_env: boolean;
    settings: SSOSettings;
  };
  access: AccessSettings;
  attachments: { max_bytes: number; quota_bytes: number };
}

/** Who may join this instance. The from_env flags are per field: pinning one
    in a compose file leaves the other editable. */
export interface AccessSettings {
  registration: "open" | "invite" | "closed";
  household_creation: "anyone" | "admins";
  registration_from_env: boolean;
  household_creation_from_env: boolean;
}

export interface ImportResult {
  household_id: string;
  task_categories: number;
  asset_types: number;
  assets: number;
  meters: number;
  meter_readings: number;
  tasks: number;
  /** Assets that landed missing a required value. Import does not enforce
   *  required fields, because refusing the record would lose it. */
  incomplete_assets: number;
  warnings: string[];
}

/** ApiError carries the server's stable code so callers branch on it rather
 * than on the message text. */
export class ApiError extends Error {
  constructor(
    readonly status: number,
    readonly code: string,
    message: string,
    readonly field?: string,
    /** Whatever the server sent beside the error, such as the counts behind a
     *  refused delete. */
    readonly details?: Record<string, unknown>,
  ) {
    super(message);
    this.name = "ApiError";
  }

  /** True when the caller is signed out, or has not cleared its second factor. */
  get needsAuth(): boolean {
    return this.code === "unauthenticated" || this.status === 401;
  }

  get needsSecondFactor(): boolean {
    return this.code === "second_factor_required";
  }

  /** True when the instance has no mail relay, which several flows need. */
  get needsMail(): boolean {
    return this.code === "mail_not_configured";
  }

  /** True when a cumulative meter reading was lower than the last one. The
   *  caller can retry with confirmReset once the user has looked. */
  get needsResetConfirmation(): boolean {
    return this.code === "meter_went_backwards";
  }

  /** True when a permanent asset delete would destroy meters or attachments.
   *  The caller shows the counts, then retries with the asset's exact name. */
  get needsDeleteConfirmation(): boolean {
    return this.code === "asset_delete_needs_confirmation";
  }

  /** The impact counts carried by a refused delete. */
  get deleteImpact(): DeleteImpact | undefined {
    return this.details?.impact as DeleteImpact | undefined;
  }

  /** True when a household delete arrived without its exact name. */
  get needsHouseholdConfirmation(): boolean {
    return this.code === "household_delete_needs_confirmation";
  }

  /** True when a household still has members other than the caller. */
  get householdNotEmpty(): boolean {
    return this.code === "household_not_empty";
  }

  /** The counts carried by a refused household delete. */
  get householdImpact(): HouseholdDeleteImpact | undefined {
    return this.details?.impact as HouseholdDeleteImpact | undefined;
  }

  /** True when an asset type still has assets, or is the household's last. */
  get typeInUse(): boolean {
    return this.code === "asset_type_in_use";
  }

  /** True when a setting is pinned by the environment, so the screen should
   *  show it read-only rather than offering an edit that will be refused. */
  get isPinnedByEnv(): boolean {
    return this.message.includes("set by the environment");
  }
}

const base = new URL(
  /* @vite-ignore */ "../api/v1",
  import.meta.url,
).href.replace(/\/$/, "");

/** apiURL builds an absolute API URL, for the few places a link or a form
 *  target is needed rather than a fetch. */
export function apiURL(path: string): string {
  return base + path;
}

function parseFailure(res: Response, text: string): never {
  let parsed: unknown;
  try {
    parsed = text ? JSON.parse(text) : null;
  } catch {
    parsed = null;
  }
  const envelope = parsed as {
    error?: { code?: string; message?: string; field?: string };
  } & Record<string, unknown>;
  const err = envelope?.error;
  throw new ApiError(
    res.status,
    err?.code ?? "unknown",
    err?.message ?? `Request failed with ${res.status}`,
    err?.field,
    envelope,
  );
}

async function request<T>(
  method: string,
  path: string,
  body?: unknown,
): Promise<T> {
  const init: RequestInit = {
    method,
    // The session lives in a cookie, so credentials must ride along even
    // though the request is same-origin.
    credentials: "same-origin",
    headers: {},
  };
  if (body !== undefined) {
    init.headers = { "Content-Type": "application/json" };
    init.body = JSON.stringify(body);
  }

  const res = await fetch(base + path, init);

  if (res.status === 204) return undefined as T;

  const text = await res.text();
  if (!res.ok) return parseFailure(res, text);

  return (text ? JSON.parse(text) : null) as T;
}

/** upload sends multipart/form-data, which fetch must not be given a
 *  Content-Type for: the boundary is generated by the browser. */
async function upload<T>(path: string, form: FormData): Promise<T> {
  return uploadTo<T>("POST", path, form);
}

async function uploadTo<T>(
  method: string,
  path: string,
  form: FormData,
): Promise<T> {
  const res = await fetch(base + path, {
    method,
    credentials: "same-origin",
    body: form,
  });
  const text = await res.text();
  if (!res.ok) return parseFailure(res, text);
  return (text ? JSON.parse(text) : null) as T;
}

export const api = {
  tokens: () => request<APIToken[]>("GET", "/tokens"),
  createToken: (name: string, expires_in_days: number, scopes: string[]) =>
    request<{ id: string; name: string; token: string }>("POST", "/tokens", {
      name,
      expires_in_days,
      scopes,
    }),
  revokeToken: (id: string) => request<void>("DELETE", `/tokens/${id}`),
  register: (
    email: string,
    displayName: string,
    password: string,
    inviteToken?: string,
  ) =>
    request<User>("POST", "/auth/register", {
      email,
      display_name: displayName,
      password,
      ...(inviteToken ? { invite_token: inviteToken } : {}),
    }),

  login: (email: string, password: string) =>
    request<{ user: User; second_factor_required: boolean }>(
      "POST",
      "/auth/login",
      {
        email,
        password,
      },
    ),

  logout: () => request<void>("POST", "/auth/logout"),

  me: () =>
    request<{
      user: User;
      households: Membership[];
      capabilities: Capabilities;
    }>("GET", "/me"),

  updateProfile: (body: { display_name?: string; email?: string }) =>
    request<User>("PATCH", "/me", body),

  setAvatar: (file: File) => {
    const form = new FormData();
    form.append("image", file);
    return uploadTo<void>("PUT", "/me/avatar", form);
  },

  deleteAvatar: () => request<void>("DELETE", "/me/avatar"),

  /** Cache-busted on the account's avatar_updated_at, so a replaced picture is
   *  not served from a stale cache at the same URL. */
  avatarURL: (userID: string, version?: string) =>
    apiURL(
      `/users/${userID}/avatar${version ? `?v=${encodeURIComponent(version)}` : ""}`,
    ),

  authOptions: () => request<AuthOptions>("GET", "/auth/options"),

  /** The SSO flow is a full-page redirect, so this is a URL rather than a
   *  fetch: the browser has to leave and come back. */
  ssoStartURL: (inviteToken?: string) =>
    apiURL(
      "/auth/sso/start" +
        (inviteToken ? `?invite=${encodeURIComponent(inviteToken)}` : ""),
    ),

  forgotPassword: (email: string) =>
    request<{ message: string }>("POST", "/auth/password/forgot", { email }),

  resetPassword: (token: string, password: string) =>
    request<void>("POST", "/auth/password/reset", { token, password }),

  changePassword: (currentPassword: string, newPassword: string) =>
    request<void>("POST", "/auth/password/change", {
      current_password: currentPassword,
      new_password: newPassword,
    }),

  sendVerification: () =>
    request<void>("POST", "/auth/email/send-verification"),

  verifyEmail: (token: string) =>
    request<void>("POST", "/auth/email/verify", { token }),

  previewInvite: (token: string) =>
    request<InvitePreview>(
      "GET",
      `/invites/preview?token=${encodeURIComponent(token)}`,
    ),

  acceptInvite: (token: string) =>
    request<{ household_id: string }>("POST", "/invites/accept", { token }),

  totpStatus: () => request<TotpStatus>("GET", "/auth/2fa"),

  /** Turns the emailed fallback on or off. Switching it off also retires any
   *  code already in flight. */
  setEmailBackup: (enabled: boolean) =>
    request<TotpStatus>("PATCH", "/auth/2fa", { email_backup: enabled }),

  beginTotp: () => request<TotpEnrolment>("POST", "/auth/2fa/begin"),

  /** Replaces the set, so an old one that may be in the wrong hands stops
   *  working. Shown once, like the original. */
  regenerateRecoveryCodes: () =>
    request<{ recovery_codes: string[] }>("POST", "/auth/2fa/recovery-codes"),

  confirmTotp: (code: string) =>
    request<{ recovery_codes: string[] }>("POST", "/auth/2fa/confirm", {
      code,
    }),

  verifySecondFactor: (code: string) =>
    request<void>("POST", "/auth/2fa/verify", { code }),

  disableTotp: () => request<void>("DELETE", "/auth/2fa"),

  secondFactorOptions: () =>
    request<{ passkey: boolean; email: boolean }>("GET", "/auth/2fa/options"),

  /** Mails a code to the address on the account, for somebody who cannot
   *  reach their authenticator. Checked by verifySecondFactor, like the app
   *  code it stands in for. */
  sendSecondFactorEmail: () =>
    request<{ message: string }>("POST", "/auth/2fa/email"),

  /** The WebAuthn ceremonies. Each begin returns options for
   *  navigator.credentials and each finish takes what it produced, passed
   *  through unchanged so the server can hand it straight to its library. */
  passkeys: () => request<Passkey[]>("GET", "/me/passkeys"),

  beginPasskeyRegistration: () =>
    request<PublicKeyOptions>("POST", "/me/passkeys/begin"),

  finishPasskeyRegistration: (name: string, credential: unknown) =>
    request<Passkey>(
      "POST",
      `/me/passkeys/finish?name=${encodeURIComponent(name)}`,
      credential,
    ),

  renamePasskey: (id: string, name: string) =>
    request<void>("PATCH", `/me/passkeys/${id}`, { name }),

  deletePasskey: (id: string) => request<void>("DELETE", `/me/passkeys/${id}`),

  /** Clears a locked-out account's two-factor enrolment. Instance admin only. */
  adminResetSecondFactor: (userID: string) =>
    request<{ was_enrolled: boolean }>(
      "DELETE",
      `/admin/accounts/${userID}/2fa`,
    ),

  beginPasskeyLogin: () =>
    request<PublicKeyOptions>("POST", "/auth/passkey/login/begin"),

  finishPasskeyLogin: (credential: unknown) =>
    request<{ user: User; second_factor_required: boolean }>(
      "POST",
      "/auth/passkey/login/finish",
      credential,
    ),

  beginSecondFactorPasskey: () =>
    request<PublicKeyOptions>("POST", "/auth/2fa/passkey/begin"),

  finishSecondFactorPasskey: (credential: unknown) =>
    request<void>("POST", "/auth/2fa/passkey/finish", credential),

  createHousehold: (name: string, timezone: string) =>
    request<Household>("POST", "/households", { name, timezone }),

  household: (id: string) => request<Household>("GET", `/households/${id}`),

  updateHousehold: (
    id: string,
    body: {
      name: string;
      timezone: string;
      unit_system: string;
      locale?: string;
      week_start?: number;
      roll_overdue_events?: boolean;
    },
  ) => request<Household>("PATCH", `/households/${id}`, body),

  householdDeleteImpact: (id: string) =>
    request<HouseholdDeleteImpact>("GET", `/households/${id}/delete-impact`),

  /** Owner only, and refused while anybody else is still a member. The name
   *  is always required: nothing in a household survives its deletion. */
  deleteHousehold: (id: string, confirmName: string) =>
    request<void>(
      "DELETE",
      `/households/${id}?confirm_name=${encodeURIComponent(confirmName)}`,
    ),

  taskCategories: (id: string) =>
    request<TaskCategory[]>("GET", `/households/${id}/task-categories`),

  createTaskCategory: (id: string, name: string) =>
    request<TaskCategory>("POST", `/households/${id}/task-categories`, {
      name,
    }),

  updateTaskCategory: (id: string, category: TaskCategory) =>
    request<TaskCategory>(
      "PUT",
      `/households/${id}/task-categories/${category.id}`,
      {
        name: category.name,
        icon: category.icon,
        color: category.color,
        sort_order: category.sort_order,
      },
    ),

  taskCategoryUse: (id: string, categoryID: string) =>
    request<TaskCategoryUse>(
      "GET",
      `/households/${id}/task-categories/${categoryID}/use`,
    ),

  deleteTaskCategory: (id: string, categoryID: string) =>
    request<void>("DELETE", `/households/${id}/task-categories/${categoryID}`),

  assets: (id: string, includeArchived = false) =>
    request<Asset[]>(
      "GET",
      `/households/${id}/assets${includeArchived ? "?archived=true" : ""}`,
    ),

  asset: (id: string, assetID: string) =>
    request<AssetDetail>("GET", `/households/${id}/assets/${assetID}`),

  createAsset: (id: string, body: AssetWrite) =>
    request<Asset>("POST", `/households/${id}/assets`, body),

  updateAsset: (id: string, assetID: string, body: AssetWrite) =>
    request<Asset>("PUT", `/households/${id}/assets/${assetID}`, body),

  /** No request body. Without a name it succeeds only when nothing
   *  unrecoverable would go with the asset; otherwise the server answers 409
   *  with the counts and the caller repeats the call with the exact name. */
  deleteAsset: (id: string, assetID: string, confirmName?: string) =>
    request<void>(
      "DELETE",
      `/households/${id}/assets/${assetID}` +
        (confirmName ? `?confirm_name=${encodeURIComponent(confirmName)}` : ""),
    ),

  assetTypes: (id: string) =>
    request<AssetType[]>("GET", `/households/${id}/asset-types`),

  createAssetType: (
    id: string,
    body: { name: string; fields: AssetTypeField[] },
  ) => request<AssetType>("POST", `/households/${id}/asset-types`, body),

  updateAssetType: (
    id: string,
    assetTypeID: string,
    body: { name: string; fields: AssetTypeField[] },
  ) =>
    request<AssetType>(
      "PUT",
      `/households/${id}/asset-types/${assetTypeID}`,
      body,
    ),

  deleteAssetType: (id: string, assetTypeID: string) =>
    request<void>("DELETE", `/households/${id}/asset-types/${assetTypeID}`),

  assetTypeCatalog: (id: string) =>
    request<AssetTypeCatalogEntry[]>(
      "GET",
      `/households/${id}/asset-type-catalog`,
    ),

  installAssetTypeCatalogEntry: (id: string, slug: string, name?: string) =>
    request<AssetType>(
      "PUT",
      `/households/${id}/asset-type-catalog/${encodeURIComponent(slug)}`,
      name ? { name } : {},
    ),

  assetTypeCatalogUpdate: (id: string, assetTypeID: string) =>
    request<AssetTypeCatalogUpdatePreview>(
      "GET",
      `/households/${id}/asset-types/${assetTypeID}/catalog-update`,
    ),

  applyAssetTypeCatalogUpdate: (
    id: string,
    assetTypeID: string,
    revision: number,
  ) =>
    request<AssetType>(
      "PUT",
      `/households/${id}/asset-types/${assetTypeID}/catalog-definition`,
      { revision },
    ),

  attachmentLimits: () =>
    request<AttachmentLimits>("GET", "/attachments/limits"),

  attachments: (id: string) =>
    request<Attachment[]>("GET", `/households/${id}/attachments`),

  uploadAttachment: (
    id: string,
    file: File,
    owner: { assetID?: string; taskID?: string; title?: string; note?: string },
  ) => {
    const form = new FormData();
    form.append("file", file);
    if (owner.assetID) form.append("asset_id", owner.assetID);
    if (owner.taskID) form.append("task_id", owner.taskID);
    if (owner.title) form.append("title", owner.title);
    if (owner.note) form.append("note", owner.note);
    return upload<Attachment>(`/households/${id}/attachments`, form);
  },

  /** Records a document that lives elsewhere, such as a shared Drive folder.
   *  It stores no bytes, so it uses none of the household's quota. */
  addAttachmentLink: (
    id: string,
    body: {
      url: string;
      asset_id?: string;
      task_id?: string;
      title?: string;
      note?: string;
    },
  ) => request<Attachment>("POST", `/households/${id}/attachment-links`, body),

  updateAttachment: (
    id: string,
    attachmentID: string,
    body: { title?: string; note?: string; url?: string },
  ) =>
    request<Attachment>(
      "PATCH",
      `/households/${id}/attachments/${attachmentID}`,
      body,
    ),

  attachmentURL: (id: string, attachmentID: string, download = false) =>
    apiURL(
      `/households/${id}/attachments/${attachmentID}${download ? "?download=1" : ""}`,
    ),

  deleteAttachment: (id: string, attachmentID: string) =>
    request<void>("DELETE", `/households/${id}/attachments/${attachmentID}`),

  meters: (id: string) => request<Meter[]>("GET", `/households/${id}/meters`),

  createMeter: (
    id: string,
    body: {
      asset_id: string;
      name: string;
      unit: string;
      cumulative?: boolean;
    },
  ) => request<Meter>("POST", `/households/${id}/meters`, body),

  updateMeter: (
    id: string,
    meterID: string,
    body: { name: string; unit: string; cumulative: boolean },
  ) => request<Meter>("PUT", `/households/${id}/meters/${meterID}`, body),

  deleteMeter: (id: string, meterID: string) =>
    request<void>("DELETE", `/households/${id}/meters/${meterID}`),

  meterReadings: (id: string, meterID: string) =>
    request<MeterReading[]>(
      "GET",
      `/households/${id}/meters/${meterID}/readings`,
    ),

  addReading: (
    id: string,
    meterID: string,
    value: number,
    opts: { observedAt?: string; confirmReset?: boolean } = {},
  ) =>
    request<void>("POST", `/households/${id}/meters/${meterID}/readings`, {
      value,
      ...(opts.observedAt ? { observed_at: opts.observedAt } : {}),
      // Only sent once the user has been shown the previous reading and
      // said the counter really was replaced.
      ...(opts.confirmReset ? { confirm_reset: true } : {}),
    }),

  tasks: (id: string) => request<Task[]>("GET", `/households/${id}/tasks`),

  task: (id: string, taskID: string) =>
    request<TaskDetail>("GET", `/households/${id}/tasks/${taskID}`),

  createTask: (
    id: string,
    body: {
      title: string;
      notes?: string;
      task_category_id?: string;
      asset_id?: string;
      schedule: Schedule;
    },
  ) => request<Task>("POST", `/households/${id}/tasks`, body),

  updateTask: (
    id: string,
    taskID: string,
    body: {
      title?: string;
      notes?: string | null;
      task_category_id?: string | null;
      asset_id?: string | null;
      archived?: boolean;
      snooze_default_days?: number | null;
    },
  ) => request<Task>("PATCH", `/households/${id}/tasks/${taskID}`, body),

  deleteTask: (id: string, taskID: string) =>
    request<void>("DELETE", `/households/${id}/tasks/${taskID}`),

  /** The next few dates a schedule would produce, from the same code the
   *  scheduler runs. A preview computed any other way would drift from it. */
  previewSchedule: (id: string, schedule: Schedule) =>
    request<{ dates: string[]; forecast: boolean }>(
      "POST",
      `/households/${id}/schedule/preview`,
      schedule,
    ),

  reschedule: (id: string, taskID: string, schedule: Schedule) =>
    request<void>(
      "PUT",
      `/households/${id}/tasks/${taskID}/schedule`,
      schedule,
    ),

  agenda: (id: string, days = 30) =>
    request<AgendaEntry[]>("GET", `/households/${id}/agenda?days=${days}`),

  /** The whole agenda, every household. A household is who you share with,
   *  not where a thing is, so this is the view that matches how people
   *  actually think about their chores. */
  globalAgenda: (days = 30, includeCompleted = false) =>
    request<GlobalAgenda>(
      "GET",
      `/agenda?days=${days}` +
        (includeCompleted ? "&include_completed=true" : ""),
    ),

  complete: (
    id: string,
    occurrenceID: string,
    body: { performed_at?: string; meter_value?: number } = {},
  ) =>
    request<CompleteResult>(
      "POST",
      `/households/${id}/occurrences/${occurrenceID}/complete`,
      body,
    ),

  skip: (id: string, occurrenceID: string, reason?: string) =>
    request<Occurrence>(
      "POST",
      `/households/${id}/occurrences/${occurrenceID}/skip`,
      {
        reason: reason ?? "",
      },
    ),

  /** With no argument the server applies the task's own default, which is why
   *  the plain Snooze button sends an empty body. */
  snooze: (
    id: string,
    occurrenceID: string,
    opts: { days?: number; until?: string } = {},
  ) =>
    request<Occurrence>(
      "POST",
      `/households/${id}/occurrences/${occurrenceID}/snooze`,
      opts,
    ),

  members: (id: string) =>
    request<{ user: User; role: Role; joined_at: string }[]>(
      "GET",
      `/households/${id}/members`,
    ),

  setMemberRole: (id: string, userID: string, role: Role) =>
    request<{ user_id: string; role: Role }>(
      "PATCH",
      `/households/${id}/members/${userID}`,
      { role },
    ),

  removeMember: (id: string, userID: string) =>
    request<void>("DELETE", `/households/${id}/members/${userID}`),

  invites: (id: string) =>
    request<Invite[]>("GET", `/households/${id}/invites`),

  createInvite: (id: string, email: string, role: Role) =>
    request<Invite>("POST", `/households/${id}/invites`, { email, role }),

  revokeInvite: (id: string, inviteID: string) =>
    request<void>("DELETE", `/households/${id}/invites/${inviteID}`),

  exportURL: (id: string) => apiURL(`/households/${id}/export`),

  importHousehold: (doc: unknown) =>
    request<ImportResult>("POST", "/households/import", doc),

  adminOverview: () => request<AdminOverview>("GET", "/admin"),

  adminAccounts: () => request<AccountSummary[]>("GET", "/admin/accounts"),

  adminUpdateAccount: (
    userID: string,
    body: { is_admin?: boolean; disabled?: boolean },
  ) => request<AccountSummary>("PATCH", `/admin/accounts/${userID}`, body),

  adminDeleteAccount: (userID: string) =>
    request<void>("DELETE", `/admin/accounts/${userID}`),

  adminHouseholds: () =>
    request<HouseholdSummary[]>("GET", "/admin/households"),

  adminHousehold: (householdID: string) =>
    request<AdminHouseholdDetail>("GET", `/admin/households/${householdID}`),

  adminHouseholdMembers: (householdID: string) =>
    request<AdminMember[]>("GET", `/admin/households/${householdID}/members`),

  adminAddHouseholdMember: (
    householdID: string,
    body: { user_id: string; role?: Role },
  ) =>
    request<AdminMember>(
      "POST",
      `/admin/households/${householdID}/members`,
      body,
    ),

  adminSetHouseholdMemberRole: (
    householdID: string,
    userID: string,
    role: Role,
  ) =>
    request<void>(
      "PATCH",
      `/admin/households/${householdID}/members/${userID}`,
      {
        role,
      },
    ),

  adminRemoveHouseholdMember: (householdID: string, userID: string) =>
    request<void>(
      "DELETE",
      `/admin/households/${householdID}/members/${userID}`,
    ),

  adminDeleteHousehold: (householdID: string, confirmName: string) =>
    request<void>(
      "DELETE",
      `/admin/households/${householdID}?confirm_name=${encodeURIComponent(confirmName)}`,
    ),

  adminOpenHousehold: (householdID: string, reason: string) =>
    request<AdminGrant>("POST", `/admin/households/${householdID}/open`, {
      reason,
    }),

  adminCloseHousehold: (householdID: string) =>
    request<void>("DELETE", `/admin/households/${householdID}/open`),

  adminAudit: (limit = 100) =>
    request<AuditEntry[]>("GET", `/admin/audit?limit=${limit}`),

  householdAudit: (householdID: string, limit = 100) =>
    request<AuditEntry[]>(
      "GET",
      `/households/${householdID}/audit?limit=${limit}`,
    ),

  adminSaveSMTP: (body: {
    host: string;
    port?: number;
    username?: string;
    password?: string;
    from: string;
    from_name?: string;
    tls?: string;
    insecure_skip_verify?: boolean;
  }) => request<AdminOverview>("PUT", "/admin/settings/smtp", body),

  adminClearSMTP: () => request<void>("DELETE", "/admin/settings/smtp"),

  adminSaveSSO: (body: {
    issuer: string;
    client_id: string;
    client_secret?: string;
    label?: string;
    allow_signup?: boolean;
  }) => request<AdminOverview>("PUT", "/admin/settings/sso", body),

  adminSaveAccess: (body: {
    registration: string;
    household_creation: string;
  }) => request<AdminOverview>("PUT", "/admin/settings/access", body),

  adminClearSSO: () => request<void>("DELETE", "/admin/settings/sso"),

  adminTestMail: (to?: string) =>
    request<{ sent_to: string }>("POST", "/admin/mail/test", { to: to ?? "" }),

  googleGuide: () => request<GoogleGuide>("GET", "/integrations/google"),

  configureGoogle: (clientID: string, clientSecret: string) =>
    request<void>("PUT", "/integrations/google", {
      client_id: clientID,
      client_secret: clientSecret,
    }),

  calendarAccounts: (id: string) =>
    request<CalendarAccount[]>("GET", `/households/${id}/calendar-accounts`),

  connectGoogle: (id: string, surfaces: CalendarSurface) =>
    request<{ authorization_url: string }>(
      "POST",
      `/households/${id}/calendar-accounts/google`,
      { surfaces },
    ),

  setCalendarSurfaces: (
    householdID: string,
    accountID: string,
    surfaces: CalendarSurface,
  ) =>
    request<{ id: string; surfaces: CalendarSurface }>(
      "PATCH",
      `/households/${householdID}/calendar-accounts/${accountID}`,
      { surfaces },
    ),

  connectCalDAV: (
    id: string,
    body: {
      display_name: string;
      server_url: string;
      username: string;
      password: string;
      allow_private: boolean;
    },
  ) =>
    request<CalendarAccount>(
      "POST",
      `/households/${id}/calendar-accounts/caldav`,
      body,
    ),

  disconnectCalendar: (id: string, accountID: string) =>
    request<void>("DELETE", `/households/${id}/calendar-accounts/${accountID}`),

  syncCalendar: (id: string, accountID: string) =>
    request<void>(
      "POST",
      `/households/${id}/calendar-accounts/${accountID}/sync`,
    ),

  feeds: (id: string) =>
    request<CalendarFeed[]>("GET", `/households/${id}/feeds`),

  createFeed: (id: string, name: string, actionLinks: boolean) =>
    request<CalendarFeed & { url: string; notice: string }>(
      "POST",
      `/households/${id}/feeds`,
      {
        name,
        scope: "household",
        visibility: "private",
        action_links: actionLinks,
      },
    ),

  revokeFeed: (id: string, feedID: string) =>
    request<void>("DELETE", `/households/${id}/feeds/${feedID}`),
};
