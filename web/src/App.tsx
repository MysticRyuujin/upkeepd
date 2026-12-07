import { useCallback, useEffect, useState, type ReactNode } from "react";
import {
  ApiError,
  api,
  type Capabilities,
  type AssetType,
  type Membership,
  type User,
} from "./api";
import { ChangePassword } from "./ChangePassword";
import { SignIn } from "./SignIn";
import { SecondFactor } from "./SecondFactor";
import { Agenda } from "./Agenda";
import { Calendar } from "./Calendar";
import { TaskList } from "./TaskList";
import { TaskDetail } from "./TaskDetail";
import { Assets } from "./Assets";
import { AssetTypes } from "./AssetTypes";
import { TaskCategories } from "./TaskCategories";
import { AssetDetail } from "./AssetDetail";
import { Settings } from "./Settings";
import { Admin } from "./Admin";
import { NewHousehold } from "./NewHousehold";
import { Avatar } from "./Avatar";
import {
  TokenFlow,
  clearLink,
  tokenFromLocation,
  type TokenKind,
} from "./TokenFlow";
import { dropHeldVerifyToken, heldVerifyToken } from "./verifyToken";
import { noFilter, type AgendaFilter } from "./AgendaFilters";
import {
  applyTheme,
  saveTheme,
  storedTheme,
  watchSystemTheme,
  type Theme,
} from "./theme";
import {
  Alert,
  Breadcrumb,
  Button,
  cx,
  HouseholdScope,
  Spinner,
} from "./ui";
import {
  AdminIcon,
  AgendaIcon,
  AssetsIcon,
  BrandMark,
  CalendarIcon,
  MoonIcon,
  SettingsIcon,
  SunIcon,
  SystemThemeIcon,
  TasksIcon,
} from "./icons";

type View =
  | "agenda"
  | "calendar"
  | "tasks"
  | "assets"
  | "asset-types"
  | "task-categories"
  | "settings"
  | "admin";

/** Route is the one piece of navigation state. Detail screens are pushed onto
 *  the section rather than replacing it, so Back returns where you came from.
 *  A detail carries its own household, because the agenda spans all of them
 *  and a task opened from there may not be in the selected one. */
type Route =
  | { view: View }
  | { view: "task"; householdID: string; id: string; from: View }
  | { view: "asset"; householdID: string; id: string; from: View };

type Auth =
  | { state: "loading" }
  | { state: "error"; message: string }
  | { state: "signed-out" }
  | { state: "second-factor" }
  | {
      state: "signed-in";
      user: User;
      households: Membership[];
      capabilities: Capabilities;
    };

type Section = {
  key: View;
  label: string;
  icon: (props: { size?: number }) => ReactNode;
};

const allSections: Section[] = [
  { key: "agenda", label: "Agenda", icon: AgendaIcon },
  { key: "calendar", label: "Calendar", icon: CalendarIcon },
  { key: "tasks", label: "Tasks", icon: TasksIcon },
  { key: "assets", label: "Assets", icon: AssetsIcon },
  { key: "settings", label: "Settings", icon: SettingsIcon },
];

/** What the thumb row carries. Five is the most it can hold before the labels
 *  stop being readable, so Admin is left off; it stays reachable from
 *  Settings, which is where a server-wide screen belongs anyway. */
const phoneSections: View[] = [
  "agenda",
  "tasks",
  "assets",
  "calendar",
  "settings",
];

/** How much width each screen earns. A list has a reading measure and gets
 *  worse past it; a month grid, an admin table and a detail with two columns
 *  do not. Everything else keeps the measure. */
const widths: Partial<Record<Route["view"], string>> = {
  calendar: "max-w-7xl",
  admin: "max-w-7xl",
  task: "max-w-5xl",
  asset: "max-w-5xl",
  // The index column eats 9rem, so settings needs that back to keep its
  // panels at the same measure as everything else.
  settings: "max-w-4xl",
};

