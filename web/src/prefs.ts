import { useCallback, useSyncExternalStore } from "react";
import { preferencesChanged } from "./account";

// Per owner and project preferences on this device. Only IDs and the owner's own folder labels are kept: never
// titles, bodies, queries or credentials. Without storage (denied, private mode, full) they last for this tab.
export type Prefs = { favorites: string[]; folders: Record<string, string>; recent: string[] };
export const EMPTY_PREFS: Prefs = { favorites: [], folders: {}, recent: [] };
export const MAX_RECENT = 8;
export const MAX_FOLDER = 40;
const MAX_IDS = 500;
const ID = /^[\w-]{1,100}$/; // object and artifact IDs; recents carry an "o:" or "a:" prefix

export const prefsKey = (owner: string, project: string) => `cellar-prefs:${owner}:${project}`;

const memory = new Map<string, Prefs>();
const listeners = new Set<() => void>();

export const folderName = (s: string) => s.replace(/[\u0000-\u001f\u007f]/g, "").trim().slice(0, MAX_FOLDER);

// Whatever storage holds is untrusted: anything unexpected is dropped, never shown.
export function sanitize(raw: unknown): Prefs {
  if (!raw || typeof raw !== "object") return EMPTY_PREFS;
  const r = raw as Record<string, unknown>;
  const ids = (v: unknown, ok: (s: string) => boolean) => (Array.isArray(v) ? [...new Set(v.filter((x): x is string => typeof x === "string" && ok(x)))] : []);
  const folders: Record<string, string> = {};
  if (r.folders && typeof r.folders === "object")
    for (const [id, name] of Object.entries(r.folders).slice(0, MAX_IDS)) if (ID.test(id) && typeof name === "string" && folderName(name)) folders[id] = folderName(name);
  return {
    favorites: ids(r.favorites, (s) => ID.test(s)).slice(0, MAX_IDS),
    folders,
    recent: ids(r.recent, (s) => /^[oa]:/.test(s) && ID.test(s.slice(2))).slice(0, MAX_RECENT),
  };
}

function read(key: string): Prefs {
  let v = memory.get(key);
  if (v) return v;
  v = EMPTY_PREFS;
  try {
    const raw = localStorage.getItem(key);
    if (raw) v = sanitize(JSON.parse(raw));
  } catch {
    // storage unavailable or corrupt: start empty
  }
  memory.set(key, v);
  return v;
}

export function updatePrefs(owner: string, project: string, fn: (p: Prefs) => Prefs) {
  const key = prefsKey(owner, project);
  const next = sanitize(fn(read(key)));
  memory.set(key, next);
  try {
    localStorage.setItem(key, JSON.stringify(next));
  } catch {
    // kept in memory for this tab only
  }
  listeners.forEach((l) => l());
}

// Tests and sign-out: forget the in-memory copies, so the next read comes from storage again.
export function forgetPrefs() {
  memory.clear();
  mapShown = null;
}

const subscribe = (l: () => void) => (listeners.add(l), () => void listeners.delete(l));

export function usePrefs(owner: string, project: string) {
  const prefs = useSyncExternalStore(subscribe, () => (project ? read(prefsKey(owner, project)) : EMPTY_PREFS));
  const update = useCallback((fn: (p: Prefs) => Prefs) => project && updatePrefs(owner, project, fn), [owner, project]);
  return [prefs, update] as const;
}

export const toggleFavorite = (id: string) => (p: Prefs): Prefs => ({ ...p, favorites: p.favorites.includes(id) ? p.favorites.filter((x) => x !== id) : [id, ...p.favorites] });
export const setFolder = (id: string, name: string) => (p: Prefs): Prefs => {
  const folders = { ...p.folders };
  if (folderName(name)) folders[id] = folderName(name);
  else delete folders[id];
  return { ...p, folders };
};
export const addRecent = (entry: string) => (p: Prefs): Prefs => ({ ...p, recent: [entry, ...p.recent.filter((x) => x !== entry)].slice(0, MAX_RECENT) });

// Whether Home draws the map beside the spaces: a choice of the account, copied here. Only "off" is stored.
export const MAP_KEY = "cellar-map";
let mapShown: boolean | null = null; // null: not read yet

export function readMapShown() {
  if (mapShown === null) {
    try {
      mapShown = localStorage.getItem(MAP_KEY) !== "off";
    } catch {
      mapShown = true;
    }
  }
  return mapShown;
}

export function setMapShown(on: boolean) {
  mapShown = on;
  try {
    if (on) localStorage.removeItem(MAP_KEY);
    else localStorage.setItem(MAP_KEY, "off");
  } catch {
    // kept in memory for this tab only
  }
  listeners.forEach((l) => l());
}

const chooseMap = (on: boolean) => (setMapShown(on), preferencesChanged());
export const useMapShown = () => [useSyncExternalStore(subscribe, readMapShown), chooseMap] as const;
