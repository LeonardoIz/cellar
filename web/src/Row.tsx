import type { MouseEvent, ReactNode } from "react";
import { Icon, type IconName } from "./ui";

// A link inside Cellar: a real address, for a new tab or copying it; a plain click goes through the workspace's own
// navigation, with its draft and token guards.
export function Go({ href, onGo, children, ...rest }: { href: string; onGo: () => void; children: ReactNode; className?: string; id?: string; "aria-label"?: string; title?: string; "aria-current"?: "page"; "data-object"?: string }) {
  const click = (e: MouseEvent) => {
    if (e.button !== 0 || e.metaKey || e.ctrlKey || e.shiftKey || e.altKey) return; // new tab or window: the browser's
    e.preventDefault();
    onGo();
  };
  return <a href={href} onClick={click} {...rest}>{children}</a>;
}

// The row of every list: an icon, the title, which opens it and covers the whole row, with its kind; one line of text
// below; and who and when at the end, quiet. IDs and revision numbers stay out of rows: the detail shows them.
export function Row({ id, icon, labelId, title, name, current, href, onOpen, tag, meta, excerpt, snippet, choice }: {
  id: string;
  icon: IconName; // quiet and decorative: the row's tag still names the type
  labelId?: string; // lets the row's tools name the entry they act on
  title: ReactNode;
  name?: string; // the title as plain text, when it is not
  current?: boolean;
  href?: string; // with it the title is a link
  onOpen?: () => void; // without it the row opens nothing
  tag?: ReactNode;
  meta: ReactNode;
  excerpt?: string;
  snippet?: ReactNode;
  choice?: { checked: boolean; onToggle: () => void }; // while selecting, the row ticks its box instead of opening
}) {
  const full = name ?? (typeof title === "string" ? title : undefined); // titles are cut at two lines
  return (
    <li>
      {choice ? <input type="checkbox" id={`pick-${id}`} checked={choice.checked} onChange={choice.onToggle} /> : <Icon name={icon} />}
      <div className="row-title">
        {choice ? (
          <label className="doc-title" htmlFor={`pick-${id}`} title={full}>{title}</label>
        ) : !onOpen ? (
          <span className="doc-title" title={full}>{title}</span>
        ) : href ? (
          <Go id={labelId} className="doc-title" href={href} onGo={onOpen} title={full} data-object={id}>{title}</Go>
        ) : (
          <button id={labelId} className="doc-title" data-object={id} title={full} aria-current={current ? "true" : undefined} onClick={onOpen}>{title}</button>
        )}
        {tag}
      </div>
      {excerpt && <p className="short">{excerpt}</p>}
      {snippet && <p className="snippet">{snippet}</p>}
      <div className="meta">{meta}</div>
    </li>
  );
}