export function App() {
  const [auth, setAuth] = useState<Auth>({ state: "loading" });
  const [household, setHousehold] = useState<string | null>(null);
  const [route, setRoute] = useState<Route>({ view: "agenda" });
  const [theme, setTheme] = useState<Theme>(storedTheme);
  const [filter, setFilter] = useState<AgendaFilter>(noFilter);
  const [creatingHousehold, setCreatingHousehold] = useState(false);

  // An emailed link lands on /invite, /reset or /verify with the token in the
  // fragment, which keeps it out of server logs and the Referer header.
  const [tokenFlow, setTokenFlow] = useState<{
    kind: TokenKind;
    token: string;
  } | null>(() => {
    const fromLink = tokenFromLocation();
    if (fromLink) return fromLink;
    // A confirmation link that was set aside for a single sign-on round trip.
    const held = heldVerifyToken();
    return held ? { kind: "verify", token: held } : null;
  });

  // The held copy is in state now, whether the round trip worked or failed.
  useEffect(() => {
    dropHeldVerifyToken();
  }, []);

  useEffect(() => {
    applyTheme(theme);
    // A "system" preference has to keep following the system, so the page
    // changes with the OS at dusk rather than at the next reload.
    return watchSystemTheme(() => applyTheme(theme));
  }, [theme]);

  // Opening a screen halfway down the page is disorienting, and the old shell
  // did exactly that: leaving the task list scrolled and tapping Assets landed
  // in the middle of the assets.
  useEffect(() => {
    window.scrollTo(0, 0);
  }, [route]);

  const refresh = useCallback(async () => {
    try {
      const me = await api.me();
      setAuth({
        state: "signed-in",
        user: me.user,
        households: me.households,
        capabilities: me.capabilities,
      });
      setHousehold((current) => {
        // Keep the selection unless it has gone away, so a refresh after an
        // edit does not silently jump somewhere else.
        if (current && me.households.some((h) => h.household_id === current))
          return current;
        return me.households[0]?.household_id ?? null;
      });
    } catch (err) {
      if (err instanceof ApiError && err.needsSecondFactor) {
        setAuth({ state: "second-factor" });
        return;
      }
      if (err instanceof ApiError && err.needsAuth) {
        setAuth({ state: "signed-out" });
        return;
      }
      // A server that could not answer says nothing about the session. The
      // first load has no screen to stay on, and the second-factor prompt has
      // already done its work when this runs from it.
      const message =
        err instanceof ApiError ? err.message : "Could not reach the server.";
      setAuth((current) =>
        current.state === "loading" || current.state === "second-factor"
          ? { state: "error", message }
          : current,
      );
    }
  }, []);

  useEffect(() => {
    void refresh();
  }, [refresh]);

  // A password reset is answered before anything else: whoever followed the
  // link cannot necessarily sign in yet.
  if (tokenFlow?.kind === "reset") {
    return (
      <TokenFlow
        kind="reset"
        token={tokenFlow.token}
        signedIn={auth.state === "signed-in"}
        onDone={() => {
          setTokenFlow(null);
          void refresh();
        }}
      />
    );
  }

  if (auth.state === "loading") {
    return (
      <Splash>
        <Spinner label="Opening Upkeepd…" />
      </Splash>
    );
  }

  if (auth.state === "error") {
    return (
      <Splash>
        <Alert>{auth.message}</Alert>
        <Button
          variant="secondary"
          onClick={() => {
            setAuth({ state: "loading" });
            void refresh();
          }}
        >
          Retry
        </Button>
      </Splash>
    );
  }

  if (auth.state === "signed-out") {
    return (
      <SignIn
        onSignedIn={(inviteConsumed) => {
          // Registering with the invitation already joined the household, so
          // the invite screen below must not run against a spent token.
          if (inviteConsumed) {
            setTokenFlow(null);
            clearLink();
          }
          void refresh();
        }}
        inviteToken={tokenFlow?.kind === "invite" ? tokenFlow.token : undefined}
        verifyToken={tokenFlow?.kind === "verify" ? tokenFlow.token : undefined}
      />
    );
  }
  if (auth.state === "second-factor") {
    return <SecondFactor onVerified={refresh} />;
  }

  // Before the invite and household gates: an account still holding a password
  // that was printed to the log has to replace it before it does anything else.
  if (auth.user.must_change_password) {
    return <ChangePassword onChanged={() => void refresh()} />;
  }

  // The server confirms an address only for the account that is signed in, so
  // this waits behind the sign-in screen.
  if (tokenFlow?.kind === "verify") {
    return (
      <TokenFlow
        kind="verify"
        token={tokenFlow.token}
        signedIn
        onDone={() => {
          setTokenFlow(null);
          void refresh();
        }}
      />
    );
  }

  if (tokenFlow?.kind === "invite") {
    return (
      <TokenFlow
        kind="invite"
        token={tokenFlow.token}
        signedIn
        signedInAs={auth.user.email}
        onSignedOut={() => void refresh()}
        onDone={(householdID) => {
          setTokenFlow(null);
          if (householdID) setHousehold(householdID);
          void refresh();
        }}
      />
    );
  }

  // Administration before the household gate, because it is the one screen
  // that is not about a household. An administrator recovering one nobody is
  // left in has no household of their own, and the gate below would otherwise
  // trap them on a form asking them to create one they do not want.
  if (!household && auth.user.is_admin && route.view === "admin") {
    return (
      <AdminOnly
        user={auth.user}
        onBack={() => setRoute({ view: "agenda" })}
        onChanged={() => void refresh()}
      />
    );
  }

  if (!household || creatingHousehold) {
    return (
      <NewHousehold
        canCancel={Boolean(household)}
        email={auth.user.email}
        onCancel={() => setCreatingHousehold(false)}
        onOpenAdmin={
          auth.user.is_admin ? () => setRoute({ view: "admin" }) : undefined
        }
        onCreated={(id) => {
          setCreatingHousehold(false);
          setHousehold(id);
          setRoute({ view: "assets" });
          void refresh();
        }}
      />
    );
  }

  const sections = auth.user.is_admin
    ? [
        ...allSections,
        { key: "admin" as View, label: "Admin", icon: AdminIcon },
      ]
    : allSections;

  // The management pages live under their section rather than beside it, so
  // Assets stays highlighted while Asset types is open.
  const sectionOf: Partial<Record<View, View>> = {
    "asset-types": "assets",
    "task-categories": "tasks",
  };
  const activeSection: View =
    route.view === "task" || route.view === "asset"
      ? route.from
      : (sectionOf[route.view] ?? route.view);

  // Shared definitions change what every member sees, so a plain member gets
  // the pages read-only rather than an action that the server refuses.
  const membership = auth.households.find((m) => m.household_id === household);
  const canManage =
    membership?.role === "owner" || membership?.role === "admin";

  const themeControl = (
    <ThemeToggle
      theme={theme}
      onChange={(next) => {
        setTheme(next);
        saveTheme(next);
      }}
    />
  );

  /* Which household the screen is about, offered only on the screens that are
     actually about one.
   *
   * This used to be a blocklist ("everything except Agenda and Calendar"),
   * which quietly swept in Settings, Admin and the detail screens. Settings is
   * mostly your own account, Admin is the whole server, and a detail screen
   * carries the household of the thing you opened, so on all three the control
   * governed nothing while looking like it governed everything. An allowlist
   * cannot drift that way: a new screen has to ask for it. */
  const householdScope = (
    <HouseholdScope
      value={household}
      households={auth.households}
      onChange={setHousehold}
    />
  );

  const go = (view: View) => setRoute({ view });

  // Temporary access into somebody else's household reads exactly like
  // ordinary membership once you are inside it, which is how an administrator
  // forgets they are there. The banner says whose data this is, until when,
  // and offers the way out.
  const grantBanner = membership?.granted ? (
    <GrantBanner
      membership={membership}
      onClosed={() => {
        setHousehold(null);
        void refresh();
      }}
    />
  ) : null;

  return (
    <div className="min-h-screen bg-paper text-ink">
      <SideNav
        sections={sections}
        active={activeSection}
        onNavigate={go}
        theme={themeControl}
        user={auth.user}
        onOpenAccount={() => go("settings")}
      />

      <div className="lg:pl-60">
        <TopBar theme={themeControl} />

        <main
          className={cx(
            "mx-auto w-full px-4 pt-5 pb-28 sm:px-6 lg:pt-8 lg:pb-16",
            widths[route.view] ?? "max-w-3xl",
          )}
        >
          {grantBanner}
          {route.view === "agenda" && (
            <Agenda
              filter={filter}
              onFilterChange={setFilter}
              onOpenCalendar={() => go("calendar")}
              onOpenTask={(householdID, id) =>
                setRoute({ view: "task", householdID, id, from: "agenda" })
              }
            />
          )}
          {route.view === "calendar" && (
            <Calendar
              filter={filter}
              onFilterChange={setFilter}
              onOpenTask={(householdID, id) =>
                setRoute({ view: "task", householdID, id, from: "calendar" })
              }
            />
          )}
          {route.view === "tasks" && (
            <TaskList
              key={household}
              householdID={household}
              scope={householdScope}
              onManageCategories={() => go("task-categories")}
              onOpenTask={(id) =>
                setRoute({
                  view: "task",
                  householdID: household,
                  id,
                  from: "tasks",
                })
              }
            />
          )}
          {route.view === "assets" && (
            <Assets
              key={household}
              householdID={household}
              scope={householdScope}
              canManage={canManage}
              onManageTypes={() => go("asset-types")}
              onOpenAsset={(id) =>
                setRoute({
                  view: "asset",
                  householdID: household,
                  id,
                  from: "assets",
                })
              }
            />
          )}
          {route.view === "asset-types" && (
            <AssetTypesPage
              householdID={household}
              canManage={canManage}
              onBack={() => go("assets")}
            />
          )}
          {route.view === "task-categories" && (
            <div className="space-y-5">
              <Breadcrumb
                parent="Tasks"
                current="Task categories"
                onBack={() => go("tasks")}
              />
              <TaskCategories householdID={household} canManage={canManage} />
            </div>
          )}
          {route.view === "task" && (
            <TaskDetail
              householdID={route.householdID}
              taskID={route.id}
              onBack={() => setRoute({ view: route.from })}
              onOpenAsset={(id) =>
                setRoute({
                  view: "asset",
                  householdID: route.householdID,
                  id,
                  from: route.from,
                })
              }
            />
          )}
          {route.view === "asset" && (
            <AssetDetail
              key={`${route.householdID}:${route.id}`}
              householdID={route.householdID}
              assetID={route.id}
              canManage={auth.households.some(
                (m) =>
                  m.household_id === route.householdID &&
                  (m.role === "owner" || m.role === "admin"),
              )}
              onBack={() => setRoute({ view: route.from })}
              onOpenAsset={(id) =>
                setRoute({
                  view: "asset",
                  householdID: route.householdID,
                  id,
                  from: route.from,
                })
              }
              onOpenTask={(id) =>
                setRoute({
                  view: "task",
                  householdID: route.householdID,
                  id,
                  from: route.from,
                })
              }
            />
          )}
          {route.view === "settings" && (
            <Settings
              user={auth.user}
              householdID={household}
              households={auth.households}
              onHouseholdChange={setHousehold}
              capabilities={auth.capabilities}
              theme={theme}
              onThemeChange={(next) => {
                setTheme(next);
                saveTheme(next);
              }}
              onNewHousehold={() => setCreatingHousehold(true)}
              onOpenAdmin={auth.user.is_admin ? () => go("admin") : undefined}
              onChanged={refresh}
              onSignedOut={() => setAuth({ state: "signed-out" })}
            />
          )}
          {route.view === "admin" && (
            <Admin
              currentUser={auth.user}
              onHouseholdsChanged={() => void refresh()}
            />
          )}
        </main>
      </div>

      <BottomNav
        sections={sections.filter((s) => phoneSections.includes(s.key))}
        active={activeSection}
        onNavigate={go}
      />
    </div>
  );
}

