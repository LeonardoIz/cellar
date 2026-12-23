import { useCallback, useEffect, useRef, useState, type FormEvent, type Ref } from "react";
import { ApiError, type Api, type SemanticCategory, type SemanticProfile, type SemanticProfileInput, type SemanticStatus } from "./api";
import { message } from "./ui";

export const SAMPLE = "Cellar semantic search connection test.";

const CATEGORY: Record<SemanticCategory, string> = {
  rate_limited: "rate limited by the provider",
  transient: "temporary provider or network failure",
  permanent: "provider rejected the request",
  invalid_input: "input the provider does not accept",
  invalid_response: "unexpected vectors from the provider",
  provider_failed: "provider failed",
  indexing_failed: "indexing failed",
};
export const category = (c: string) => CATEGORY[c as SemanticCategory] ?? c;

export const host = (endpoint: string) => {
  try {
    return new URL(endpoint).host;
  } catch {
    return endpoint;
  }
};

type Pending = { test?: string; activate?: string; remove?: string; save?: string; disable?: boolean };
type Notice = { ok: boolean; text: string } | null;

const path = "/semantic";

// Loads the server's semantic state and runs owner actions on it. gen bumps when a disable starts or an action settles:
// any response started before is stale and dropped, so a cancelled test or an older refresh never overwrites a newer state.
export function useSemantic(api: Api, onModeChanged: () => void) {
  const [status, setStatus] = useState<SemanticStatus | null>(null);
  const [error, setError] = useState<unknown>(null);
  const [loading, setLoading] = useState(true);
  const [pending, setPending] = useState<Pending>({});
  const [notice, setNotice] = useState<Notice>(null);
  const gen = useRef(0);
  const reload = useCallback(() => {
    const g = gen.current;
    setLoading(true);
    api<SemanticStatus>(path).then(
      (s) => g === gen.current && (setStatus(s), setError(null)),
      (e) => g === gen.current && setError(e),
    ).finally(() => setLoading(false));
  }, [api]);
  useEffect(reload, [reload]);

  // Stores a profile, then tests it. Resolves to what went wrong with storing it; a failed test shows in the panel.
  async function save(name: string, input: SemanticProfileInput) {
    const g = gen.current;
    setPending((x) => ({ ...x, save: name }));
    setNotice(null);
    try {
      const s = await api<SemanticStatus>(`${path}/profiles/${encodeURIComponent(name)}`, { method: "PUT", body: input });
      if (g === gen.current) {
        gen.current++;
        setStatus(s);
        setError(null);
      }
    } catch (e) {
      return message(e);
    } finally {
      setPending((x) => ({ ...x, save: undefined }));
    }
    run("test", name);
    return "";
  }

  async function run(kind: "test" | "activate" | "remove" | "disable", profile?: string) {
    if (kind === "disable") gen.current++;
    const g = gen.current;
    setPending((x) => ({ ...x, [kind]: profile ?? true }));
    setNotice(kind === "test" ? { ok: true, text: `Testing ${profile} with the fixed sample…` } : null);
    try {
      const s = await api<SemanticStatus>(kind === "test" ? `${path}/test` : kind === "remove" ? `${path}/profiles/${encodeURIComponent(profile!)}` : path, {
        method: kind === "test" ? "POST" : kind === "activate" ? "PUT" : "DELETE",
        body: kind === "test" || kind === "activate" ? { profile } : undefined,
      });
      if (g !== gen.current) return;
      gen.current++;
      setStatus(s);
      setError(null);
      if (kind === "test") setNotice({ ok: true, text: s.active === profile ? `Test passed. ${profile} is already active.` : `Test passed. Activate ${profile} to start sending the shared passages of every project.` });
      if (kind === "activate") {
        setNotice({ ok: true, text: `Semantic search is on with ${profile}. Indexing runs in the background. Search again to use it.` });
        onModeChanged();
      }
      if (kind === "remove") setNotice({ ok: true, text: `Deleted ${profile} and its key.` });
      if (kind === "disable") {
        setNotice({ ok: true, text: "Semantic search is off. Search is local only." });
        onModeChanged();
      }
    } catch (e) {
      if (g !== gen.current) return;
      gen.current++;
      const failed = e instanceof ApiError && e.code === "test_failed" ? category(e.message.split(": ").at(-1)!) : message(e);
      setNotice({ ok: false, text: `${kind === "test" ? "Test" : kind === "activate" ? "Activation" : kind === "remove" ? "Delete" : "Disable"} failed: ${failed}` });
      reload(); // an earlier approval may have been withdrawn
    } finally {
      setPending((x) => ({ ...x, [kind]: undefined }));
    }
  }

  return { status, error, loading, reload, pending, notice, run, save };
}

