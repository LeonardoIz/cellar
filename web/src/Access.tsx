import type { Access } from "./api";

export const LEVELS: Record<Access, { label: string; help: string }> = {
  full: { label: "Read and write, with Global", help: "The same control as you over projects, artifacts and Global, except for deleting for good. Cannot see private notes or change settings." },
  projects: { label: "Read and write, without Global", help: "Reads and writes every project, and can share artifacts by link. Cannot see Global." },
  read: { label: "Read only", help: "Reads every project and Global, and changes nothing." },
};

// What a client may do, in every project at once: one choice, explained below it, or on hover in a compact row.
export function AccessField(props: { id: string; value: Access; onChange: (a: Access) => void; disabled?: boolean; label?: string; describedBy?: string; compact?: boolean }) {
  const { id, value, onChange, disabled, label, describedBy, compact } = props;
  return (
    <>
      {!label && <label htmlFor={id}>Access</label>}
      <select id={id} className="access" title={compact ? LEVELS[value].help : undefined} value={value} disabled={disabled} aria-label={label} aria-describedby={`${describedBy ? `${describedBy} ` : ""}${id}-help`} onChange={(e) => onChange(e.target.value as Access)}>
        {Object.entries(LEVELS).map(([v, l]) => <option key={v} value={v}>{l.label}</option>)}
      </select>
      <p id={`${id}-help`} className={compact ? "sr-only" : "hint"}>{LEVELS[value].help}</p>
    </>
  );
}