/** Wordmark. The mark is the app's own check rather than a letter in a box,
 *  so the installed icon and the header read as the same thing. */
function Wordmark({ className = "" }: { className?: string }) {
  return (
    <span className={cx("flex items-center gap-2", className)}>
      <span className="flex size-7 items-center justify-center rounded-md bg-accent text-accent-ink">
        <BrandMark />
      </span>
      <span className="text-base font-semibold tracking-tight text-ink">
        Upkeepd
      </span>
    </span>
  );
}

/** SideNav is the desktop shell. It exists so the content column can stop
 *  pretending a 1440px screen is a phone: nothing here competes with the page
 *  for width, and the page gets all of it. */
function SideNav({
  sections,
  active,
  onNavigate,
  theme,
  user,
  onOpenAccount,
}: {
  sections: Section[];
  active: View;
  onNavigate: (view: View) => void;
  theme: ReactNode;
  user: User;
  onOpenAccount: () => void;
}) {
  return (
    <div className="fixed inset-y-0 left-0 z-30 hidden w-60 flex-col border-r border-line bg-surface lg:flex">
      <div className="px-5 py-5">
        <Wordmark />
      </div>

      <nav aria-label="Sections" className="flex-1 space-y-0.5 px-3">
        {sections.map(({ key, label, icon: Icon }) => {
          const current = active === key;
          return (
            <button
              key={key}
              type="button"
              onClick={() => onNavigate(key)}
              aria-current={current ? "page" : undefined}
              className={cx(
                "flex w-full items-center gap-2.5 rounded-md px-2.5 py-2 text-sm font-medium",
                "transition-colors duration-150 ease-out",
                current
                  ? "bg-accent-wash text-accent"
                  : "text-ink-muted hover:bg-surface-hover hover:text-ink",
              )}
            >
              <Icon size={18} />
              {label}
            </button>
          );
        })}
      </nav>

      <div className="space-y-3 border-t border-line-soft p-3">
        <button
          type="button"
          onClick={onOpenAccount}
          className="flex w-full items-center gap-2.5 rounded-md p-1.5 text-left transition-colors duration-150 hover:bg-surface-hover"
        >
          <Avatar
            userID={user.id}
            name={user.display_name || user.email}
            updatedAt={user.avatar_updated_at}
            size={28}
          />
          <span className="min-w-0 flex-1">
            <span className="block truncate text-sm font-medium text-ink">
              {user.display_name || "Account"}
            </span>
            <span className="block truncate text-xs text-ink-faint">
              {user.email}
            </span>
          </span>
        </button>
        <div className="px-1.5">{theme}</div>
      </div>
    </div>
  );
}

