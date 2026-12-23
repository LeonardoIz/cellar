import { useSyncExternalStore } from "react";
import { preferencesChanged } from "./account";
import { animate, Icon, Indicator } from "./ui";

export type Theme = "system" | "light" | "dark";
const CHANGED = "cellar-theme"; // every place that shows the choice follows it
export const THEME_KEY = "cellar-theme"; // also read before the first paint by public/theme.js

// The attribute on <html> is the source of truth, so the choice holds even when storage is denied.
// Without it, CSS follows prefers-color-scheme, including live changes of the system theme.
export const currentTheme = (): Theme => {
  const t = document.documentElement.dataset.theme;
  return t === "light" || t === "dark" ? t : "system";
};

export function setTheme(theme: Theme) {
  const root = document.documentElement;
  if (theme === "system") delete root.dataset.theme;
  else root.dataset.theme = theme;
  try {
    if (theme === "system") localStorage.removeItem(THEME_KEY);
    else localStorage.setItem(THEME_KEY, theme);
  } catch {
    // Storage denied: the choice lasts for this page only.
  }
  dispatchEvent(new Event(CHANGED));
}

const NEXT: Record<Theme, Theme> = { system: "light", light: "dark", dark: "system" };
const NAME: Record<Theme, string> = { system: "System", light: "Light", dark: "Dark" };

function useTheme() {
  const theme = useSyncExternalStore((on) => (addEventListener(CHANGED, on), () => removeEventListener(CHANGED, on)), currentTheme);
  return [
    theme,
    (next: Theme) => {
      document.documentElement.dataset.switching = "";
      animate(() => (setTheme(next), preferencesChanged()), { still: true });
      setTimeout(() => delete document.documentElement.dataset.switching, 500);
    },
  ] as const;
}

const ICON = { system: "system", light: "sun", dark: "moon" } as const;

// One compact button cycles System → Light → Dark. Its name states the current choice; the title, what a click does.
export function ThemeButton() {
  const [theme, choose] = useTheme();
  return (
    <button type="button" className="link theme" aria-label={`Theme: ${NAME[theme]}`} title={`Theme: ${NAME[theme]}. Switch to ${NAME[NEXT[theme]]}.`} onClick={() => choose(NEXT[theme])}>
      <Icon name={ICON[theme]} />
    </button>
  );
}

// The three choices side by side.
export function ThemeChoice() {
  const [theme, choose] = useTheme();
  return (
    <div className="modes" role="group" aria-label="Theme">
      <Indicator />
      {(Object.keys(NAME) as Theme[]).map((t) => (
        <button key={t} type="button" className="link" aria-pressed={theme === t} onClick={() => choose(t)}><Icon name={ICON[t]} />{NAME[t]}</button>
      ))}
    </div>
  );
}
