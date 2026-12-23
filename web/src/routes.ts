import type { Selection } from "./Detail";
import { SECTIONS, type SectionName } from "./ProjectPane";

export type Page = "home" | "global" | "artifacts" | "project" | "settings" | "new";
export type Tab = "account" | "data" | "search" | "trash";
export const TABS: [Tab, string][] = [["account", "Account"], ["data", "Data"], ["search", "Search"], ["trash", "Trash"]];

// What the address names. Drafts, queries and tokens never go in it.
// artifactRev: the artifact revision shown, 0 for the current one. entry and entryRev: the Global entry shown.
export type View = { page: Page; projectId: string; section: SectionName; selection: Selection | null; artifact: string; artifactRev?: number; tab: Tab; entry: string; entryRev: number };
export const START: View = { page: "home", projectId: "", section: "documents", selection: null, artifact: "", tab: "account", entry: "", entryRev: 0 };

export type Route =
  | { page: "home" | "artifacts" | "new" }
  | { page: "global"; entry: string; entryRev: number }
  | { page: "settings"; tab: Tab }
  | { page: "project"; slug: string; section: SectionName; selection?: Selection; artifact?: string; artifactRev?: number };

const revNumber = (s?: string) => (/^r[1-9]\d{0,8}$/.test(s ?? "") ? Number(s!.slice(1)) : 0);
const esc = encodeURIComponent;

// The server answers these paths with the view: keep them alike with IsView in internal/webui.
export function toPath(v: View, slug?: string) {
  if (v.page === "home") return "/";
  if (v.page === "artifacts") return "/artifacts";
  if (v.page === "global") return `/global${v.entry ? `/${esc(v.entry)}${v.entryRev ? `/r${v.entryRev}` : ""}` : ""}`;
  if (v.page === "settings") return `/settings/${v.tab}`;
  if (v.page === "new") return "/new-project";
  if (!slug) return "";
  const base = `/p/${esc(slug)}/${v.section}`;
  if (v.selection) return `${base}/${esc(v.selection.objectId)}/r${v.selection.revision}`;
  return v.artifact ? `${base}/artifact/${esc(v.artifact)}${v.artifactRev ? `/r${v.artifactRev}` : ""}` : base;
}

// Anything malformed reads as no route at all, and the view keeps or picks its own.
export function parsePath(path: string): Route | null {
  let parts: string[];
  try {
    parts = path.split("/").filter(Boolean).map(decodeURIComponent);
  } catch {
    return null;
  }
  const [first, second, third] = parts;
  if (!first || (parts.length === 1 && first === "map")) return { page: "home" }; // the map was a page until it moved to Home
  if (first === "global") return { page: "global", entry: second ?? "", entryRev: second ? revNumber(third) : 0 };
  if (first === "settings") return { page: "settings", tab: TABS.some(([t]) => t === second) ? (second as Tab) : second === "projects" ? "data" : "account" };
  if (parts.length === 1 && first === "new-project") return { page: "new" };
  if (parts.length === 1 && first === "artifacts") return { page: "artifacts" };
  if (first !== "p" || !second) return null;
  const section = SECTIONS.find(([s]) => s === third)?.[0] ?? "documents";
  const [id, rev, artifactRev] = parts.slice(3);
  if (id === "artifact" && rev) return { page: "project", slug: second, section, artifact: rev, ...(revNumber(artifactRev) ? { artifactRev: revNumber(artifactRev) } : {}) };
  if (id && revNumber(rev)) return { page: "project", slug: second, section, selection: { objectId: id, revision: revNumber(rev) } };
  return { page: "project", slug: second, section };
}

// Addresses were fragments such as #/harbor-survey/documents until 0.1. Links saved then keep working: returns today's
// address of one, or "" for any other fragment.
export function fromFragment(hash: string) {
  if (!hash.startsWith("#/")) return "";
  const path = hash.slice(1);
  const parts = path.split("/").filter(Boolean);
  if (!parts.length) return "/";
  // "settings", "global", "map" and "new-project" are valid project slugs too: a project address always named its section.
  const place = ["settings", "global"].includes(parts[0]) || (["map", "new-project"].includes(parts[0]) && parts.length === 1);
  return place && !SECTIONS.some(([s]) => s === parts[1]) ? path : `/p${path}`;
}
