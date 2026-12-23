// The display choices (theme, map on Home) live in the owner's account, the same in every browser. Each browser keeps
// a copy, for the first paint and the sign-in page.
export type Preferences = { theme: "system" | "light" | "dark"; map: boolean };

let save: (() => void) | null = null; // null: nobody is signed in
export const preferencesChanged = () => save?.();
export function keepPreferences(fn: () => Promise<unknown>) {
  let last: Promise<unknown> = Promise.resolve();
  // One at a time, each with the choices of that moment: the last one stored is the last one made. A failure keeps the
  // choice in this browser.
  save = () => void (last = last.then(fn).catch(() => {}));
  return () => void (save = null);
}
