import { useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState, type PointerEvent } from "react";
import type { Overview, OverviewEdge, Project } from "./api";
import { clampZoom, estimate, fitView, GLOBAL_GROUP, graph, groupOverview, kindLabel, labels, short, type Group, type Measure, type View } from "./graph";
import type { HomeLinks } from "./Home";
import { Go } from "./Row";
import { Icon } from "./ui";

// The workspace as a graph, beside the spaces it draws: every loaded item, joined to its project and to what it cites.
// near: the space pointed at in the list, whose part of the map stands out.
export function HomeMap({ ov, projects, near, links }: { ov: Overview; projects: Project[]; near: string; links: HomeLinks }) {
  const groups = useMemo(() => groupOverview(ov, projects), [ov, projects]);
  const hub = (g: Group) => (g.id === GLOBAL_GROUP ? { href: links.global(), go: () => links.onGlobal() } : { href: links.project(projects.find((p) => p.id === g.id)!), go: () => links.onProject(g.id) });
  const note = [ov.truncated && `The ${ov.limit} items changed last.`, ov.edges_truncated && "Some references are left out."].filter(Boolean).join(" ");
  return (
    <div className="map">
      <Chart groups={groups} edges={ov.edges} links={links} hub={hub} group={near} />
      {note && <p id="map-note" className="map-note">{note}</p>}
    </div>
  );
}

// Label widths from the page's own typefaces; without a canvas (tests) a generous estimate stands in.
function measurer(): Measure {
  if (typeof CanvasRenderingContext2D === "undefined") return estimate;
  const ctx = document.createElement("canvas").getContext("2d");
  if (!ctx) return estimate;
  const css = getComputedStyle(document.documentElement);
  const fonts = [`13px ${css.getPropertyValue("--sans")}`, `600 15px ${css.getPropertyValue("--serif")}`];
  return (text, isHub) => ((ctx.font = fonts[+isHub]), ctx.measureText(short(text, isHub)).width);
}

const tint = (g: Group) => (g.color === "global" ? "gg" : `g${g.color}`);