export type Semantic = ReturnType<typeof useSemantic>;

// The discoverable state next to search: what leaves Cellar before a query is sent. It opens the search settings.
export function SemanticToggle({ s, onOpen, ref }: { s: Semantic; onOpen: () => void; ref?: Ref<HTMLButtonElement> }) {
  const st = s.status;
  const active = st?.state === "active" ? st.profiles.find((x) => x.name === st.active) : undefined;
  const label = !st
    ? s.error ? "Search mode unknown" : "Checking search mode…"
    : st.state === "active"
      ? `Local + semantic via ${st.active}${active ? ` (${host(active.endpoint)})` : ""}`
      : st.state === "unavailable"
        ? "Semantic profile unavailable, local only"
        : "Local search only";
  const short = !st ? "…" : st.state === "active" ? `+ ${st.active}` : st.state === "unavailable" ? "Local only" : "Local";
  return (
    <button type="button" ref={ref} className={`link semantic-toggle mode-${st?.state ?? "unknown"}`} aria-label={`${label}, Search settings`} title={`${label}. Open search settings`} onClick={onOpen}>
      {st?.state !== "disabled" && <span aria-hidden="true" className="dot" />}
      {short}
    </button>
  );
}

export function SemanticPanel({ s }: { s: Semantic }) {
  const st = s.status;
  const busy = Object.values(s.pending).some(Boolean);
  const [form, setForm] = useState<string | null>(null); // the profile being edited, "" for a new one
  const adding = form === "" || (st?.profiles.length === 0 && form !== null);
  return (
    <section id="semantic-panel" className="semantic-panel" aria-labelledby="semantic-title">
      <div className="cap">
        <h2 id="semantic-title">Semantic search</h2>
        <button className="link cap-action" onClick={s.reload} disabled={s.loading}>{s.loading ? "Refreshing…" : "Refresh"}</button>
      </div>
      <p className="hint">
        Finds entries by meaning, not only by words. When on, it covers every project: the chosen provider receives their shared entries,
        every search and every agent context task. Private notes are indexed locally only.
      </p>

      {s.error && !st ? (
        <div role="alert" className="error-box">
          <p>Could not load semantic settings: {message(s.error)}</p>
          <button className="secondary" onClick={s.reload}>Try again</button>
        </div>
      ) : !st ? (
        <p className="muted" role="status">Loading semantic settings…</p>
      ) : (
        <>
          {s.error && <p role="alert" className="error">Could not refresh: {message(s.error)}</p>}
          {st.state === "unavailable" && (
            <p className="error">
              The active profile could not be loaded. Search is local only. Test and
              activate another profile, or disable semantic search.
            </p>
          )}
          {st.state === "active" && <Indexer st={st} />}
          {st.profiles.length === 0 ? (
            !adding && <p className="note">No provider yet, so search is local only. Add Gemini, or any service with an OpenAI-compatible API, such as one in your own network.</p>
          ) : (
            <>
              <p className="hint">Testing sends only the fixed sample “{SAMPLE}”, never project content. A passing test allows one activation.</p>
              <ul className="profiles" aria-label="Embedding profiles">
                {st.profiles.map((x) => (
                  <Profile key={x.name} x={x} st={st} s={s} busy={busy} editing={form === x.name} onEdit={(on) => setForm(on ? x.name : null)} />
                ))}
              </ul>
            </>
          )}
          {adding ? (
            <ProfileForm st={st} s={s} busy={busy} onClose={() => setForm(null)} />
          ) : (
            <div className="actions">
              <button className={st.profiles.length ? "secondary" : undefined} disabled={busy} onClick={() => setForm("")}>Add provider</button>
            </div>
          )}
          {st.state !== "disabled" && (
            <div className="actions">
              <button className="secondary" onClick={() => s.run("disable")} disabled={!!s.pending.disable}>
                {s.pending.disable ? "Disabling…" : "Disable semantic search"}
              </button>
              {s.pending.test && <span className="hint">Disabling cancels the running test.</span>}
            </div>
          )}
        </>
      )}
      <p role="status" aria-live="polite" className={s.notice ? (s.notice.ok ? "success" : "error") : undefined}>{s.notice?.text}</p>
    </section>
  );
}