/** TopBar carries the brand and the account-level controls on anything
 *  narrower than a desktop. The sections are not here: they are under the
 *  thumb, at the bottom. */
function TopBar({ theme }: { theme: ReactNode }) {
  return (
    <header className="pt-safe sticky top-0 z-20 border-b border-line bg-paper/85 backdrop-blur-md lg:hidden">
      <div className="mx-auto flex h-14 max-w-3xl items-center gap-3 px-4 sm:px-6">
        <Wordmark className="mr-auto" />
        {theme}
      </div>
    </header>
  );
}

/** BottomNav is where an installed app puts its navigation: within reach of a
 *  thumb, above the home indicator, visible without scrolling back up. */
function BottomNav({
  sections,
  active,
  onNavigate,
}: {
  sections: Section[];
  active: View;
  onNavigate: (view: View) => void;
}) {
  return (
    <nav
      aria-label="Sections"
      className="pb-safe fixed inset-x-0 bottom-0 z-30 border-t border-line bg-surface/95 backdrop-blur-md lg:hidden"
    >
      <div className="mx-auto flex max-w-3xl">
        {sections.map(({ key, label, icon: Icon }) => {
          const current = active === key;
          return (
            <button
              key={key}
              type="button"
              onClick={() => onNavigate(key)}
              aria-current={current ? "page" : undefined}
              className={cx(
                "relative flex flex-1 flex-col items-center gap-1 px-1 pt-2.5 pb-2",
                "text-2xs font-medium transition-colors duration-150 ease-out",
                current ? "text-accent" : "text-ink-faint hover:text-ink-muted",
              )}
            >
              <span
                aria-hidden="true"
                className={cx(
                  "absolute inset-x-3 top-0 h-0.5 rounded-full transition-opacity duration-200",
                  current ? "bg-accent opacity-100" : "opacity-0",
                )}
              />
              <Icon size={20} />
              {label}
            </button>
          );
        })}
      </div>
    </nav>
  );
}

