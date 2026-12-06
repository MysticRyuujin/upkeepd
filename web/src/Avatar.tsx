import { useState } from "react";
import { api } from "./api";

/** Avatar shows a picture, falling back to initials.
 *
 * Initials rather than a generic silhouette: in a member list the point is
 * telling people apart, and two identical silhouettes do not.
 */
export function Avatar({
  userID,
  name,
  size = 40,
  updatedAt,
}: {
  userID: string;
  name: string;
  size?: number;
  /** When the picture last changed, or null for an account that has none.
   *
   *  Null means no request is made at all, so an account without a picture
   *  costs no round trip and produces no 404. A changed value is a changed
   *  URL, so a replaced picture is never served from the cache of the old
   *  one. Undefined means the caller does not know, and the plain URL is
   *  used. */
  updatedAt?: string | null;
}) {
  // Remembered per URL rather than as a bare flag, so a picture that is added
  // or replaced is fetched again. A sticky flag left the fallback showing for
  // the life of the mount, whatever the account did afterwards.
  const [failedSrc, setFailedSrc] = useState<string | null>(null);

  const initials = name
    .split(/\s+/)
    .filter(Boolean)
    .slice(0, 2)
    .map((part) => part[0]?.toUpperCase() ?? "")
    .join("");

  // A stable color per account, so the same person is the same color
  // everywhere without storing one.
  const hue = [...userID].reduce((n, c) => (n * 31 + c.charCodeAt(0)) % 360, 7);

  const src =
    updatedAt === null ? null : api.avatarURL(userID, updatedAt ?? undefined);

  if (src === null || failedSrc === src) {
    return (
      <span
        aria-hidden="true"
        className="inline-flex shrink-0 items-center justify-center rounded-full font-semibold text-white"
        style={{
          width: size,
          height: size,
          fontSize: Math.round(size * 0.38),
          backgroundColor: `hsl(${hue} 45% 42%)`,
        }}
      >
        {initials || "?"}
      </span>
    );
  }

  return (
    <img
      src={src}
      alt=""
      width={size}
      height={size}
      loading="lazy"
      onError={() => setFailedSrc(src)}
      className="shrink-0 rounded-full object-cover"
      style={{ width: size, height: size }}
    />
  );
}
