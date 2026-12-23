import { o, type Api, type CellarObject, type Reference } from "./api";
import { dateTimeFormat, Loaded, useLoad } from "./ui";

export type Segment = { text: string; changed: boolean };

// Largest token grid (old × new) a diff may build: about 1 MB of work memory, bounded time on any input.
export const MAX_CELLS = 250_000;

const WORDS = /\s+|[^\s]+/g;
const LINES = /[^\n]*\n|[^\n]+/g;

// Marks what each side does not share with the other: words first, whole lines if that is too large, and the whole
// changed middle if even lines are. Common leading and trailing tokens are cut before, so local edits stay cheap.
export function diff(a: string, b: string, lines = false): [Segment[], Segment[]] {
  if (a === b) return [seg(a, false), seg(b, false)];
  const units = lines ? [LINES] : [WORDS, LINES];
  let r = null;
  for (let k = 0; !r; k++) r = tokenDiff(a.match(units[k]) ?? [], b.match(units[k]) ?? [], k === units.length - 1);
  return r;
}

function seg(text: string, changed: boolean): Segment[] {
  return text ? [{ text, changed }] : [];
}

// last: no coarser unit is left, so a middle too large to align is marked changed as a whole.
function tokenDiff(x: string[], y: string[], last: boolean): [Segment[], Segment[]] | null {
  let start = 0;
  while (start < x.length && start < y.length && x[start] === y[start]) start++;
  let ex = x.length;
  let ey = y.length;
  while (ex > start && ey > start && x[ex - 1] === y[ey - 1]) ex--, ey--;
  const n = ex - start;
  const m = ey - start;
  const keepX = new Uint8Array(x.length).fill(1);
  const keepY = new Uint8Array(y.length).fill(1);
  keepX.fill(0, start, ex);
  keepY.fill(0, start, ey);
  if (n * m > MAX_CELLS) {
    if (!last) return null;
  } else if (n && m) {
    // Longest common subsequence of the middle, then walk it to mark the shared tokens.
    const w = m + 1;
    const L = new Uint32Array((n + 1) * w);
    for (let i = n - 1; i >= 0; i--)
      for (let j = m - 1; j >= 0; j--)
        L[i * w + j] = x[start + i] === y[start + j] ? L[(i + 1) * w + j + 1] + 1 : Math.max(L[(i + 1) * w + j], L[i * w + j + 1]);
    for (let i = 0, j = 0; i < n && j < m; ) {
      if (x[start + i] === y[start + j]) keepX[start + i++] = keepY[start + j++] = 1;
      else if (L[(i + 1) * w + j] >= L[i * w + j + 1]) i++;
      else j++;
    }
  }
  return [join(x, keepX), join(y, keepY)];
}

function join(tokens: string[], keep: Uint8Array): Segment[] {
  const out: Segment[] = [];
  tokens.forEach((text, i) => {
    const changed = !keep[i];
    const last = out.at(-1);
    if (last && last.changed === changed) last.text += text;
    else out.push({ text, changed });
  });
  return out;
}

// Untrusted text becomes React text nodes only. Changed runs carry a hidden word for screen readers, as colour,
// strike-through and highlight are visual only.
function Marked({ segments, kind }: { segments: Segment[]; kind: "del" | "ins" }) {
  if (!segments.length) return <span className="muted">None</span>;
  return (
    <>
      {segments.map((s, i) =>
        !s.changed ? (
          s.text
        ) : kind === "del" ? (
          <del key={i}><span className="visually-hidden">[removed: </span>{s.text}<span className="visually-hidden">]</span></del>
        ) : (
          <ins key={i}><span className="visually-hidden">[added: </span>{s.text}<span className="visually-hidden">]</span></ins>
        ),
      )}
    </>
  );
}

type Cited = Pick<Reference, "object_id" | "title" | "cited_revision" | "section" | "project">;

