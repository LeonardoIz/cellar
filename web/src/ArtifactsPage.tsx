import { useState } from "react";
import type { Api, Artifact, ListedArtifact } from "./api";
import { family, fileSize } from "./artifacts";
import { FAMILIES, fileIcon } from "./ProjectPane";
import { Row } from "./Row";
import { Icon, Loaded, useLoad, useRefresh, When } from "./ui";

// Every project's files in one list, where the artifact site's front page leads. Its filters run here.
export function ArtifactsPage({ api, refresh, href, onOpen }: { api: Api; refresh: number; href: (x: Artifact) => string; onOpen: (x: Artifact) => void }) {
  const list = useLoad(() => api<{ artifacts: ListedArtifact[] }>("/artifacts").then((r) => r.artifacts), [api]);
  useRefresh(refresh, list.reload);
  const [text, setText] = useState("");
  const [project, setProject] = useState("");
  const [kind, setKind] = useState("");
  const [open, setOpen] = useState(false);
  const all = list.data ?? [];
  const projects = [...new Map(all.map((x) => [x.artifact.project_id, x.project]))].sort((a, b) => a[1].localeCompare(b[1]));
  const q = text.trim().toLowerCase();
  const filtered = !!(q || project || kind || open);
  const shown = all.filter(
    (x) =>
      (!project || x.artifact.project_id === project) &&
      (!kind || family(x.artifact) === kind) &&
      (!open || x.page.visibility !== "private") &&
      (!q || `${x.artifact.filename} ${x.page.title} ${x.page.description} ${x.project}`.toLowerCase().includes(q)),
  );
  return (
    <section aria-labelledby="artifacts-title">
      <div className="top head">
        <h1 id="artifacts-title" tabIndex={-1}>Artifacts</h1>
      </div>
      <Loaded state={list} what="artifacts" empty="No artifacts yet. Upload one in a project, or let an agent publish one over MCP.">
        {() => (
          <>
            <div className="filters" role="group" aria-label="Filter artifacts">
              <input type="search" aria-label="Filter by name" placeholder="Filter by name" value={text} onChange={(e) => setText(e.target.value)} maxLength={200} />
              <select aria-label="Project" value={project} onChange={(e) => setProject(e.target.value)}>
                <option value="">All projects</option>
                {projects.map(([id, name]) => <option key={id} value={id}>{name}</option>)}
              </select>
              <select aria-label="Kind" value={kind} onChange={(e) => setKind(e.target.value)}>
                {FAMILIES.map(([k, v]) => <option key={k} value={k}>{v}</option>)}
              </select>
              <select aria-label="Who can open it" value={open ? "link" : ""} onChange={(e) => setOpen(!!e.target.value)}>
                <option value="">Private and shared</option>
                <option value="link">Shared by link</option>
              </select>
              {filtered && <button className="link" onClick={() => (setText(""), setProject(""), setKind(""), setOpen(false))}>Clear filters</button>}
            </div>
            {shown.length ? (
              <ul className="docs" aria-label="Artifacts">
                {shown.map((x) => (
                  <Row
                    key={x.artifact.id}
                    id={x.artifact.id}
                    icon={fileIcon(x.artifact)}
                    title={x.page.title || x.artifact.filename}
                    href={href(x.artifact)}
                    onOpen={() => onOpen(x.artifact)}
                    tag={x.page.visibility !== "private" && <span className="tag" title="Anyone with the link can open it"><Icon name="link" />Shared</span>}
                    excerpt={x.page.description || (x.page.title ? x.artifact.filename : undefined)}
                    meta={<><span title={x.project}>{x.project}</span><span>{fileSize(x.artifact.size)}</span><When at={x.artifact.created_at} /></>}
                  />
                ))}
              </ul>
            ) : (
              <p className="empty">No artifacts match these filters.</p>
            )}
          </>
        )}
      </Loaded>
    </section>
  );
}