// Drag to move, the wheel or a pinch to zoom. Points and text keep their size at any zoom: only distances change.
function Chart({ groups, edges, links, hub, group }: { group: string; groups: Group[]; edges: OverviewEdge[] | null; links: HomeLinks; hub: (g: Group) => { href: string; go: () => void } }) {
  const svg = useRef<SVGSVGElement>(null);
  const [size, setSize] = useState({ w: 900, h: 560 });
  const [moved, setMoved] = useState<View | null>(null); // null: fitted, also as the frame or the data change
  const [hover, setHover] = useState("");
  const [fonts, setFonts] = useState(0);
  const aspect = Math.min(2.5, Math.max(0.5, Math.round((size.w / size.h) * 2) / 2)); // in steps, so a small resize moves nothing
  const g = useMemo(() => graph(groups, edges, aspect), [groups, edges, aspect]);
  const at = useMemo(() => new Map(g.points.map((p) => [p.id, p])), [g]);
  const fitted = useMemo(() => fitView(g.points, size.w, size.h), [g, size]);
  const view = moved ?? fitted;
  const measure = useMemo(measurer, [fonts]);
  const named = useMemo(() => labels(g, view.k, measure), [g, view.k, measure]);
  const near = useMemo(() => {
    if (hover) return new Set([hover, ...g.links.flatMap((l) => (l.from === hover ? [l.to] : l.to === hover ? [l.from] : []))]);
    const mine = g.points.filter((p) => p.group.id === group);
    return mine.length ? new Set(mine.map((p) => p.id)) : null;
  }, [g, hover, group]);
  const live = useRef(view);
  live.current = view;

  useLayoutEffect(() => {
    const el = svg.current!;
    const read = () => el.clientWidth && setSize({ w: el.clientWidth, h: el.clientHeight });
    read();
    if (typeof ResizeObserver === "undefined") return;
    const ro = new ResizeObserver(read);
    ro.observe(el);
    return () => ro.disconnect();
  }, []);
  useEffect(() => void document.fonts?.ready.then(() => setFonts((n) => n + 1)), []);

  // Zooms around a place in the frame, which stays where it is.
  const zoom = useCallback((by: number, x: number, y: number) => {
    const v = live.current;
    const k = clampZoom(v.k * by);
    setMoved((live.current = { k, x: x - ((x - v.x) * k) / v.k, y: y - ((y - v.y) * k) / v.k }));
  }, []);
  useEffect(() => {
    const el = svg.current!;
    let scrolled = -Infinity;
    const scroll = (e: Event) => void (scrolled = e.timeStamp);
    const wheel = (e: WheelEvent) => {
      // A page already scrolling goes on past the map. A pinch on a touchpad arrives with Ctrl.
      if (!e.deltaY || (!e.ctrlKey && !e.metaKey && e.timeStamp - scrolled < 250)) return;
      e.preventDefault(); // not passive: the page must not scroll or zoom too
      const r = el.getBoundingClientRect();
      zoom(Math.exp(-e.deltaY * (e.deltaMode ? 0.05 : 0.0016)), e.clientX - r.left, e.clientY - r.top);
    };
    el.addEventListener("wheel", wheel, { passive: false });
    window.addEventListener("scroll", scroll, { passive: true });
    return () => {
      el.removeEventListener("wheel", wheel);
      window.removeEventListener("scroll", scroll);
    };
  }, [zoom]);

  const fingers = useRef(new Map<number, { x: number; y: number }>());
  const dragged = useRef(0);
  function down(e: PointerEvent) {
    if (e.button) return;
    if (!fingers.current.size) dragged.current = 0;
    fingers.current.set(e.pointerId, { x: e.clientX, y: e.clientY });
  }
  function move(e: PointerEvent<SVGSVGElement>) {
    const from = fingers.current.get(e.pointerId);
    if (!from) return;
    const to = { x: e.clientX, y: e.clientY };
    const other = [...fingers.current].find(([id]) => id !== e.pointerId)?.[1];
    fingers.current.set(e.pointerId, to);
    dragged.current += Math.hypot(to.x - from.x, to.y - from.y);
    if (dragged.current < 5) return; // still a click
    e.currentTarget.setPointerCapture?.(e.pointerId);
    const v = live.current;
    setMoved((live.current = { ...v, x: v.x + (to.x - from.x) / (other ? 2 : 1), y: v.y + (to.y - from.y) / (other ? 2 : 1) }));
    if (!other) return;
    const r = e.currentTarget.getBoundingClientRect();
    zoom(Math.hypot(to.x - other.x, to.y - other.y) / Math.max(Math.hypot(from.x - other.x, from.y - other.y), 1), (to.x + other.x) / 2 - r.left, (to.y + other.y) / 2 - r.top);
  }
  const up = (e: PointerEvent) => void fingers.current.delete(e.pointerId);

  // A point reached with the keyboard comes into view.
  function focus(id: string) {
    setHover(id);
    const p = at.get(id)!;
    const v = live.current;
    const [x, y] = [p.x * v.k + v.x, p.y * v.k + v.y];
    if (x < 20 || y < 20 || x > size.w - 20 || y > size.h - 40) setMoved({ ...v, x: size.w / 2 - p.x * v.k, y: size.h / 2 - p.y * v.k });
  }

  const k = view.k;
  const line = (a: { x: number; y: number }, b: { x: number; y: number }) => `M${(a.x * k).toFixed(1)} ${(a.y * k).toFixed(1)}L${(b.x * k).toFixed(1)} ${(b.y * k).toFixed(1)}`;
  return (
    <>
      <svg
        ref={svg}
        className="chart"
        role="group"
        aria-label="Workspace map"
        onPointerDown={down}
        onPointerMove={move}
        onPointerUp={up}
        onPointerCancel={up}
        onPointerLeave={up}
        onClickCapture={(e) => dragged.current >= 5 && (e.preventDefault(), e.stopPropagation())}
        onDragStart={(e) => e.preventDefault()}
      >
        <g transform={`translate(${view.x} ${view.y})`}>
          {g.links.map((l, i) => {
            const lit = hover ? l.from === hover || l.to === hover : !!near?.has(l.from) && near.has(l.to);
            return <path key={i} d={line(at.get(l.from)!, at.get(l.to)!)} className={`${l.kind === "member" ? "member" : "ref"}${near ? (lit ? " lit" : " dim") : ""}`} />;
          })}
          {g.points.map((p, i) => {
            const { node, group } = p;
            const { href, go } = node ? { href: links.node(node), go: () => links.onNode(node) } : hub(group);
            const name = node ? `${node.title}, ${kindLabel(node)} in ${group.label}` : `${group.label}, ${group.id === GLOBAL_GROUP ? "shared by every project" : "project"}`;
            const text = node?.title ?? group.label;
            const dy = named.get(p.id) ?? (hover && near?.has(p.id) ? p.r + 15 : undefined);
            return (
              <Go key={p.id} href={href} onGo={go} className={`node ${tint(group)}${node ? (node.kind === "artifact" ? " file" : "") : " hub"}${near && !near.has(p.id) ? " dim" : ""}`} aria-label={name}>
                <g
                  transform={`translate(${(p.x * k).toFixed(1)} ${(p.y * k).toFixed(1)})`}
                  onMouseEnter={() => setHover(p.id)}
                  onMouseLeave={() => setHover("")}
                  onFocus={() => focus(p.id)}
                  onBlur={() => setHover("")}
                >
                  <title>{node ? `${text}, ${kindLabel(node)}` : text}</title>
                  <g className="pop" style={{ animationDelay: `${Math.min(i * 12, 420)}ms` }}>
                    <circle className="hit" r={p.r + 9} />
                    <circle r={p.r} />
                  </g>
                  {dy !== undefined && <text y={dy} textAnchor="middle">{short(text, !node)}</text>}
                </g>
              </Go>
            );
          })}
        </g>
      </svg>
      <div className="map-zoom" role="group" aria-label="Zoom">
        <button type="button" className="link" aria-label="Zoom in" title="Zoom in" onClick={() => zoom(1.35, size.w / 2, size.h / 2)}><Icon name="add" /></button>
        <button type="button" className="link" aria-label="Zoom out" title="Zoom out" onClick={() => zoom(1 / 1.35, size.w / 2, size.h / 2)}><Icon name="minus" /></button>
        <button type="button" className="link" aria-label="Fit everything" title="Fit everything" disabled={!moved} onClick={() => setMoved(null)}><Icon name="expand" /></button>
      </div>
    </>
  );
}
