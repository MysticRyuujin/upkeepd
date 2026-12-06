const heldVerifyKey = "upkeepd.verify-token";

/** holdVerifyToken keeps a confirmation link across a single sign-on round
 * trip. The provider sends the browser back to the app root, so the fragment
 * the link arrived in is gone by then. */
export function holdVerifyToken(token: string) {
  try {
    window.sessionStorage.setItem(heldVerifyKey, token);
  } catch {
    // Without storage the link has to be opened again after signing in.
  }
}

export function heldVerifyToken(): string | null {
  try {
    return window.sessionStorage.getItem(heldVerifyKey);
  } catch {
    return null;
  }
}

export function dropHeldVerifyToken() {
  try {
    window.sessionStorage.removeItem(heldVerifyKey);
  } catch {
    // Nothing was stored.
  }
}
