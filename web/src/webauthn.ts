/** WebAuthn plumbing: the conversion between what the server sends and what
 *  the browser API wants.
 *
 *  The server speaks the JSON form of the spec, where every binary member is
 *  a base64url string. `navigator.credentials` wants ArrayBuffers going in and
 *  hands ArrayBuffers back. Nothing here makes a security decision; it is all
 *  encoding. The ceremony is verified on the server, which is the only place
 *  that can be trusted to.
 */

/** Whether this browser can do WebAuthn at all. Checked before offering it,
 *  because a button that always fails is worse than no button. */
export function passkeysSupported(): boolean {
  return (
    typeof window !== "undefined" &&
    typeof window.PublicKeyCredential === "function" &&
    typeof navigator.credentials?.create === "function"
  );
}

/** Whether the platform itself holds a passkey, so "sign in with a passkey"
 *  is worth showing on a device that has no authenticator at all. */
export async function platformAuthenticatorAvailable(): Promise<boolean> {
  if (!passkeysSupported()) return false;
  try {
    return await window.PublicKeyCredential.isUserVerifyingPlatformAuthenticatorAvailable();
  } catch {
    return false;
  }
}

function fromBase64URL(value: string): ArrayBuffer {
  const padded = value.replace(/-/g, "+").replace(/_/g, "/");
  const binary = atob(padded + "=".repeat((4 - (padded.length % 4)) % 4));
  const bytes = new Uint8Array(binary.length);
  for (let i = 0; i < binary.length; i++) bytes[i] = binary.charCodeAt(i);
  return bytes.buffer;
}

function toBase64URL(value: ArrayBuffer): string {
  const bytes = new Uint8Array(value);
  let binary = "";
  for (const byte of bytes) binary += String.fromCharCode(byte);
  return btoa(binary)
    .replace(/\+/g, "-")
    .replace(/\//g, "_")
    .replace(/=+$/, "");
}

/** The server's creation options, before the binary members are decoded. */
interface CreationOptionsJSON {
  publicKey: {
    challenge: string;
    user: { id: string; name: string; displayName: string };
    excludeCredentials?: { id: string; type: string; transports?: string[] }[];
    [key: string]: unknown;
  };
}

interface RequestOptionsJSON {
  publicKey: {
    challenge: string;
    allowCredentials?: { id: string; type: string; transports?: string[] }[];
    [key: string]: unknown;
  };
}

/** register runs the creation ceremony and returns what the server needs back.
 *
 *  The result is shaped exactly like the spec's JSON serialization, so the
 *  server can hand it straight to its WebAuthn library without an envelope. */
export async function register(options: CreationOptionsJSON): Promise<unknown> {
  const publicKey = {
    ...options.publicKey,
    challenge: fromBase64URL(options.publicKey.challenge),
    user: {
      ...options.publicKey.user,
      id: fromBase64URL(options.publicKey.user.id),
    },
    excludeCredentials: options.publicKey.excludeCredentials?.map((c) => ({
      ...c,
      id: fromBase64URL(c.id),
      type: "public-key" as const,
    })),
  } as PublicKeyCredentialCreationOptions;

  const credential = (await navigator.credentials.create({
    publicKey,
  })) as PublicKeyCredential | null;
  if (!credential) throw new Error("No credential was created.");

  const response = credential.response as AuthenticatorAttestationResponse;
  return {
    id: credential.id,
    rawId: toBase64URL(credential.rawId),
    type: credential.type,
    // Reported by the credProps extension, and the difference between a
    // credential that can sign in without a username and one that cannot.
    clientExtensionResults: credential.getClientExtensionResults(),
    response: {
      clientDataJSON: toBase64URL(response.clientDataJSON),
      attestationObject: toBase64URL(response.attestationObject),
      transports: response.getTransports?.() ?? [],
    },
  };
}

/** authenticate runs the assertion ceremony. */
export async function authenticate(
  options: RequestOptionsJSON,
): Promise<unknown> {
  const publicKey = {
    ...options.publicKey,
    challenge: fromBase64URL(options.publicKey.challenge),
    allowCredentials: options.publicKey.allowCredentials?.map((c) => ({
      ...c,
      id: fromBase64URL(c.id),
      type: "public-key" as const,
    })),
  } as PublicKeyCredentialRequestOptions;

  const credential = (await navigator.credentials.get({
    publicKey,
  })) as PublicKeyCredential | null;
  if (!credential) throw new Error("No credential was returned.");

  const response = credential.response as AuthenticatorAssertionResponse;
  return {
    id: credential.id,
    rawId: toBase64URL(credential.rawId),
    type: credential.type,
    clientExtensionResults: credential.getClientExtensionResults(),
    response: {
      clientDataJSON: toBase64URL(response.clientDataJSON),
      authenticatorData: toBase64URL(response.authenticatorData),
      signature: toBase64URL(response.signature),
      // Present only for a discoverable credential, which is what says who is
      // signing in when no account was named.
      userHandle: response.userHandle ? toBase64URL(response.userHandle) : null,
    },
  };
}

/** describe turns a ceremony failure into something worth showing.
 *
 *  The browser reports a cancelled prompt and a genuinely unusable
 *  authenticator with the same NotAllowedError, and the raw message ("The
 *  operation either timed out or was not allowed") reads as a fault rather
 *  than as "you closed the dialog".
 */
export function describe(err: unknown, fallback: string): string {
  if (err instanceof DOMException) {
    switch (err.name) {
      case "NotAllowedError":
        return "That was cancelled, or it timed out. Try again.";
      case "InvalidStateError":
        return "That authenticator is already registered on this account.";
      case "NotSupportedError":
        return "This device cannot create the kind of key that was asked for.";
      case "SecurityError":
        return "The page origin does not match what the passkey is bound to.";
    }
  }
  return err instanceof Error && err.message ? err.message : fallback;
}
