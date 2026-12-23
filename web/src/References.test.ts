import { expect, test } from "vitest";
import type { Reference } from "./api";
import { linked, sections } from "./References";

test("lists headings outside code fences like the server, once each", () => {
  const body = "# Intro\n\ntext\n\n## Findings ##\n\n```\n# not a heading\n```\n\n### C# notes\n\n#nospace\n\n## Findings\n\n~~~\n## fenced\n~~~\n#### Last #";
  expect(sections(body)).toEqual(["Intro", "Findings", "C# notes", "Last"]);
});

test("a [[link]] finds its reference by title, or by slug and title in another project", () => {
  const ref = (object_id: string, title: string, slug?: string): Reference => ({
    object_id, title, type: "document", cited_revision: 1, current_revision: 1, outdated: false, removed: false,
    ...(slug ? { project_id: slug, project: slug, project_slug: slug } : {}),
  });
  const id = (refs: Reference[], name: string) => linked(refs, name)?.object_id;
  const refs = [ref("here", "Plan"), ref("away", "Plan", "tides"), ref("other", "Survey", "tides")];
  expect(id(refs, "Plan")).toBe("here");
  expect(id(refs, "tides:Plan")).toBe("away");
  expect(id(refs, "tides: Plan")).toBe("away");
  expect(id(refs, "old-slug:Survey")).toBe("other"); // the project was renamed since
  expect(id(refs, "Survey")).toBe("other");
  expect(id([ref("a", "Plan", "tides"), ref("b", "Plan", "atlas")], "old:Plan")).toBeUndefined(); // which one?
  expect(id([{ ...ref("x", "Plan", "tides"), purged: true }], "tides:Plan")).toBeUndefined();
  expect(id([ref("x", "note: colon")], "note: colon")).toBe("x");
});
