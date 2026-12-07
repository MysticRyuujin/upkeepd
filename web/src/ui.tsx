import { useEffect, useRef, useState, type ReactNode } from "react";
import { BrandMark, CheckIcon, CloseIcon } from "./icons";

/* Every color here is a role from index.css, never a shade. A component that
   writes bg-white needs a dark: twin beside it and breaks the day someone
   forgets one; bg-surface cannot. */

/** cx joins class fragments with exactly one space.
 *
 * Concatenating class strings by hand is how a missing trailing space turns
 * "opacity-50" + "bg-accent" into the single unknown class
 * "opacity-50bg-accent", which Tailwind emits nothing for and no typechecker
 * catches. Joining is the only safe way to build one of these. */
export function cx(...parts: (string | false | null | undefined)[]): string {
  return parts.filter(Boolean).join(" ");
}

/** Card is a raised panel: a form, a settings section, a summary. Lists do not
 *  use it. A card per row turns a list into a stack of boxes, which costs a
 *  border and eight pixels of padding per item and hides the alignment that
 *  makes a list scannable. Use List for those. */
export function Card({
  children,
  className = "",
}: {
  children: ReactNode;
  className?: string;
}) {
  return (
    <div
      className={cx(
        "rounded-lg border border-line bg-surface shadow-e1",
        className.includes("p-") ? "" : "p-4 sm:p-5",
        className,
      )}
    >
      {children}
    </div>
  );
}

/** List is one bordered container with hairline-separated rows, which is what
 *  lets titles, dates and actions line up down the page. */
export function List({
  children,
  className = "",
  ...rest
}: React.HTMLAttributes<HTMLUListElement>) {
  return (
    <ul
      {...rest}
      className={cx(
        "divide-y divide-line-soft overflow-hidden rounded-lg border border-line bg-surface shadow-e1",
        className,
      )}
    >
      {children}
    </ul>
  );
}

const buttonBase = cx(
  "ui-btn inline-flex select-none items-center justify-center gap-1.5 rounded-md",
  "font-medium whitespace-nowrap",
  "transition-[background-color,border-color,color,box-shadow] duration-150 ease-out",
  "disabled:pointer-events-none disabled:opacity-45",
);

const buttonVariants = {
  primary:
    "bg-accent text-accent-ink shadow-e1 hover:bg-accent-hover active:brightness-95",
  secondary:
    "border border-line-strong/60 bg-surface text-ink shadow-e1 hover:border-line-strong hover:bg-surface-hover",
  ghost: "text-ink-muted hover:bg-surface-hover hover:text-ink",
  danger:
    "border border-danger/45 bg-surface text-danger shadow-e1 hover:border-danger/70 hover:bg-danger-wash",
  subtle: "bg-surface-sunken text-ink hover:bg-surface-hover",
};

const buttonSizes = {
  sm: "h-8 px-2.5 text-xs",
  md: "h-10 px-3.5 text-sm",
  lg: "h-11 px-5 text-base",
};

export function Button({
  children,
  variant = "primary",
  size = "md",
  ...rest
}: React.ButtonHTMLAttributes<HTMLButtonElement> & {
  variant?: keyof typeof buttonVariants;
  size?: keyof typeof buttonSizes;
}) {
  return (
    <button
      type={rest.type ?? "button"}
      {...rest}
      className={cx(
        buttonBase,
        buttonSizes[size],
        buttonVariants[variant],
        rest.className,
      )}
    >
      {children}
    </button>
  );
}

/** IconButton is a square control carrying a drawn glyph. The label is
 *  required rather than optional, because an icon with no name is invisible to
 *  anyone not looking at it. */
