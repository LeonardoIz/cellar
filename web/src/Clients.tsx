import { useEffect, useRef, useState, type FormEvent } from "react";
import { AccessField, LEVELS } from "./Access";
import { ApiError, authStatus, type Access, type Api, type Client } from "./api";
import { dateTimeFormat, Icon, Loaded, message, textProblem, useLoad, useRefresh, When } from "./ui";

type Load<T> = ReturnType<typeof useLoad<T>>;
const when = (iso: string) => <time dateTime={iso}>{dateTimeFormat.format(new Date(iso))}</time>;

export type Issued = { client: Client; token: string };

// Client identities and what each may do. Workspace keeps this mounted while hidden, so the name draft survives a
// visit to the projects. Workspace holds the issued token and forgets it on leaving (after asking) or signing out.
export function Clients(props: {
  api: Api;
  issued: Issued | null;
  onIssued: (x: Issued | null) => void;
  onCreating: (busy: boolean) => void;
  refresh: number; // live updates: a change elsewhere reloads the list, never the token or drafts
}) {
  const { api, issued, onIssued: setIssued, onCreating, refresh } = props;
  const clients = useLoad(() => api<{ clients: Client[] }>("/clients").then((r) => r.clients), [api]);
  useRefresh(refresh, clients.reload);
  const issuedRevoked = !!issued && !!clients.data?.find((c) => c.id === issued.client.id)?.revoked_at;
  useEffect(() => {
    if (issuedRevoked) setIssued(null); // a revoked client's token is useless: forget it
  }, [issuedRevoked, setIssued]);

  const [adding, setAdding] = useState(false);
  const none = clients.data?.length === 0;
  return (
    <div>
      <div className="cap">
        <h2 id="clients-title">Connections</h2>
        {!issued && !none && <button className="link cap-action" aria-expanded={adding} onClick={() => setAdding(!adding)}><Icon name="add" />New client</button>}
      </div>
      <p className="hint">
        Each agent or device has its own identity and one level of access, which covers every project, new ones included. Private notes are never shared.
      </p>
      {issued && <IssuedToken client={issued.client} token={issued.token} onDismiss={() => setIssued(null)} />}
      {/* Hidden, not unmounted: a name already typed survives. */}
      {!issued && (
        <div hidden={!adding && !none}>
          <NewClient
            api={api}
            clients={clients}
            onCreating={onCreating}
            onCreated={(client, token) => (setIssued({ client, token }), setAdding(false), clients.reload())}
            onUncertain={clients.reload}
          />
        </div>
      )}
      <ClientList
        api={api}
        clients={clients}
        onRevoked={(id) => issued?.client.id === id && setIssued(null)}
      />
      <SignInHelp />
    </div>
  );
}

// How a client connects by signing in, when the server knows its public address.
function SignInHelp() {
  const status = useLoad(() => authStatus(new AbortController().signal), []);
  const [copied, setCopied] = useState("");
  const url = `${location.origin}/mcp`;
  const command = `claude mcp add --transport http cellar ${url}`;
  if (!status.data?.mcp_oauth_enabled) return null;
  const copy = (text: string) =>
    navigator.clipboard.writeText(text).then(() => setCopied("Copied to the clipboard."), () => setCopied("Could not copy. Select the text above and copy it."));
  return (
    <section className="group mcp-help" aria-labelledby="mcp-help-title">
      <div className="cap"><h2 id="mcp-help-title">Connect by signing in</h2></div>
      <p className="hint">Give an MCP client this address. It opens Cellar in your browser, where you choose what it may do.</p>
      <p><code>{url}</code></p>
      <div className="actions">
        <button type="button" className="secondary small" onClick={() => copy(url)}>Copy address</button>
        <button type="button" className="secondary small" onClick={() => copy(command)}>Copy sign-in command for Claude Code</button>
      </div>
      {copied && <p role="status" className="small muted">{copied}</p>}
      <p className="hint">For clients that cannot open a browser, create a new client above.</p>
    </section>
  );
}

type Uncertain = { name: string; before: string[] | null; after: Client[] | null };

