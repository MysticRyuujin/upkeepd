/* One icon set, drawn on a 24 grid with a 1.75 stroke, round caps and round
 * joins. Every glyph in the app comes from here.
 *
 * Text glyphs and emoji were what stood in before, and they are the one thing
 * a design cannot control: the shape, weight and baseline all come from
 * whatever font the operating system happens to resolve, so a "✕" beside a
 * "☾" never lines up and neither matches the type. */
import type { SVGProps } from "react";

type IconProps = SVGProps<SVGSVGElement> & { size?: number };

function Icon({ size = 20, children, ...rest }: IconProps) {
  return (
    <svg
      width={size}
      height={size}
      viewBox="0 0 24 24"
      fill="none"
      stroke="currentColor"
      strokeWidth={1.75}
      strokeLinecap="round"
      strokeLinejoin="round"
      aria-hidden="true"
      focusable="false"
      {...rest}
    >
      {children}
    </svg>
  );
}

export function CheckIcon(p: IconProps) {
  return (
    <Icon {...p}>
      <path d="M4.5 12.5 9.5 17.5 19.5 6.5" />
    </Icon>
  );
}

export function ClockIcon(p: IconProps) {
  return (
    <Icon {...p}>
      <circle cx="12" cy="12" r="8.25" />
      <path d="M12 7.5V12l3 1.75" />
    </Icon>
  );
}

/** Skip: step over this one and land on the next. */
export function SkipIcon(p: IconProps) {
  return (
    <Icon {...p}>
      <path d="M6 6.5 13 12l-7 5.5V6.5Z" />
      <path d="M18 6v12" />
    </Icon>
  );
}

export function CloseIcon(p: IconProps) {
  return (
    <Icon {...p}>
      <path d="M6.5 6.5 17.5 17.5M17.5 6.5 6.5 17.5" />
    </Icon>
  );
}

export function ChevronLeftIcon(p: IconProps) {
  return (
    <Icon {...p}>
      <path d="M14.5 5.5 8 12l6.5 6.5" />
    </Icon>
  );
}

export function ChevronRightIcon(p: IconProps) {
  return (
    <Icon {...p}>
      <path d="M9.5 5.5 16 12l-6.5 6.5" />
    </Icon>
  );
}

export function PlusIcon(p: IconProps) {
  return (
    <Icon {...p}>
      <path d="M12 5v14M5 12h14" />
    </Icon>
  );
}

/** Agenda: what is owed, in order. */
export function AgendaIcon(p: IconProps) {
  return (
    <Icon {...p}>
      <path d="M4 6.5 5.5 8l2.5-3" />
      <path d="M4 17.5 5.5 19l2.5-3" />
      <path d="M11.5 6.5H20M11.5 12H20M11.5 17.5H20" />
    </Icon>
  );
}

export function CalendarIcon(p: IconProps) {
  return (
    <Icon {...p}>
      <rect x="3.75" y="5.25" width="16.5" height="15" rx="2.25" />
      <path d="M3.75 10h16.5M8.5 3.5v3.5M15.5 3.5v3.5" />
    </Icon>
  );
}

/** Tasks: the standing definitions, which repeat. */
export function TasksIcon(p: IconProps) {
  return (
    <Icon {...p}>
      <path d="M4.5 9.5A5.5 5.5 0 0 1 10 4h9" />
      <path d="M16 1.5 19.5 4 16 6.5" />
      <path d="M19.5 14.5A5.5 5.5 0 0 1 14 20H5" />
      <path d="M8 17.5 4.5 20 8 22.5" />
    </Icon>
  );
}

/** Assets: the things a household owns. */
export function AssetsIcon(p: IconProps) {
  return (
    <Icon {...p}>
      <path d="M12 3.25 20.25 7.5v9L12 20.75 3.75 16.5v-9L12 3.25Z" />
      <path d="M3.75 7.5 12 11.75l8.25-4.25M12 11.75v9" />
    </Icon>
  );
}

export function SettingsIcon(p: IconProps) {
  return (
    <Icon {...p}>
      <path d="M4 7.5h6M14 7.5h6M4 16.5h4M12 16.5h8" />
      <circle cx="12" cy="7.5" r="2.25" />
      <circle cx="10" cy="16.5" r="2.25" />
    </Icon>
  );
}

export function AdminIcon(p: IconProps) {
  return (
    <Icon {...p}>
      <path d="M12 3.25 19.5 6v6.25c0 4.1-3 7-7.5 8.5-4.5-1.5-7.5-4.4-7.5-8.5V6L12 3.25Z" />
      <path d="M9.25 12.25 11.25 14.25 15 10.5" />
    </Icon>
  );
}

export function SunIcon(p: IconProps) {
  return (
    <Icon {...p}>
      <circle cx="12" cy="12" r="4" />
      <path d="M12 2.75v2M12 19.25v2M2.75 12h2M19.25 12h2M5.5 5.5l1.4 1.4M17.1 17.1l1.4 1.4M18.5 5.5l-1.4 1.4M6.9 17.1l-1.4 1.4" />
    </Icon>
  );
}

export function MoonIcon(p: IconProps) {
  return (
    <Icon {...p}>
      <path d="M20 14.25A8.25 8.25 0 0 1 9.75 4 8.25 8.25 0 1 0 20 14.25Z" />
    </Icon>
  );
}