export function IconButton({
  icon,
  label,
  variant = "ghost",
  size = "md",
  ...rest
}: Omit<React.ButtonHTMLAttributes<HTMLButtonElement>, "children"> & {
  icon: ReactNode;
  label: string;
  variant?: keyof typeof buttonVariants;
  size?: "sm" | "md";
}) {
  return (
    <button
      type={rest.type ?? "button"}
      aria-label={label}
      title={label}
      {...rest}
      className={cx(
        buttonBase,
        size === "sm" ? "size-8" : "size-10",
        buttonVariants[variant],
        rest.className,
      )}
    >
      {icon}
    </button>
  );
}

/** Segmented is a set of mutually exclusive views of the same list: all, dated,
 *  undated. It is one control rather than a row of buttons, so it does not read
 *  as three separate things to press. */
export function Segmented<T extends string>({
  value,
  options,
  onChange,
  label,
}: {
  value: T;
  options: { value: T; label: string; count?: number }[];
  onChange: (next: T) => void;
  label: string;
}) {
  return (
    <div
      role="group"
      aria-label={label}
      className="inline-flex items-center gap-0.5 rounded-lg border border-line bg-surface-sunken p-0.5"
    >
      {options.map((option) => {
        const active = option.value === value;
        return (
          <button
            key={option.value}
            type="button"
            onClick={() => onChange(option.value)}
            aria-pressed={active}
            className={cx(
              "ui-btn inline-flex h-8 items-center gap-1.5 rounded-md px-2.5 text-xs font-medium",
              "transition-colors duration-150 ease-out",
              active
                ? "bg-surface text-ink shadow-e1"
                : "text-ink-muted hover:text-ink",
            )}
          >
            {option.label}
            {option.count !== undefined && (
              <span
                className={cx(
                  "tnum tabular-nums",
                  active ? "text-ink-faint" : "text-ink-faint/80",
                )}
              >
                {option.count}
              </span>
            )}
          </button>
        );
      })}
    </div>
  );
}

export function Field({
  label,
  hint,
  children,
}: {
  label: string;
  hint?: string;
  children: ReactNode;
}) {
  return (
    <label className="block">
      <span className="mb-1.5 block text-xs font-semibold tracking-wide text-ink-muted">
        {label}
      </span>
      {children}
      {hint && (
        <span className="mt-1.5 block text-xs text-ink-faint">{hint}</span>
      )}
    </label>
  );
}

/* line-strong rather than line: the edge of a control is the only thing saying
   where it starts, so it has to clear 3:1 on its own. A separator does not. */
const fieldClass = cx(
  "w-full rounded-md border border-line-strong/55 bg-surface text-sm text-ink",
  "shadow-[inset_0_1px_1px_rgb(22_24_26_/_0.03)]",
  "placeholder:text-ink-faint",
  "transition-[border-color,box-shadow] duration-150 ease-out",
  "hover:border-line-strong/80",
  "focus:border-accent focus:outline-none focus:ring-2 focus:ring-accent/25",
);

export const inputClass = cx(fieldClass, "px-3 py-2");

/** A native select draws its own arrow in a colour nobody chose, so the arrow
 *  is drawn here and the native one is turned off. */
const caretClass = cx(
  "appearance-none bg-[length:1rem] bg-[right_0.6rem_center] bg-no-repeat",
  "bg-[image:var(--select-caret)]",
);

export const selectClass = cx(fieldClass, caretClass, "px-3 py-2 pr-9");

/** The 32px select for table rows and toolbars. It is a separate class, not
 *  selectClass plus "h-8 py-0": cx only joins names, so the py-2 already in
 *  selectClass won on stylesheet order and left 14px for a 20px line, which
 *  clipped the text. The caller adds the left padding (pl-3, or more for a
 *  glyph), for the same reason. */
export const selectCompactClass = cx(fieldClass, caretClass, "h-8 pr-8");

const webURLPattern = /\bhttps?:\/\/[^\s<]+/gi;