function Profile({ x, st, s, busy, editing, onEdit }: { x: SemanticProfile; st: SemanticStatus; s: Semantic; busy: boolean; editing: boolean; onEdit: (on: boolean) => void }) {
  const isActive = st.state === "active" && st.active === x.name;
  const [asking, setAsking] = useState(false);
  return (
    <li className="profile" aria-label={x.name}>
      <div className="profile-line">
        <strong>{x.name}</strong>
        {isActive ? <span className="state tag tag-ok">Active</span>
          : x.tested ? <span className="state tag tag-ok">Test passed</span>
          : x.last_test && x.last_test !== "ok" ? <span className="state tag tag-bad">Last test: {category(x.last_test)}</span>
          : <span className="state tag">Not tested</span>}
      </div>
      <dl className="facts">
        <dt>Provider</dt><dd>{x.provider === "gemini" ? "Gemini" : "OpenAI-compatible"}</dd>
        <dt>Destination</dt><dd className="mono">{x.endpoint}</dd>
        <dt>Model</dt><dd className="mono">{x.model}</dd>
        <dt>Dimensions</dt><dd>{x.dimensions}{x.request_dimensions ? " (requested)" : " (native)"}</dd>
        <dt>Key</dt><dd>{x.has_key ? "Stored" : "None"}</dd>
      </dl>
      {editing ? <ProfileForm x={x} st={st} s={s} busy={busy} onClose={() => onEdit(false)} /> : asking ? (
        <div role="alertdialog" aria-label={`Delete ${x.name}?`} className="confirm" onKeyDown={(e) => e.key === "Escape" && setAsking(false)}>
          <p><strong>Delete {x.name} and its key?</strong></p>
          <div className="actions">
            <button autoFocus className="danger" disabled={busy} onClick={() => s.run("remove", x.name)}>{s.pending.remove === x.name ? "Deleting…" : "Delete"}</button>
            <button className="secondary" disabled={busy} onClick={() => setAsking(false)}>Cancel</button>
          </div>
        </div>
      ) : (
      <div className="actions">
        <button className="secondary small" disabled={busy} onClick={() => s.run("test", x.name)}>
          {s.pending.test === x.name ? "Testing…" : `Test ${x.name}`}
        </button>
        {!isActive && (
          <button className="small" disabled={busy || !x.tested} onClick={() => s.run("activate", x.name)}>
            {s.pending.activate === x.name ? "Activating…" : st.state === "active" ? `Switch to ${x.name}` : `Activate ${x.name}`}
          </button>
        )}
        <button className="secondary small" disabled={busy} aria-label={`Edit ${x.name}`} onClick={() => onEdit(true)}>Edit</button>
        {!isActive && <button className="secondary small" disabled={busy} aria-label={`Delete ${x.name}…`} onClick={() => setAsking(true)}>Delete…</button>}
      </div>
      )}
    </li>
  );
}

const DEFAULTS = {
  gemini: { name: "gemini", model: "gemini-embedding-2", dimensions: "3072", endpoint: "https://generativelanguage.googleapis.com/v1beta" },
  "openai-compatible": { name: "local", model: "", dimensions: "", endpoint: "" },
};