export function SystemThemeIcon(p: IconProps) {
  return (
    <Icon {...p}>
      <rect x="3" y="4.75" width="18" height="12" rx="2" />
      <path d="M8.5 20.25h7" />
      <path d="M12 4.75v12" />
    </Icon>
  );
}

export function SearchIcon(p: IconProps) {
  return (
    <Icon {...p}>
      <circle cx="10.75" cy="10.75" r="6.25" />
      <path d="m15.5 15.5 4 4" />
    </Icon>
  );
}

export function FilterIcon(p: IconProps) {
  return (
    <Icon {...p}>
      <path d="M4 6.5h16M7 12h10M10 17.5h4" />
    </Icon>
  );
}

export function TrashIcon(p: IconProps) {
  return (
    <Icon {...p}>
      <path d="M4.75 6.75h14.5M9.5 6.75V4.5h5v2.25" />
      <path d="M6.75 6.75 7.6 19a1.5 1.5 0 0 0 1.5 1.4h5.8a1.5 1.5 0 0 0 1.5-1.4l.85-12.25" />
      <path d="M10.5 10.5v6M13.5 10.5v6" />
    </Icon>
  );
}

export function PencilIcon(p: IconProps) {
  return (
    <Icon {...p}>
      <path d="M4.5 19.5h3.25L18.9 8.35a1.77 1.77 0 0 0 0-2.5l-.75-.75a1.77 1.77 0 0 0-2.5 0L4.5 16.25v3.25Z" />
      <path d="m14.75 6.5 2.75 2.75" />
    </Icon>
  );
}

export function PaperclipIcon(p: IconProps) {
  return (
    <Icon {...p}>
      <path d="M18 11.5 11.4 18.1a4.1 4.1 0 0 1-5.8-5.8l7.1-7.1a2.75 2.75 0 0 1 3.9 3.9l-7.1 7.1a1.4 1.4 0 0 1-2-2l6.6-6.6" />
    </Icon>
  );
}

export function UploadIcon(p: IconProps) {
  return (
    <Icon {...p}>
      <path d="M12 16V4M7 9l5-5 5 5" />
      <path d="M4.75 17.5v1.25a1.5 1.5 0 0 0 1.5 1.5h11.5a1.5 1.5 0 0 0 1.5-1.5V17.5" />
    </Icon>
  );
}

export function SignOutIcon(p: IconProps) {
  return (
    <Icon {...p}>
      <path d="M15 7.5V5.25a1.5 1.5 0 0 0-1.5-1.5h-7a1.5 1.5 0 0 0-1.5 1.5v13.5a1.5 1.5 0 0 0 1.5 1.5h7a1.5 1.5 0 0 0 1.5-1.5V16.5" />
      <path d="M20 12H10M17 9l3 3-3 3" />
    </Icon>
  );
}

export function LinkIcon(p: IconProps) {
  return (
    <Icon {...p}>
      <path d="M10 13.5a3.5 3.5 0 0 0 5 0l3-3a3.5 3.5 0 0 0-5-5l-1.5 1.5" />
      <path d="M14 10.5a3.5 3.5 0 0 0-5 0l-3 3a3.5 3.5 0 0 0 5 5l1.5-1.5" />
    </Icon>
  );
}

export function FolderIcon(p: IconProps) {
  return (
    <Icon {...p}>
      <path d="M3.5 7.5a2 2 0 0 1 2-2h4l2 2.5h7a2 2 0 0 1 2 2v7.5a2 2 0 0 1-2 2h-13a2 2 0 0 1-2-2z" />
    </Icon>
  );
}

export function DocumentIcon(p: IconProps) {
  return (
    <Icon {...p}>
      <path d="M14 3.5H7a2 2 0 0 0-2 2v13a2 2 0 0 0 2 2h10a2 2 0 0 0 2-2V8.5z" />
      <path d="M14 3.5v5h5" />
      <path d="M8.5 13h7" />
      <path d="M8.5 16.5h7" />
    </Icon>
  );
}

export function SpreadsheetIcon(p: IconProps) {
  return (
    <Icon {...p}>
      <rect x="4" y="4" width="16" height="16" rx="2" />
      <path d="M4 9.5h16" />
      <path d="M4 14.5h16" />
      <path d="M10 9.5V20" />
    </Icon>
  );
}

export function SlidesIcon(p: IconProps) {
  return (
    <Icon {...p}>
      <rect x="3.5" y="5" width="17" height="11.5" rx="2" />
      <path d="M12 16.5v3.5" />
      <path d="M8.5 20h7" />
    </Icon>
  );
}

/** The brand mark, drawn on the 64 grid of public/icon.svg so the header, the
 *  sign-in screen and the tab icon stay one shape. Fill its tile edge to edge. */
export function BrandMark({ size = 28 }: { size?: number }) {
  return (
    <svg
      width={size}
      height={size}
      viewBox="0 0 64 64"
      fill="none"
      stroke="currentColor"
      strokeWidth={5.5}
      strokeLinecap="round"
      strokeLinejoin="round"
      aria-hidden="true"
      focusable="false"
    >
      <path d="M45.4 18.6A19 19 0 1 1 28.7 13.3" />
      <path d="M24 32.5 30 38.5 41 27" />
      <path
        d="M34.6 12.3 29.6 18.2 27.8 8.4Z"
        fill="currentColor"
        strokeWidth={1.5}
      />
    </svg>
  );
}