function linkEnd(value: string): number {
  let end = value.length;
  const pairs: [string, string][] = [
    ["(", ")"],
    ["[", "]"],
    ["{", "}"],
  ];
  while (end > 0) {
    if (/[.,!?;:'"]/.test(value[end - 1]!)) {
      end--;
      continue;
    }
    let unmatchedClose = false;
    for (const [open, close] of pairs) {
      if (value[end - 1] !== close) continue;
      const text = value.slice(0, end);
      if (text.split(close).length > text.split(open).length) {
        end--;
        unmatchedClose = true;
      }
    }
    if (!unmatchedClose) break;
  }
  return end;
}

export function LinkifiedText({ text }: { text: string }) {
  const parts: ReactNode[] = [];
  let cursor = 0;

  for (const match of text.matchAll(webURLPattern)) {
    const start = match.index;
    const value = match[0];
    const end = linkEnd(value);
    const url = value.slice(0, end);
    parts.push(text.slice(cursor, start));
    parts.push(
      <a
        key={start}
        className="break-words text-accent underline decoration-accent/35 underline-offset-2 hover:decoration-accent"
        href={url}
        target="_blank"
        rel="noreferrer noopener"
      >
        {url}
      </a>,
    );
    cursor = start + end;
  }
  parts.push(text.slice(cursor));
  return <>{parts}</>;
}

/** Alert renders a failure. The alert role means a screen reader announces it
 *  without the user having to hunt for what went wrong. */
export function Alert({ children }: { children: ReactNode }) {
  if (!children) return null;
  return (
    <p
      role="alert"
      className="flex items-start gap-2 rounded-md border border-danger/25 bg-danger-wash px-3 py-2.5 text-sm text-danger"
    >
      <span className="mt-px shrink-0">
        <AlertGlyph />
      </span>
      <span className="min-w-0">{children}</span>
    </p>
  );
}

function AlertGlyph() {
  return (
    <svg
      width="16"
      height="16"
      viewBox="0 0 24 24"
      fill="none"
      stroke="currentColor"
      strokeWidth={1.75}
      strokeLinecap="round"
      strokeLinejoin="round"
      aria-hidden="true"
    >
      <path d="M12 4.5 21 19.5H3L12 4.5Z" />
      <path d="M12 10v4" />
      <circle cx="12" cy="16.75" r="0.9" fill="currentColor" stroke="none" />
    </svg>
  );
}

/** Notice is the counterpart to Alert for something that went right, or for a
 *  standing condition the user should know about but need not fix. */
export function Notice({
  children,
  tone = "info",
}: {
  children: ReactNode;
  tone?: "info" | "success" | "warn";
}) {
  if (!children) return null;
  const styles = {
    info: "border-accent/25 bg-accent-wash text-accent",
    success: "border-success/25 bg-success-wash text-success",
    warn: "border-warn/25 bg-warn-wash text-warn",
  }[tone];
  return (
    <p className={cx("rounded-md border px-3 py-2.5 text-sm", styles)}>
      {children}
    </p>
  );
}

export function Empty({
  title,
  hint,
  action,
}: {
  title: string;
  hint?: string;
  action?: ReactNode;
}) {
  return (
    <div className="rounded-lg border border-dashed border-line bg-surface/50 px-6 py-12 text-center">
      <p className="text-base font-medium text-ink">{title}</p>
      {hint && (
        <p className="mx-auto mt-1.5 max-w-sm text-sm text-ink-muted">{hint}</p>
      )}
      {action && <div className="mt-5 flex justify-center">{action}</div>}
    </div>
  );
}

/** Spinner is an indicator rather than a sentence, because "Loading…" set in
 *  body text reads as content that failed to arrive. */
export function Spinner({ label = "Loading…" }: { label?: string }) {
  return (
    <div className="flex items-center gap-2.5 py-6 text-sm text-ink-muted">
      <svg
        width="16"
        height="16"
        viewBox="0 0 24 24"
        fill="none"
        aria-hidden="true"
        className="animate-spin"
      >
        <circle
          cx="12"
          cy="12"
          r="9"
          stroke="currentColor"
          strokeOpacity="0.2"
          strokeWidth="2.5"
        />
        <path
          d="M21 12a9 9 0 0 0-9-9"
          stroke="currentColor"
          strokeWidth="2.5"
          strokeLinecap="round"
        />
      </svg>
      <span>{label}</span>
    </div>
  );
}

/** SectionTitle labels a list. The rule running out to the right is what turns
 *  a stack of groups into a ledger rather than a pile. */
export function SectionTitle({
  children,
  count,
  tone = "neutral",
  className = "",
}: {
  children: ReactNode;
  count?: number;
  tone?: "neutral" | "danger";
  className?: string;
}) {
  return (
    <h2
      className={cx(
        "flex items-center gap-2.5 text-2xs font-semibold uppercase tracking-[0.09em]",
        tone === "danger" ? "text-danger" : "text-ink-faint",
        className,
      )}
    >
      <span>{children}</span>
      {count !== undefined && (
        <span className="tnum tabular-nums font-normal opacity-75">
          {count}
        </span>
      )}
      <span
        aria-hidden="true"
        className={cx(
          "h-px flex-1",
          tone === "danger" ? "bg-danger/25" : "bg-line",
        )}
      />
    </h2>
  );
}

/** HouseholdScope says which household the screen under it is about.
 *
 * It is not navigation and it is not a filter, so it does not live in the nav
 * and it never appears on a screen it does not govern. It sits under the
 * heading it qualifies, and it carries the word "Household" out loud: an
 * unlabelled name in a chrome position reads as a filter on whatever is
 * nearest, which is exactly the wrong idea. Nothing on this screen is
 * narrowed by it; the screen is simply about that household. */
export function HouseholdScope({
  value,
  households,
  onChange,
}: {
  value: string;
  households: { household_id: string; name: string }[];
  onChange: (next: string) => void;
}) {
  // One household is not a choice, and a picker offering it is noise.
  if (households.length < 2) return null;

  return (
    <label className="inline-flex items-center gap-2">
      <span className="text-2xs font-semibold uppercase tracking-[0.09em] text-ink-faint">
        Household
      </span>
      {/* The width lives on the wrapper. selectClass already sets w-full, and
          two width utilities on one element are resolved by stylesheet order
          rather than by the order they were written in. */}
      <span className="relative inline-block w-44">
        <HouseholdGlyph />
        <select
          className={cx(selectCompactClass, "pl-7")}
          value={value}
          onChange={(e) => onChange(e.target.value)}
        >
          {households.map((h) => (
            <option key={h.household_id} value={h.household_id}>
              {h.name || "Untitled household"}
            </option>
          ))}
        </select>
      </span>
    </label>
  );
}

function HouseholdGlyph() {
  return (
    <svg
      width="15"
      height="15"
      viewBox="0 0 24 24"
      fill="none"
      stroke="currentColor"
      strokeWidth={1.75}
      strokeLinecap="round"
      strokeLinejoin="round"
      aria-hidden="true"
      className="pointer-events-none absolute top-1/2 left-2 -translate-y-1/2 text-ink-faint"
    >
      <path d="M4 10.5 12 4l8 6.5V19a1.5 1.5 0 0 1-1.5 1.5h-13A1.5 1.5 0 0 1 4 19v-8.5Z" />
      <path d="M9.5 20.5v-6h5v6" />
    </svg>
  );
}

/** AuthShell is every screen you can reach without being inside the app: sign
 *  in, a second factor, an emailed link, the first household. They used to
 *  each centre their own card on their own background, which made arriving
 *  from an email feel like a different product. */
export function AuthShell({
  title,
  subtitle,
  children,
}: {
  title: string;
  subtitle?: string;
  children: ReactNode;
}) {
  return (
    <div className="flex min-h-screen items-center justify-center bg-paper px-4 py-10">
      {/* A single warm light behind the card. The ground is the only place in
          the app with any atmosphere, because it is the only screen with no
          work on it. */}
      <div
        aria-hidden="true"
        className="pointer-events-none fixed inset-0 bg-[radial-gradient(60rem_40rem_at_50%_-10%,var(--accent-wash),transparent_70%)]"
      />

      <div className="relative w-full max-w-sm motion-safe:animate-[ui-rise_420ms_var(--ease-out-expo)]">
        <div className="mb-7 flex flex-col items-center gap-3 text-center">
          <span className="flex size-11 items-center justify-center rounded-xl bg-accent text-accent-ink shadow-e2">
            <BrandMark size={44} />
          </span>
          <div>
            <h1 className="text-xl font-semibold tracking-tight text-ink">
              {title}
            </h1>
            {subtitle && (
              <p className="mt-1 text-sm text-ink-muted">{subtitle}</p>
            )}
          </div>
        </div>
        {children}
      </div>
    </div>
  );
}

/** PageHeader is the top of every screen: what this is, how much of it there
 *  is, and what you can do to it. One shape everywhere, so the eye stops
 *  hunting for the primary action. */
export function PageHeader({
  title,
  meta,
  count,
  actions,
  back,
}: {
  title: string;
  meta?: ReactNode;
  count?: number;
  actions?: ReactNode;
  back?: ReactNode;
}) {
  return (
    <div className="mb-5">
      {back && <div className="mb-3">{back}</div>}
      <div className="flex flex-wrap items-end justify-between gap-x-4 gap-y-3">
        <div className="min-w-0">
          <h1 className="flex items-baseline gap-2.5 text-xl font-semibold text-ink">
            <span className="truncate">{title}</span>
            {count !== undefined && (
              <span className="tnum tabular-nums text-base font-normal text-ink-faint">
                {count}
              </span>
            )}
          </h1>
          {meta && <p className="mt-1 text-sm text-ink-muted">{meta}</p>}
        </div>
        {actions && (
          <div className="flex shrink-0 flex-wrap items-center gap-2">
            {actions}
          </div>
        )}
      </div>
    </div>
  );
}

/** BackLink is the way out of a detail screen. It carries an arrow, because a
 *  bare word set in body type does not read as a control. */
export function BackLink({
  children,
  onClick,
}: {
  children: ReactNode;
  onClick: () => void;
}) {
  return (
    <button
      type="button"
      onClick={onClick}
      className="ui-btn -ml-1.5 inline-flex items-center gap-1 rounded-md px-1.5 py-1 text-sm font-medium text-ink-muted transition-colors duration-150 hover:bg-surface-hover hover:text-ink"
    >
      <ArrowLeftGlyph />
      {children}
    </button>
  );
}

function ArrowLeftGlyph() {
  return (
    <svg
      width="16"
      height="16"
      viewBox="0 0 24 24"
      fill="none"
      stroke="currentColor"
      strokeWidth={1.75}
      strokeLinecap="round"
      strokeLinejoin="round"
      aria-hidden="true"
    >
      <path d="M19 12H5.5" />
      <path d="M11 5.5 4.5 12l6.5 6.5" />
    </svg>
  );
}

/** Breadcrumb is the way back from a management page to its section. */
export function Breadcrumb({
  parent,
  current,
  onBack,
}: {
  parent: string;
  current: string;
  onBack: () => void;
}) {
  return (
    <nav aria-label="Breadcrumb" className="text-sm">
      <button
        type="button"
        className="rounded-sm text-ink-muted underline decoration-line-strong/60 underline-offset-2 transition-colors hover:text-ink hover:decoration-ink"
        onClick={onBack}
      >
        {parent}
      </button>
      <span aria-hidden="true" className="px-1.5 text-ink-faint">
        /
      </span>
      <span className="font-medium text-ink">{current}</span>
    </nav>
  );
}

/** Code is an inset block for something to be copied: a redirect URI, a TOTP
 *  secret, a block of environment variables. */
export function Code({
  children,
  className = "",
}: {
  children: ReactNode;
  className?: string;
}) {
  return (
    <code
      className={cx(
        "block overflow-x-auto rounded-md border border-line bg-surface-sunken p-3 font-mono text-xs text-ink",
        className,
      )}
    >
      {children}
    </code>
  );
}

/** Pill is a small status marker: a role, an occurrence state, a flag. */
export function Pill({
  children,
  tone = "neutral",
}: {
  children: ReactNode;
  tone?: "neutral" | "accent" | "success" | "warn" | "danger";
}) {
  const styles = {
    neutral: "bg-surface-sunken text-ink-muted ring-line",
    accent: "bg-accent-wash text-accent ring-accent/20",
    success: "bg-success-wash text-success ring-success/20",
    warn: "bg-warn-wash text-warn ring-warn/20",
    danger: "bg-danger-wash text-danger ring-danger/20",
  }[tone];
  return (
    <span
      className={cx(
        "inline-flex items-center whitespace-nowrap rounded-full px-2 py-0.5 text-2xs font-medium ring-1 ring-inset",
        styles,
      )}
    >
      {children}
    </span>
  );
}

/** Dot marks a row with its category colour. A rule down the side of every row
 *  is a stripe the eye has to step over; a dot sits inside the text block and
 *  costs nothing. */
export function Dot({
  color,
  title,
}: {
  color?: string | null;
  title?: string;
}) {
  return (
    <span
      className="inline-block size-2 shrink-0 rounded-full bg-line-strong ring-1 ring-inset ring-ink/10"
      style={color ? { backgroundColor: color } : undefined}
      title={title}
      aria-hidden={title ? undefined : "true"}
      role={title ? "img" : undefined}
      aria-label={title}
    />
  );
}

/** Modal is used for the handful of flows that must interrupt: confirming a
 *  delete, picking a snooze date. Closes on Escape and on a backdrop click,
 *  because a dialog that traps you is worse than one you dismiss by accident. */
export function Modal({
  title,
  onClose,
  children,
}: {
  title: string;
  onClose: () => void;
  children: ReactNode;
}) {
  const panel = useRef<HTMLDivElement>(null);
  // Callers pass a new onClose on every render. Held in a ref so the effect
  // below runs once and does not pull focus out of an input being typed in.
  const close = useRef(onClose);
  useEffect(() => {
    close.current = onClose;
  });

  useEffect(() => {
    const node = panel.current;
    const onKey = (e: KeyboardEvent) => {
      if (e.key !== "Escape") return;
      // Dialogs share a layer, so the last in the document is the one on top.
      const open = document.querySelectorAll('[role="dialog"][aria-modal]');
      if (open[open.length - 1] === node) close.current();
    };
    document.addEventListener("keydown", onKey);
    // An autoFocus input inside has focus by now and keeps it.
    if (node && !node.contains(document.activeElement)) node.focus();
    return () => document.removeEventListener("keydown", onKey);
  }, []);

  return (
    <div
      className={cx(
        "fixed inset-0 z-50 flex items-end justify-center p-0 sm:items-center sm:p-4",
        "bg-ink/35 backdrop-blur-[2px]",
        "motion-safe:animate-[ui-fade_180ms_var(--ease-out-expo)]",
      )}
      onClick={(e) => {
        if (e.target === e.currentTarget) onClose();
      }}
    >
      <div
        ref={panel}
        role="dialog"
        aria-modal="true"
        aria-label={title}
        tabIndex={-1}
        className={cx(
          "max-h-[92vh] w-full max-w-lg overflow-y-auto bg-surface outline-none",
          "rounded-t-xl border border-line shadow-e3 sm:rounded-xl",
          "pb-safe motion-safe:animate-[ui-rise_260ms_var(--ease-out-expo)]",
        )}
      >
        <div className="sticky top-0 z-10 flex items-center justify-between gap-3 border-b border-line-soft bg-surface/95 px-5 py-3.5 backdrop-blur">
          <h2 className="text-base font-semibold text-ink">{title}</h2>
          <IconButton
            icon={<CloseIcon size={18} />}
            label="Close"
            size="sm"
            onClick={onClose}
          />
        </div>
        <div className="px-5 py-4">{children}</div>
      </div>
    </div>
  );
}

/** Confirm replaces window.confirm, which an installed PWA renders as a
 *  browser chrome dialog that looks like it came from somewhere else. */
export function useConfirm() {
  const [pending, setPending] = useState<{
    title: string;
    body: string;
    confirmLabel: string;
    resolve: (ok: boolean) => void;
  } | null>(null);

  const confirm = (title: string, body: string, confirmLabel = "Delete") =>
    new Promise<boolean>((resolve) =>
      setPending({ title, body, confirmLabel, resolve }),
    );

  const dialog = pending ? (
    <Modal
      title={pending.title}
      onClose={() => {
        pending.resolve(false);
        setPending(null);
      }}
    >
      <p className="mb-6 text-sm leading-relaxed text-ink-muted">
        {pending.body}
      </p>
      <div className="flex justify-end gap-2">
        <Button
          variant="secondary"
          onClick={() => {
            pending.resolve(false);
            setPending(null);
          }}
        >
          Cancel
        </Button>
        <Button
          variant="danger"
          onClick={() => {
            pending.resolve(true);
            setPending(null);
          }}
        >
          {pending.confirmLabel}
        </Button>
      </div>
    </Modal>
  ) : null;

  return { confirm, dialog };
}

/** Checkbox draws its own box, because the native one takes its colour from
 *  the operating system and lands somewhere between the two themes. */
export function Checkbox({
  label,
  ...rest
}: React.InputHTMLAttributes<HTMLInputElement> & { label: ReactNode }) {
  return (
    <label className="inline-flex cursor-pointer items-center gap-2 text-sm text-ink-muted">
      <span className="relative inline-flex size-4 shrink-0 items-center justify-center">
        <input type="checkbox" {...rest} className="peer sr-only" />
        <span
          aria-hidden="true"
          className={cx(
            "size-4 rounded-[0.25rem] border border-line-strong/70 bg-surface transition-colors duration-150",
            "peer-checked:border-accent peer-checked:bg-accent",
            "peer-focus-visible:outline-2 peer-focus-visible:outline-offset-2 peer-focus-visible:outline-accent",
          )}
        />
        <CheckIcon
          size={12}
          className="pointer-events-none absolute text-accent-ink opacity-0 transition-opacity duration-150 peer-checked:opacity-100"
          strokeWidth={3}
        />
      </span>
      {label}
    </label>
  );
}

/** formatBytes renders a file size the way a person reads one. */
export function formatBytes(n: number): string {
  if (n >= 1 << 30) return `${(n / (1 << 30)).toFixed(1)} GB`;
  if (n >= 1 << 20) return `${(n / (1 << 20)).toFixed(1)} MB`;
  if (n >= 1 << 10) return `${Math.round(n / (1 << 10))} KB`;
  return `${n} bytes`;
}

/** formatRelativeDay renders a past date as "today", "yesterday", "5 days ago"
 *  and then as a plain date.
 *
 *  A chore done in the last week is judged by how long ago it was; one done in
 *  March is judged by the date. "148 days ago" answers neither question. */
export function formatRelativeDay(iso: string): string {
  const then = new Date(iso);
  if (Number.isNaN(then.getTime())) return "";
  const startOf = (d: Date) =>
    new Date(d.getFullYear(), d.getMonth(), d.getDate()).getTime();
  const days = Math.round((startOf(new Date()) - startOf(then)) / 86_400_000);

  if (days === 0) return "Today";
  if (days === 1) return "Yesterday";
  if (days > 1 && days < 7) return `${days} days ago`;
  return then.toLocaleDateString(undefined, {
    day: "numeric",
    month: "short",
    year:
      then.getFullYear() === new Date().getFullYear() ? undefined : "numeric",
  });
}