// Adds a provider, or edits x. The key is typed here once: the server never sends it back.
function ProfileForm({ x, st, s, busy, onClose }: { x?: SemanticProfile; st: SemanticStatus; s: Semantic; busy: boolean; onClose: () => void }) {
  const [provider, setProvider] = useState<SemanticProfile["provider"]>(x?.provider ?? "gemini");
  const d = DEFAULTS[provider];
  const free = (name: string) => (st.profiles.some((p) => p.name === name) ? "" : name);
  const [name, setName] = useState(x?.name ?? free(d.name));
  const [key, setKey] = useState("");
  const [endpoint, setEndpoint] = useState(x?.endpoint ?? d.endpoint);
  const [model, setModel] = useState(x?.model ?? d.model);
  const [dimensions, setDimensions] = useState(x ? String(x.dimensions) : d.dimensions);
  const [request, setRequest] = useState(x?.request_dimensions ?? false);
  const [error, setError] = useState("");
  const active = !!x && st.state === "active" && st.active === x.name; // then only its key may change
  const gemini = provider === "gemini";

  function choose(next: SemanticProfile["provider"]) {
    const n = DEFAULTS[next];
    setProvider(next);
    setName(free(n.name));
    setEndpoint(n.endpoint);
    setModel(n.model);
    setDimensions(n.dimensions);
    setRequest(false);
    setKey(""); // a key typed for one provider is not for the other
    setError("");
  }

  async function submit(e: FormEvent) {
    e.preventDefault();
    if (!x && st.profiles.some((p) => p.name === name)) return setError(`There is already a provider called ${name}.`);
    setError("");
    const failed = await s.save(name, { provider, endpoint: endpoint.trim(), model: model.trim(), dimensions: Number(dimensions), request_dimensions: !gemini && request, api_key: key.trim() });
    if (failed) setError(failed);
    else onClose();
  }

  const fields = (
    <>
      <label htmlFor="sem-endpoint">Address</label>
      <input id="sem-endpoint" className="mono" required value={endpoint} disabled={active} placeholder="http://embeddings:8000/v1" autoComplete="off" autoCapitalize="none" spellCheck={false} onChange={(e) => setEndpoint(e.target.value)} />
      <label htmlFor="sem-model">Model</label>
      <input id="sem-model" className="mono" required value={model} disabled={active} autoComplete="off" autoCapitalize="none" spellCheck={false} onChange={(e) => setModel(e.target.value)} />
      <label htmlFor="sem-dimensions">Dimensions</label>
      <input id="sem-dimensions" type="number" required min={gemini ? 128 : 1} max={gemini ? 3072 : 65536} value={dimensions} disabled={active} onChange={(e) => setDimensions(e.target.value)} />
    </>
  );
  return (
    <form className="profile-form" aria-label={x ? `Edit ${x.name}` : "Add provider"} onSubmit={submit}>
      {!x && (
        <>
          <label htmlFor="sem-provider">Provider</label>
          <select id="sem-provider" autoFocus value={provider} onChange={(e) => choose(e.target.value as SemanticProfile["provider"])}>
            <option value="gemini">Gemini</option>
            <option value="openai-compatible">OpenAI-compatible</option>
          </select>
          <label htmlFor="sem-name">Name</label>
          <input id="sem-name" className="mono" required pattern="[a-z0-9][a-z0-9._\-]{0,63}" title="Lowercase letters, digits, dots, hyphens or underscores" value={name} autoComplete="off" autoCapitalize="none" spellCheck={false} onChange={(e) => setName(e.target.value)} />
        </>
      )}
      <label htmlFor="sem-key">API key{!gemini && " (optional)"}</label>
      <input id="sem-key" type="password" autoFocus={!!x} required={gemini && !x?.has_key} value={key} placeholder={x?.has_key ? "Leave empty to keep the stored key" : undefined} aria-describedby="sem-key-help" autoComplete="off" spellCheck={false} onChange={(e) => setKey(e.target.value)} />
      <p id="sem-key-help" className="hint">
        Stored on this server and never shown again. {active && "While this provider is active only its key can change. Disable semantic search to edit the rest."}
      </p>
      {gemini ? <details className="panel" onInvalidCapture={(e) => (e.currentTarget.open = true)}><summary><span>Model and address</span></summary><div>{fields}</div></details> : fields}
      {!gemini && (
        <label className="attach-agree"><input type="checkbox" checked={request} disabled={active} onChange={(e) => setRequest(e.target.checked)} /> Ask the provider for this length. Only for models that can shorten their vectors.</label>
      )}
      {error && <p role="alert" className="error">{error}</p>}
      <div className="actions">
        <button disabled={busy}>{s.pending.save ? "Saving…" : "Save and test"}</button>
        <button type="button" className="secondary" disabled={busy} onClick={onClose}>Cancel</button>
      </div>
    </form>
  );
}

function Indexer({ st }: { st: SemanticStatus }) {
  const i = st.indexer;
  return (
    <div className="note indexer">
      <p>
        <strong>{i ? (i.idle ? "Indexer idle between passes" : "Indexing in the background…") : "Indexer starting…"}</strong>
        {i && ` (${i.passes} passes, ${i.stored} stored, ${i.skipped} skipped, ${i.failed} failed)`}
      </p>
      {i?.last_error && <p className="error">Last indexing error: {category(i.last_error)}. Failed objects are retried on a later pass.</p>}
      {st.last_search && <p className="error">Last semantic query error: {category(st.last_search)}.</p>}
    </div>
  );
}
