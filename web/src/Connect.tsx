import { useEffect, useRef, useState, type FormEvent } from "react";
import { AccessField } from "./Access";
import type { Access, Api, Client } from "./api";
import { Loaded, Logo, message, textProblem, useLoad } from "./ui";
import { ThemeButton } from "./theme";

// The authorization request /oauth/authorize passed on in the fragment, or "". The server checks it again.
export const connectRequest = () => (location.pathname === "/connect" ? location.hash.slice(1) : "");

// A sign-in started on the artifact site, which waits for the owner's session here: its state, or "".
export const artifactSignIn = () => (location.pathname === "/sign-in" && new URLSearchParams(location.hash.slice(1)).get("state")) || "";

// Leaves for the application. The server only returns the address registered for it: https, this device or its own scheme.
export const browser = { go: (url: string) => location.assign(url) };

function destination(raw: string) {
  const u = new URL(raw);
  if (u.protocol === "http:") return `an application on this device (${u.host})`;
  if (u.protocol === "https:") return u.host;
  return `the application that opens ${u.protocol} links`;
}

type Info = { client_name: string; redirect_uri: string };

// The owner's decision about one MCP client. Nothing is granted until Allow.
export function Connect({ api, request, onLeave }: { api: Api; request: string; onLeave: () => void }) {
  const data = useLoad(
    () =>
      Promise.all([
        api<Info>(`/oauth/request?request=${encodeURIComponent(request)}`),
        api<{ clients: Client[] }>("/clients").then((r) => r.clients.filter((c) => !c.revoked_at)),
      ]),
    [api, request],
  );
  const [done, setDone] = useState<{ allowed: boolean; name: string } | null>(null);
  return (
    <>
      <header className="bar">
        <div className="wrap bar-inner">
          <span className="brand"><Logo />Cellar</span>
          <nav aria-label="Main"><ThemeButton /></nav>
        </div>
      </header>
      <main className="wrap connect">
        <div className="narrow">
          {done ? (
            <Done {...done} onLeave={onLeave} />
          ) : (
            <Loaded state={data} what="the request">
              {([info, clients]) => (
                <Decision
                  api={api}
                  request={request}
                  info={info}
                  clients={clients}
                  onDone={(allowed, to) => {
                    setDone({ allowed, name: info.client_name });
                    browser.go(to);
                  }}
                />
              )}
            </Loaded>
          )}
          {!done && <p className="hint"><button type="button" className="link" onClick={onLeave}>Ignore this request and open Cellar</button></p>}
        </div>
      </main>
    </>
  );
}

function Done({ allowed, name, onLeave }: { allowed: boolean; name: string; onLeave: () => void }) {
  const heading = useRef<HTMLHeadingElement>(null);
  useEffect(() => heading.current?.focus(), []);
  return (
    <>
      <h1 ref={heading} tabIndex={-1}>{allowed ? "Allowed" : "Refused"}</h1>
      <p>Return to {name} {allowed ? "to finish connecting" : "if it is still waiting"}. You can close this tab.</p>
      <button type="button" className="secondary" onClick={onLeave}>Open Cellar</button>
    </>
  );
}

function Decision({ api, request, info, clients, onDone }: { api: Api; request: string; info: Info; clients: Client[]; onDone: (allowed: boolean, to: string) => void }) {
  const [as, setAs] = useState(""); // an existing client's id, or "" for a new one
  const [name, setName] = useState(info.client_name);
  const [level, setLevel] = useState<Access>("projects");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const existing = clients.find((c) => c.id === as);
  const namesake = !as && clients.some((c) => c.name === name.trim());

  async function decide(allow: boolean) {
    setBusy(true);
    setError("");
    const access = as ? { client_id: as } : { name: name.trim(), access: level };
    try {
      const { redirect_to } = await api<{ redirect_to: string }>("/oauth/decision", { method: "POST", body: { request, allow, ...(allow ? access : {}) } });
      onDone(allow, redirect_to);
    } catch (err) {
      setError(message(err));
      setBusy(false);
    }
  }

  function submit(e: FormEvent) {
    e.preventDefault();
    const problem = as ? "" : textProblem(name.trim(), "a name");
    if (problem) return setError(problem);
    decide(true);
  }

  return (
    <form onSubmit={submit} noValidate>
      <h1>Connect {info.client_name}?</h1>
      <p className="returns">
        It will return to <strong>{destination(info.redirect_uri)}</strong>.
      </p>
      <p className="hint">Applications choose their own name. Allow this only if you started it yourself just now.</p>
      {clients.length > 0 && (
        <>
          <label htmlFor="connect-as">Connect as</label>
          <select id="connect-as" value={as} disabled={busy} onChange={(e) => (setAs(e.target.value), setError(""))}>
            <option value="">A new client</option>
            {clients.map((c) => <option key={c.id} value={c.id}>{c.name} (since {c.created_at.slice(0, 10)})</option>)}
          </select>
        </>
      )}
      {existing ? (
        <p className="hint">It gets the access {existing.name} has now, and signs what it writes with that name.</p>
      ) : (
        <>
          <label htmlFor="connect-name">Client name</label>
          <input id="connect-name" value={name} maxLength={200} autoComplete="off" disabled={busy} aria-describedby="connect-name-help" onChange={(e) => setName(e.target.value)} />
          <p id="connect-name-help" className="hint">
            {namesake ? "You already have a client with this name. To keep using it, choose it above." : "It signs everything the client writes."}
          </p>
          <AccessField id="connect-access" value={level} onChange={setLevel} disabled={busy} />
          <p className="hint">Private notes are never shared. You can change this later in Settings.</p>
        </>
      )}
      {error && <p role="alert" className="error">{error}</p>}
      <div className="actions">
        <button disabled={busy}>Allow</button>
        <button type="button" className="secondary" disabled={busy} onClick={() => decide(false)}>Refuse</button>
      </div>
    </form>
  );
}