// Titles are not unique. Disambiguate only when two distinct sources share a title.
export function referenceDiff(a: Cited[] | null, b: Cited[] | null) {
  const ids = new Map<string, string>();
  const ambiguous = new Set<string>();
  for (const r of [...(a ?? []), ...(b ?? [])]) {
    if (ids.has(r.title) && ids.get(r.title) !== r.object_id) ambiguous.add(r.title);
    ids.set(r.title, r.object_id);
  }
  const lines = (refs: Cited[] | null) => (refs ?? []).map((r) => {
    const id = ambiguous.has(r.title) ? ` (${r.object_id})` : "";
    return `${r.project ? `${r.project}: ` : ""}${r.title}${id} r${r.cited_revision}${r.section ? ` § ${r.section}` : ""}\n`;
  }).join("");
  return diff(lines(a), lines(b), true);
}

const FIELD: Record<string, string> = { progress: "Progress", next_action: "Next action", status: "Status", replaced_by: "Replaced by", description: "When to use it" };

type Props = { api: Api; projectId: string; selected: CellarObject };

// The selected historical revision next to the current revision of the same object, loaded only when asked for.
export function Compare({ api, projectId, selected }: Props) {
  const want = selected.current_revision;
  const cur = useLoad(() => api<CellarObject>(o(projectId, selected.id, `?revision=${want}`)), [api, projectId, selected.id, want]);
  // A response for an older current revision (the object changed meanwhile) is never shown.
  const data = cur.data?.id === selected.id && cur.data.revision === want ? cur.data : null;
  return (
    <section className="compare" aria-labelledby="compare-title">
      <h2 id="compare-title">
        Compare r{selected.revision} with current r{want}
      </h2>
      <p className="muted">Text only in the selected revision is struck through. Text only in the current revision is highlighted.</p>
      <Loaded state={{ ...cur, data }} what="current revision">
        {(c) => <Panes a={selected} b={c} />}
      </Loaded>
    </section>
  );
}

function Panes({ a, b }: { a: CellarObject; b: CellarObject }) {
  const rows: { label: string; d: [Segment[], Segment[]] }[] = [{ label: "Title", d: diff(a.title, b.title) }];
  // A canvas's JSON is never shown: its derived text is the body.
  const keys = [...new Set([...Object.keys(a.fields ?? {}), ...Object.keys(b.fields ?? {})])].filter((k) => k !== "canvas");
  // The replacement is stored as an ID: its title is in the reference to it.
  const value = (x: CellarObject, k: string) => (k === "replaced_by" && x.references?.find((r) => r.object_id === x.fields?.[k])?.title) || (x.fields?.[k] ?? "");
  for (const k of keys) rows.push({ label: FIELD[k] ?? k, d: diff(value(a, k), value(b, k)) });
  rows.push({ label: a.format === "canvas" ? "Canvas text" : "Body", d: diff(a.body, b.body) });
  rows.push({ label: "References", d: referenceDiff(a.references, b.references) });
  const files = (x: CellarObject) => (x.artifacts ?? []).map((f) => ({ object_id: f.artifact_id, title: f.filename, cited_revision: f.cited_revision }));
  if (a.artifacts || b.artifacts) rows.push({ label: "Artifacts", d: referenceDiff(files(a), files(b)) });
  return (
    <div className="diff">
      {[a, b].map((x, side) => (
        <figure key={side} className="panel" aria-label={`${side ? "Current" : "Selected"} r${x.revision}`}>
          <figcaption className="row spread">
            <strong>{side ? "Current" : "Selected"} r{x.revision}</strong>
            <span className="faint">
              {x.author.name}, <time dateTime={x.created_at}>{dateTimeFormat.format(new Date(x.created_at))}</time>
            </span>
          </figcaption>
          {x.removed && <p className="flag">This revision moves the entry to the trash.</p>}
          <dl className="facts">
            {rows.map((r) => (
              <div key={r.label}>
                <dt>{r.label}</dt>
                <dd>
                  <Marked segments={r.d[side]} kind={side ? "ins" : "del"} />
                </dd>
              </div>
            ))}
          </dl>
        </figure>
      ))}
    </div>
  );
}