function NewClient(props: {
  api: Api;
  clients: Load<Client[]>;
  onCreating: (busy: boolean) => void;
  onCreated: (c: Client, token: string) => void;
  onUncertain: () => void;
}) {
  const { api, clients, onCreating, onCreated, onUncertain } = props;
  const [name, setName] = useState("");
  const [access, setAccess] = useState<Access>("projects");
  const [error, setError] = useState("");
  const [uncertain, setUncertain] = useState<Uncertain | null>(null);
  const [busy, setBusy] = useState(false);
  const sending = useRef(false); // blocks a second submit before the disabled button renders
  const input = useRef<HTMLInputElement>(null);
  const live = useRef(true);
  useEffect(() => {
    live.current = true; // StrictMode runs cleanup then setup again on the same refs
    return () => void (live.current = false);
  }, []);

  const listNow = () => api<{ clients: Client[] }>("/clients").then((r) => r.clients, () => null);

  async function checkAgain() {
    const after = await listNow();
    if (!live.current) return;
    setUncertain((u) => u && { ...u, after });
    onUncertain();
  }

  async function submit(e: FormEvent) {
    e.preventDefault();
    if (sending.current) return;
    const trimmed = name.trim();
    const problem = textProblem(trimmed, "a name");
    if (problem) {
      setError(problem);
      input.current?.focus();
      return;
    }
    // The ids listed before this attempt, to tell an older client with the same name from one this attempt made.
    const before = clients.data?.map((c) => c.id) ?? null;
    sending.current = true;
    setBusy(true);
    onCreating(true);
    setError("");
    setUncertain(null);
    try {
      const res = await api<{ client: Client; token: string }>("/clients", { method: "POST", body: { name: trimmed, access } });
      if (!live.current) return;
      setName("");
      onCreated(res.client, res.token);
    } catch (err) {
      if (!live.current) return;
      if (err instanceof ApiError && err.status >= 400 && err.status < 500) {
        setError(err.message.replace(/^invalid: /, ""));
      } else {
        // Creation has no idempotency key, so a lost response may hide a created client whose token is gone.
        const after = await listNow();
        if (!live.current) return;
        setUncertain({ name: trimmed, before, after });
        onUncertain();
      }
    } finally {
      sending.current = false;
      onCreating(false);
      if (live.current) setBusy(false);
    }
  }

  return (
    <form className="panel new-client" aria-label="New client" noValidate onSubmit={submit}>
      <label htmlFor="client-name">Client name</label>
      <div className="inline-field">
      <input
        id="client-name"
        ref={input}
        value={name}
        maxLength={200}
        autoComplete="off"
        placeholder="Laptop agent"
        readOnly={busy}
        aria-invalid={!!error}
        aria-describedby={`client-name-help${error ? " client-name-error" : ""}`}
        onChange={(e) => setName(e.target.value)}
      />
      <button disabled={busy}>{busy ? "Creating…" : "Create client"}</button>
      </div>
      <p id="client-name-help" className="hint">Name the agent and device: it signs everything the client writes.</p>
      {error && <p id="client-name-error" className="field-error">{error}</p>}
      <AccessField id="client-access" value={access} onChange={setAccess} disabled={busy} />
      {uncertain && <UncertainCreation {...uncertain} onCheck={checkAgain} />}
    </form>
  );
}

const idOf = (c: Client, id?: string) => <span id={id} className="mono">ID {c.id}</span>;
const described = (list: Client[]) =>
  list.map((c, i) => (
    <span key={c.id}>
      {i > 0 && "; "}
      {idOf(c)}, created {when(c.created_at)}
      {c.revoked_at && ", revoked"}
    </span>
  ));

// A request whose response was lost can still commit after the list was read, so absence is never proof.
const notYet = (name: string) =>
  `No new client named “${name}” is listed yet. The attempt may still finish: check again in a moment before creating it again, or a second client with this name may appear.`;

