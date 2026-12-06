/** What a pasted link points at, read from the URL alone.
 *
 * Upkeepd never fetches the link: a Google Drive URL is private to whoever
 * shared it, so the only safe thing to learn about it is what its shape
 * already says. That is enough to tell a folder from a spreadsheet, which is
 * what someone scanning a list of receipts and manuals wants to know. */

export type LinkKind =
  "folder" | "document" | "spreadsheet" | "slides" | "file" | "link";

export interface LinkDescription {
  kind: LinkKind;
  label: string;
}

const docsApps: [string, LinkKind, string][] = [
  ["document", "document", "Google Doc"],
  ["spreadsheets", "spreadsheet", "Google Sheet"],
  ["presentation", "slides", "Google Slides"],
  ["forms", "document", "Google Form"],
];

export function describeLink(raw: string | null | undefined): LinkDescription {
  let url: URL;
  try {
    url = new URL(raw ?? "");
  } catch {
    return { kind: "link", label: "Link" };
  }
  const host = url.hostname.toLowerCase().replace(/^www\./, "");
  // Drive puts an account index before the resource: /drive/u/1/folders/…
  const segments = url.pathname
    .split("/")
    .filter(Boolean)
    .filter(
      (s, i, all) => !(s === "u" || (all[i - 1] === "u" && /^\d+$/.test(s))),
    );

  if (host === "drive.google.com") {
    if (segments[0] === "drive" && segments[1] === "folders") {
      return { kind: "folder", label: "Google Drive folder" };
    }
    if (segments[0] === "file") {
      return { kind: "file", label: "Google Drive file" };
    }
    return { kind: "file", label: "Google Drive" };
  }
  if (host === "docs.google.com") {
    for (const [app, kind, label] of docsApps) {
      if (segments[0] === app) return { kind, label };
    }
    return { kind: "document", label: "Google Docs" };
  }
  if (host === "") return { kind: "link", label: "Link" };
  return { kind: "link", label: host };
}
