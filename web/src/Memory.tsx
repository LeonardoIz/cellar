import { useState, type FormEvent } from "react";
import { p, type AgentContext, type Api, type ContextItem } from "./api";
import { message } from "./ui";

const DEFAULT_TOKENS = 2000; // the server's default budget
const MAX_TOKENS = 32000;
const GROUPS = [
  ["handoffs", "Context"],
  ["decisions", "Decisions"],
  ["findings", "Findings"],
  ["documents", "Shared notes"],
] as const;

// Shows exactly what an agent receives from GET /context. It is requested only on demand, so nothing reaches a provider
// while the owner types. Private notes are never part of it.
export function ContextPreview({ api, projectId, active }: { api: Api; projectId: string; active?: string }) {
  const [task, setTask] = useState("");
  const [budget, setBudget] = useState(String(DEFAULT_TOKENS));
  const [state, setState] = useState<{ step: "idle" } | { step: "loading" } | { step: "done"; data: AgentContext } | { step: "error"; text: string }>({ step: "idle" });
  const [problem, setProblem] = useState("");

  async function preview(e: FormEvent) {
    e.preventDefault();
    const n = Number(budget);
    if (!Number.isInteger(n) || n < 1 || n > MAX_TOKENS) return setProblem(`Use a whole number from 1 to ${MAX_TOKENS}.`);
    setProblem("");
    setState({ step: "loading" });
    const q = new URLSearchParams({ max_tokens: String(n), ...(task.trim() ? { task: task.trim() } : {}) });
    try {
      const data = await api<AgentContext>(p(projectId, `/context?${q}`));
      setState({ step: "done", data });
    } catch (err) {
      setState({ step: "error", text: message(err) });
    }
  }

  return (
    <details className="panel context-preview">
      <summary>
        <span>Preview agent context</span>
        <small>What an agent receives</small>
      </summary>
      <div>
      <p className="hint">
        The project’s skills by name and handoffs first, then decisions, findings and shared notes, within a token budget. Private notes are never included.
      </p>
      <form className="context-form" aria-label="Preview agent context" noValidate onSubmit={preview}>
        <div>
          <label htmlFor="context-task">Task <span className="muted">(optional)</span></label>
          <input id="context-task" value={task} maxLength={1000} autoComplete="off" onChange={(e) => setTask(e.target.value)} aria-describedby="context-task-help" />
          <p id="context-task-help" className="hint">
            {active
              ? `Ranks entries by relevance. Semantic search is on, so a task is also sent to ${active}.`
              : "Ranks entries by relevance, locally."}
          </p>
        </div>
        <div>
          <label htmlFor="context-budget">Token budget</label>
          <input
            id="context-budget"
            inputMode="numeric"
            value={budget}
            aria-invalid={!!problem}
            aria-describedby={problem ? "context-budget-error" : undefined}
            onChange={(e) => setBudget(e.target.value)}
          />
          {problem && <p id="context-budget-error" className="field-error">{problem}</p>}
        </div>
        <div className="actions">
          <button className="secondary" disabled={state.step === "loading"}>{state.step === "loading" ? "Loading…" : "Preview"}</button>
        </div>
      </form>
      {state.step === "error" && <p role="alert" className="error">Could not load the context: {state.text}</p>}
      {state.step === "done" && <Result data={state.data} />}
      </div>
    </details>
  );
}

function Result({ data }: { data: AgentContext }) {
  const semantic = data.search_modes.includes("semantic");
  return (
    <div className="context-result" role="region" aria-label="Agent context">
      <p role="status">
        <strong>{data.tokens.toLocaleString("en")} of {data.max_tokens.toLocaleString("en")} tokens</strong>
        {data.truncated ? `, truncated, ${data.omitted} left out` : ", everything fits"}
        {semantic ? ", ranked with semantic search" : ", ranked locally"}
      </p>
      {!!data.skills?.length && (
        <section aria-label="Skills">
          <h3>Skills</h3>
          <ul className="lines">
            {data.skills.map((x, i) => (
              <li key={i} className="line">
                <span className="ref-title">{x.name}</span>
                <p className="short">{x.description}</p>
              </li>
            ))}
          </ul>
        </section>
      )}
      {GROUPS.map(([k, label]) =>
        data[k].length ? (
          <section key={k} aria-label={label}>
            <h3>{label}</h3>
            <ul className="lines">
              {data[k].map((x) => <Line key={x.id} x={x} />)}
            </ul>
          </section>
        ) : null,
      )}
      {!!data.more?.length && (
        <p className="hint">Left out for lack of budget, available to read on request: {data.more.map((m) => m.title).join(", ")}.</p>
      )}
      <details className="panel">
        <summary>Payload</summary>
        <pre className="payload">{JSON.stringify(data, null, 2)}</pre>
      </details>
    </div>
  );
}

function Line({ x }: { x: ContextItem }) {
  return (
    <li className="line">
      <span className="ref-title">{x.title}</span>
      {x.section && <span className="muted"> § {x.section}</span>}
      {x.fields?.next_action && <p className="small">Next action: {x.fields.next_action}</p>}
      {x.text && <p className="short">{x.text}{x.text_truncated ? "…" : ""}</p>}
    </li>
  );
}