// Names are not unique, so this never points at a client by name alone: only clients absent before this attempt are candidates.
function UncertainCreation({ name, before, after, onCheck }: Uncertain & { onCheck: () => void }) {
  const same = after?.filter((c) => c.name === name) ?? [];
  const fresh = before && same.filter((c) => !before.includes(c.id));
  const older = before ? same.filter((c) => before.includes(c.id)) : [];
  return (
    <div role="alert" className="error-box">
      <p>Cellar did not confirm whether “{name}” was created.</p>
      {!after ? (
        <p>It could not check the client list either. Check again and compare creation times before acting: the token of a client created now cannot be shown again.</p>
      ) : !fresh ? (
        same.length ? (
          <p>
            Clients named “{name}”: {described(same)}. The list was not loaded before this attempt, so Cellar cannot tell which, if any, it
            created. Compare creation times before revoking anything.
          </p>
        ) : (
          <p>{notYet(name)}</p>
        )
      ) : fresh.length ? (
        <p>
          New since this attempt: {described(fresh)}. Unless it was created elsewhere meanwhile, it comes from this attempt and its token cannot be
          shown again: revoke that ID and create another.
        </p>
      ) : (
        <p>{notYet(name)}</p>
      )}
      {older.length > 0 && <p>Already listed before this attempt, and unaffected: {described(older)}.</p>}
      <button type="button" className="secondary small" onClick={onCheck}>Check again</button>
    </div>
  );
}

// The token exists only in Workspace state and this component: never logged, stored or put in a URL.
function IssuedToken({ client, token, onDismiss }: { client: Client; token: string; onDismiss: () => void }) {
  const [copy, setCopy] = useState<{ ok: boolean; text: string } | null>(null);
  const heading = useRef<HTMLHeadingElement>(null);
  const field = useRef<HTMLInputElement>(null);
  const command = `claude mcp add --transport http cellar ${location.origin}/mcp --header "Authorization: Bearer ${token}"`;
  useEffect(() => heading.current?.focus(), []);

  async function copyText(text: string) {
    try {
      await navigator.clipboard.writeText(text);
      setCopy({ ok: true, text: "Copied to the clipboard." });
    } catch {
      field.current?.select();
      setCopy({ ok: false, text: "Could not copy automatically. The token is selected: copy it with your keyboard or menu." });
    }
  }

  return (
    <div className="issued panel" role="region" aria-labelledby="issued-title">
      <h3 id="issued-title" ref={heading} tabIndex={-1}>Token for {client.name}</h3>
      <p className="ref-meta">{idOf(client)}</p>
      <p>
        <strong>This token is shown only once.</strong> Save it in the client now.
      </p>
      <label htmlFor="issued-token">Client token</label>
      <input id="issued-token" ref={field} className="mono" readOnly value={token} autoComplete="off" spellCheck={false} onFocus={(e) => e.currentTarget.select()} />
      <p className="hint">Other MCP clients: Streamable HTTP at <code>{location.origin}/mcp</code>, with the token as a Bearer header.</p>
      {copy && <p role="status" className={copy.ok ? "success" : "error"}>{copy.text}</p>}
      <div className="actions">
        <button type="button" className="secondary" onClick={() => copyText(token)}>Copy token</button>
        <button type="button" className="secondary" onClick={() => copyText(command)}>Copy Claude Code command</button>
        <button type="button" onClick={onDismiss}>Done, hide token</button>
      </div>
    </div>
  );
}