function ThemeToggle({
  theme,
  onChange,
}: {
  theme: Theme;
  onChange: (t: Theme) => void;
}) {
  const options: [Theme, (p: { size?: number }) => ReactNode, string][] = [
    ["light", SunIcon, "Light"],
    ["system", SystemThemeIcon, "Follow the system"],
    ["dark", MoonIcon, "Dark"],
  ];
  return (
    <div
      className="inline-flex items-center gap-0.5 rounded-lg border border-line bg-surface-sunken p-0.5"
      role="group"
      aria-label="Colour theme"
    >
      {options.map(([value, Icon, label]) => {
        const active = theme === value;
        return (
          <button
            key={value}
            type="button"
            onClick={() => onChange(value)}
            aria-pressed={active}
            title={label}
            className={cx(
              "flex size-7 items-center justify-center rounded-md transition-colors duration-150 ease-out",
              active
                ? "bg-surface text-ink shadow-e1"
                : "text-ink-faint hover:text-ink-muted",
            )}
          >
            <Icon size={15} />
            <span className="sr-only">{label}</span>
          </button>
        );
      })}
    </div>
  );
}

export function Splash({ children }: { children: ReactNode }) {
  return (
    <div className="flex min-h-screen flex-col items-center justify-center gap-4 bg-paper text-ink-muted">
      <Wordmark />
      {children}
    </div>
  );
}

