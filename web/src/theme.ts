/** Theme preference: follow the system, or override it in either direction.
 *
 * Three states rather than a boolean, because "dark" and "not dark" cannot
 * express "whatever the phone is doing", which is what most people want and
 * what the operating system already changes at dusk.
 */
export type Theme = "system" | "light" | "dark";

const storageKey = "upkeepd.theme";

/** stored reads the saved preference. Private browsing and blocked site data
 *  both throw here, so a failure falls back to following the system. */
export function storedTheme(): Theme {
  try {
    const raw = localStorage.getItem(storageKey);
    if (raw === "light" || raw === "dark" || raw === "system") return raw;
  } catch {
    /* no stored preference is a valid state */
  }
  return "system";
}

export function resolveTheme(theme: Theme): "light" | "dark" {
  if (theme !== "system") return theme;
  return window.matchMedia?.("(prefers-color-scheme: dark)").matches
    ? "dark"
    : "light";
}

export function applyTheme(theme: Theme): void {
  document.documentElement.classList.toggle(
    "dark",
    resolveTheme(theme) === "dark",
  );
}

export function saveTheme(theme: Theme): void {
  try {
    localStorage.setItem(storageKey, theme);
  } catch {
    /* the toggle still works for this session */
  }
  applyTheme(theme);
}

/** watchSystemTheme keeps a "system" preference live, so the page follows the
 *  OS switching at sunset without a reload. Returns an unsubscribe. */
export function watchSystemTheme(onChange: () => void): () => void {
  const media = window.matchMedia?.("(prefers-color-scheme: dark)");
  if (!media) return () => {};
  media.addEventListener("change", onChange);
  return () => media.removeEventListener("change", onChange);
}
