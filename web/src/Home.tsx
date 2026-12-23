import { useState, type ReactNode } from "react";
import type { Api, Artifact, Client, Overview, OverviewNode, Project } from "./api";
import { COLORS, kindLabel } from "./graph";
import { HomeMap } from "./Map";
import { useMapShown } from "./prefs";
import { Go, Row } from "./Row";
import { Icon, Loaded, typeIcon, useLoad, useRefresh, When, type Load } from "./ui";

// Where each thing on Home and its map leads. Hrefs are real addresses; see Go.
export type HomeLinks = {
  node: (n: OverviewNode) => string;
  project: (p: Project) => string;
  artifact: (x: Pick<Artifact, "id" | "project_id">) => string;
  global: (entryId?: string) => string;
  connections: string;
  onNode: (n: OverviewNode) => void;
  onProject: (id: string) => void;
  onGlobal: (entryId?: string) => void;
  onConnections: () => void;
  onNewProject: () => void;
};

type Props = {
  api: Api;
  projects: Load<Project[]>;
  refresh: { overview: number; clients: number };
  links: HomeLinks;
  firstUse?: ReactNode; // the first project form, shown under the spaces
};

const RECENT = 6;
const RESUME = 3;

// Enter a space, pick up where the work stopped, or reopen what changed last. The map beside the spaces is optional.
export function Home({ api, projects, refresh, links, firstUse }: Props) {
  const overview = useLoad(() => api<Overview>("/overview"), [api]);
  const clients = useLoad(() => api<{ clients: Client[] }>("/clients").then((r) => r.clients ?? []), [api]);
  useRefresh(refresh.overview, overview.reload);
  useRefresh(refresh.clients, clients.reload);
  const nodes = overview.data?.nodes ?? [];
  const list = projects.data ?? [];
  const where = (n: OverviewNode) => (n.kind === "global" ? "Global" : (list.find((p) => p.id === n.project_id)?.name ?? "Project"));
  // What a space holds, while every item is loaded; past the overview's limit a count would be wrong.
  const holds = (mine: OverviewNode[]) => (!overview.data ? "" : !mine.length ? "Empty" : overview.data.truncated ? "" : `${mine.length} ${mine.length === 1 ? "item" : "items"}`);
  const [near, setNear] = useState("");
  const [wanted] = useMapShown();
  const mapped = wanted && nodes.length > 0 && overview.data && projects.data;
  const space = (key: string, name: string, tint: string, href: string, go: () => void, mine: OverviewNode[]) => (
    <li key={key} onMouseEnter={() => setNear(key)} onMouseLeave={() => setNear("")} onFocus={() => setNear(key)} onBlur={() => setNear("")}>
      <Go className={`space ${tint}`} href={href} onGo={go}>
        <i className="dot" aria-hidden="true" />
        <span className="cut" title={name}>{name}</span>
        <small>{holds(mine)}{mine[0] && <When at={mine[0].updated_at} />}</small>
      </Go>
    </li>
  );
  const row = (n: OverviewNode) => (
    <Row
      key={`${n.kind}:${n.id}`}
      id={n.id}
      icon={n.kind === "artifact" ? "file" : typeIcon(n.type ?? "", n.format)}
      title={<>{n.title}<span className="sr-only">, {kindLabel(n)}</span></>}
      name={n.title}
      href={links.node(n)}
      onOpen={() => links.onNode(n)}
      meta={<>{n.historical && <span className="flag">Historical</span>}<span title={where(n)}>{where(n)}</span><When at={n.updated_at} /></>}
    />
  );
  // The latest open handoff of each project: where the owner or an agent left off.
  const open = nodes.filter((n) => n.type === "handoff" && !n.closed);
  const handoffs = open.filter((n, i) => open.findIndex((x) => x.project_id === n.project_id) === i).slice(0, RESUME);
  const recent = nodes.filter((n) => !handoffs.includes(n)).slice(0, RECENT);

  return (
    <section className="home" aria-labelledby="home-title">
      <div className="top head">
        <h1 id="home-title" tabIndex={-1}>Home</h1>
        {!firstUse && <button type="button" onClick={links.onNewProject}><Icon name="add" />New project</button>}
      </div>
      <section aria-labelledby="spaces-title">
        <div className="cap">
          <h2 id="spaces-title">Spaces</h2>
        </div>
        <Loaded state={projects} what="projects">
          {(all) => (
            <div className={mapped ? "spaces-map" : undefined}>
            <ul className="spaces">
              {space("global", "Global", "gg", links.global(), () => links.onGlobal(), nodes.filter((n) => n.kind === "global"))}
              {all.map((p, i) => space(p.id, p.name, `g${i % COLORS}`, links.project(p), () => links.onProject(p.id), nodes.filter((n) => n.project_id === p.id)))}
            </ul>
            {mapped && <HomeMap ov={overview.data!} projects={all} near={near} links={links} />}
            </div>
          )}
        </Loaded>
        {firstUse}
      </section>
      {handoffs.length > 0 && (
        <section aria-labelledby="resume-title">
          <div className="cap"><h2 id="resume-title">Continue</h2></div>
          <ul className="docs">{handoffs.map(row)}</ul>
        </section>
      )}
      {!firstUse && (
        <Loaded state={overview} what="recent updates">
          {() =>
            recent.length > 0 && (
              <section aria-labelledby="recent-title">
                <div className="cap"><h2 id="recent-title">Recent</h2></div>
                <ul className="docs">{recent.map(row)}</ul>
              </section>
            )
          }
        </Loaded>
      )}
      {!firstUse && clients.data && !clients.data.some((c) => !c.revoked_at) && (
        <p className="hint">No agent is connected yet. <Go href={links.connections} onGo={links.onConnections}>Connect the first one</Go></p>
      )}
    </section>
  );
}