/** AssetTypesPage loads the types the management list edits. The list itself
 *  takes them as a prop, because the asset list needs the same rows. */
function AssetTypesPage({
  householdID,
  canManage,
  onBack,
}: {
  householdID: string;
  canManage: boolean;
  onBack: () => void;
}) {
  const [types, setTypes] = useState<AssetType[]>([]);
  const load = useCallback(async () => {
    setTypes(await api.assetTypes(householdID));
  }, [householdID]);

  useEffect(() => {
    void load();
  }, [load]);

  return (
    <div className="space-y-5">
      <Breadcrumb parent="Assets" current="Asset types" onBack={onBack} />
      <AssetTypes
        householdID={householdID}
        types={types}
        canManage={canManage}
        onChanged={load}
      />
    </div>
  );
}

/** Says out loud that this household is not yours.
 *
 * A grant makes somebody else's household read exactly like one of your own,
 * which is how an administrator forgets they are standing in it. The reason
 * they typed is shown back to them, because it is the same sentence the
 * household's members can read in their own record.
 */
function GrantBanner({
  membership,
  onClosed,
}: {
  membership: Membership;
  onClosed: () => void;
}) {
  const [busy, setBusy] = useState(false);
  const expires = membership.grant_expires_at
    ? new Date(membership.grant_expires_at)
    : null;

  return (
    <div className="mb-4 flex flex-wrap items-center justify-between gap-3 rounded-md border border-warn/25 bg-warn-wash px-3 py-2.5 text-sm text-warn">
      <span>
        You are inside <strong>{membership.name}</strong> as an instance
        administrator, not as a member.
        {expires && <> Access ends at {expires.toLocaleTimeString()}.</>}{" "}
        {membership.grant_reason && (
          <>Reason given: {membership.grant_reason}.</>
        )}{" "}
        Its members can see that you are here.
      </span>
      <Button
        size="sm"
        variant="secondary"
        disabled={busy}
        onClick={() => {
          setBusy(true);
          void api
            .adminCloseHousehold(membership.household_id)
            .then(onClosed)
            .finally(() => setBusy(false));
        }}
      >
        Close now
      </Button>
    </div>
  );
}

/** The administration screen for somebody who is in no household.
 *
 * The whole app is otherwise built around one, so this is a bare page rather
 * than the usual shell: there is no household to switch, no agenda to show,
 * and nothing in the navigation would work. The way out is granting yourself
 * a household from the registry below, or creating one.
 */
function AdminOnly({
  user,
  onBack,
  onChanged,
}: {
  user: User;
  onBack: () => void;
  onChanged: () => void;
}) {
  return (
    <div className="min-h-screen bg-paper text-ink">
      <main className="mx-auto w-full max-w-7xl px-4 pt-6 pb-20 sm:px-6">
        <p className="mb-5 text-sm text-ink-muted">
          You are in no household, so this is administration on its own. Add
          yourself to one below, or{" "}
          <button
            type="button"
            className="underline underline-offset-2 hover:text-ink"
            onClick={onBack}
          >
            create a household
          </button>
          .
        </p>
        <Admin currentUser={user} onHouseholdsChanged={onChanged} />
      </main>
    </div>
  );
}
