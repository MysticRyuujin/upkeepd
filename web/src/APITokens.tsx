import { useCallback, useEffect, useState } from "react";
import { ApiError, api, type APIToken } from "./api";
import {
  Alert,
  Button,
  Card,
  Field,
  Notice,
  inputClass,
  selectClass,
  useConfirm,
} from "./ui";

export function APITokens() {
  const [tokens, setTokens] = useState<APIToken[] | null>(null);
  const [name, setName] = useState("");
  const [days, setDays] = useState("90");
  const [access, setAccess] = useState<"read" | "write">("write");
  const [allowAdmin, setAllowAdmin] = useState(false);
  const [created, setCreated] = useState<{ id: string; token: string } | null>(
    null,
  );
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);
  const [copied, setCopied] = useState(false);
  const { confirm, dialog } = useConfirm();

  const load = useCallback(async () => {
    try {
      setTokens(await api.tokens());
    } catch (err) {
      setError(
        err instanceof ApiError ? err.message : "Could not load API tokens.",
      );
    }
  }, []);

  useEffect(() => {
    void load();
  }, [load]);

  return (
    <Card>
      <h2 className="text-base font-semibold text-ink">API tokens</h2>
      <p className="mt-2 text-sm">
        <a
          className="text-accent underline decoration-accent/35 underline-offset-2 hover:decoration-accent"
          href="./api-docs.html"
          target="_blank"
          rel="noreferrer"
        >
          API documentation
        </a>
        {" · "}
        <a
          className="text-accent underline decoration-accent/35 underline-offset-2 hover:decoration-accent"
          href="./llms-full.txt"
          target="_blank"
          rel="noreferrer"
        >
          LLM guide and MCP setup
        </a>
      </p>
      <p className="mt-1 text-sm text-ink-muted">
        Use a token in scripts and automation. A token never reaches more than
        your account can, and the access you choose below narrows it further.
        Send it in the Authorization header as Bearer followed by a space and
        the token.
      </p>
      <Alert>{error}</Alert>
      {created && (
        <div className="mt-3 space-y-3">
          <Notice>
            Copy this token now. You cannot view it again after you leave this
            page.
          </Notice>
          <Field label="New API token">
            <input
              className={inputClass}
              readOnly
              value={created.token}
              onFocus={(e) => e.target.select()}
            />
          </Field>
          <Button
            variant="secondary"
            onClick={async () => {
              try {
                await navigator.clipboard.writeText(created.token);
                setCopied(true);
              } catch {
                setError(
                  "Could not copy the token. Select it and copy it manually.",
                );
              }
            }}
          >
            {copied ? "Copied" : "Copy token"}
          </Button>
          <Button variant="ghost" onClick={() => setCreated(null)}>
            I saved the token
          </Button>
        </div>
      )}
      <form
        className="mt-4 flex flex-wrap items-end gap-3"
        onSubmit={async (e) => {
          e.preventDefault();
          setBusy(true);
          setError("");
          try {
            const scopes = access === "read" ? ["read"] : ["read", "write"];
            if (allowAdmin) scopes.push("admin");

            setCreated(
              await api.createToken(name.trim(), Number(days), scopes),
            );
            setCopied(false);
            setName("");
            setAllowAdmin(false);
            await load();
          } catch (err) {
            setError(
              err instanceof ApiError
                ? err.message
                : "Could not create the token.",
            );
          } finally {
            setBusy(false);
          }
        }}
      >
        <Field label="Token name">
          <input
            className={inputClass}
            required
            maxLength={100}
            value={name}
            placeholder="Home automation"
            onChange={(e) => setName(e.target.value)}
          />
        </Field>
        <Field label="Access">
          <select
            className={selectClass}
            value={access}
            onChange={(e) => setAccess(e.target.value as "read" | "write")}
          >
            <option value="read">Read only</option>
            <option value="write">Read and write</option>
          </select>
        </Field>
        <Field label="Token expiry">
          <select
            className={selectClass}
            value={days}
            onChange={(e) => setDays(e.target.value)}
          >
            <option value="30">30 days</option>
            <option value="90">90 days</option>
            <option value="365">1 year</option>
            <option value="0">No expiry</option>
          </select>
        </Field>
        <Button type="submit" disabled={busy || created !== null}>
          Create token
        </Button>

        {/* Its own line rather than a third option in the select: this is not
            more of the same access, it is a different kind, and one almost no
            token needs. */}
        <label className="flex w-full items-start gap-2 text-sm text-ink-muted">
          <input
            type="checkbox"
            className="mt-0.5"
            checked={allowAdmin}
            onChange={(e) => setAllowAdmin(e.target.checked)}
          />
          <span>
            Allow account security changes: two-factor, passkeys, tokens, and
            household invitations. This does not make the token an instance
            administrator.
          </span>
        </label>
      </form>
      {tokens === null ? (
        <p className="mt-3 text-sm">Token list unavailable.</p>
      ) : tokens.length === 0 ? (
        <p className="mt-3 text-sm text-ink-muted">No API tokens.</p>
      ) : (
        <ul className="mt-4 space-y-3">
          {tokens.map((token) => (
            <li
              key={token.id}
              className="flex flex-wrap items-center gap-3 text-sm"
            >
              <div className="mr-auto">
                <span className="font-medium">{token.name}</span>
                <span className="block text-xs text-ink-muted">
                  upk_{token.prefix}… ·{" "}
                  {/* An empty list is a token from before scopes were
                      required. It reads as read and write, so say that
                      rather than leaving it looking unlimited. */}
                  {token.scopes.length
                    ? token.scopes.join(", ")
                    : "read, write"}
                  {token.expires_at
                    ? ` · expires ${new Date(token.expires_at).toLocaleDateString()}`
                    : " · no expiry"}
                  {token.last_used_at
                    ? ` · last used ${new Date(token.last_used_at).toLocaleDateString()}`
                    : " · never used"}
                </span>
              </div>
              <Button
                variant="ghost"
                disabled={busy}
                onClick={async () => {
                  if (
                    !(await confirm(
                      "Revoke this token?",
                      `${token.name} will stop working immediately.`,
                      "Revoke",
                    ))
                  )
                    return;
                  setBusy(true);
                  setError("");
                  try {
                    await api.revokeToken(token.id);
                    if (created?.id === token.id) setCreated(null);
                    await load();
                  } catch (err) {
                    setError(
                      err instanceof ApiError
                        ? err.message
                        : "Could not revoke the token.",
                    );
                  } finally {
                    setBusy(false);
                  }
                }}
              >
                Revoke
              </Button>
            </li>
          ))}
        </ul>
      )}
      {dialog}
    </Card>
  );
}