function ClientList({ api, clients, onRevoked }: { api: Api; clients: Load<Client[]>; onRevoked: (id: string) => void }) {
  const [confirm, setConfirm] = useState<Client | null>(null);
  const [busy, setBusy] = useState(false);
  const [result, setResult] = useState<{ ok: boolean; text: string } | null>(null);
  const dialog = useRef<HTMLDivElement>(null);
  const sending = useRef(false);
  useEffect(() => {
    if (confirm) dialog.current?.focus();
  }, [confirm]);

  async function revoke(c: Client) {
    if (sending.current) return;
    sending.current = true;
    setBusy(true);
    try {
      await api(`/clients/${encodeURIComponent(c.id)}`, { method: "DELETE" }); // idempotent, so a retry is safe
      setConfirm(null);
      onRevoked(c.id); // forget its token now: the list reload below may fail
      setResult({ ok: true, text: `Revoked ${c.name} (ID ${c.id}). Its token no longer works in any project. Its name stays on everything it wrote.` });
    } catch (err) {
      setResult({ ok: false, text: `Could not revoke ${c.name} (ID ${c.id}): ${message(err)} Revoking again is safe.` });
    } finally {
      sending.current = false;
      setBusy(false);
      clients.reload();
    }
  }

  return (
    <>
      {result && <p role={result.ok ? "status" : "alert"} className={result.ok ? "success" : "error"}>{result.text}</p>}
      <Loaded state={clients} what="clients" empty="No clients yet.">
        {(all) => {
          const named = (name: string) => all.filter((c) => c.name === name).length; // only then the ID tells them apart
          const item = (c: Client) => (
            <li key={c.id} className="client line">
              <div className="entry-line">
                <div>
                  <span className="ref-title clamp" title={`${c.name} (ID ${c.id})`}>{c.name}</span>
                  <small>
                    <span className={named(c.name) > 1 ? undefined : "sr-only"}>{idOf(c, `client-id-${c.id}`)}, </span>
                    Created {when(c.created_at)}
                    {c.revoked_at && <>, Revoked {when(c.revoked_at)}</>}
                    {/* A revoked one without a use, as an import makes them, says nothing about it. */}
                    {c.last_used_at ? <>, Last used <When at={c.last_used_at} /></> : !c.revoked_at && ", No use recorded"}
                  </small>
                </div>
                {!c.revoked_at && <ClientAccess api={api} client={c} onChanged={clients.reload} onResult={setResult} />}
                {c.revoked_at ? (
                  <span className="state tag tag-bad">Revoked</span>
                ) : (
                  confirm?.id !== c.id && (
                    <button className="secondary small" disabled={busy} aria-label={`Revoke ${c.name}…`} aria-describedby={`client-id-${c.id}`} onClick={() => (setResult(null), setConfirm(c))}>
                      Revoke…
                    </button>
                  )
                )}
              </div>
              {confirm?.id === c.id && !c.revoked_at && (
                <div role="alertdialog" aria-labelledby="revoke-q" aria-describedby="revoke-effect" tabIndex={-1} ref={dialog} className="confirm">
                  <p id="revoke-q">
                    <strong>Revoke {c.name} permanently?</strong> {idOf(c)}, created {when(c.created_at)}
                  </p>
                  <p id="revoke-effect">
                    Its token stops working at once in every project and cannot be restored. Its name stays on everything it wrote.
                  </p>
                  <div className="actions">
                    <button className="danger" disabled={busy} aria-describedby={`client-id-${c.id}`} onClick={() => revoke(c)}>{busy ? "Revoking…" : `Revoke ${c.name}`}</button>
                    <button className="secondary" disabled={busy} onClick={() => setConfirm(null)}>Cancel</button>
                  </div>
                </div>
              )}
            </li>
          );
          const active = all.filter((c) => !c.revoked_at);
          const revoked = all.filter((c) => c.revoked_at);
          return (
            <>
              {active.length > 0 && <ul className="lines" aria-label="Clients">{active.map(item)}</ul>}
              {revoked.length > 0 && (
                <details className="panel">
                  <summary><span>Revoked clients</span><small>{revoked.length}</small></summary>
                  <ul className="lines" aria-label="Revoked clients">{revoked.map(item)}</ul>
                </details>
              )}
            </>
          );
        }}
      </Loaded>
    </>
  );
}

type Result = { ok: boolean; text: string } | null;

// What one client may do. A choice applies at once.
function ClientAccess({ api, client: c, onChanged, onResult: setResult }: { api: Api; client: Client; onChanged: () => void; onResult: (r: Result) => void }) {
  const [chosen, setChosen] = useState<Access | null>(null); // shown until the list confirms it
  const [busy, setBusy] = useState(false);
  useEffect(() => setChosen(null), [c]);

  async function change(access: Access) {
    const who = `${c.name} (ID ${c.id})`;
    setBusy(true);
    setChosen(access);
    setResult(null);
    try {
      await api(`/clients/${encodeURIComponent(c.id)}/access`, { method: "PUT", body: { access } });
      setResult({ ok: true, text: `Access of ${who} is now “${LEVELS[access].label}”.` });
    } catch (err) {
      setChosen(null);
      setResult({ ok: false, text: `Could not change the access of ${who}: ${message(err)}` });
    } finally {
      setBusy(false);
      onChanged();
    }
  }

  return <AccessField compact id={`access-${c.id}`} label={`Access of ${c.name}`} describedBy={`client-id-${c.id}`} value={chosen ?? c.access} onChange={change} disabled={busy} />;
}
