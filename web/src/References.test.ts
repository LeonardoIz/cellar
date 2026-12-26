import { expect, test } from "vitest";
import type { Reference } from "./api";
import { linked, sections } from "./References";

test("lists headings outside code fences like the server, once each", () => {
  const body = "# Intro\n\ntext\n\n## Findings ##\n\n```\n# not a heading\n```\n\n### C# notes\n\n#nospace\n\n## Findings\n\n~~~\n## fenced\n~~~\n#### Last #";
  expect(sections(body)).toEqual(["Intro", "Findings", "C# notes", "Last"]);
});

// The same cases as TestFencesFollowCommonMark in internal/core/objects_test.go.
test.each([
  ["shorter run", "````\n```\n# in\n```\n````\n# after", ["after"]],
  ["longer run closes", "```\n# in\n`````  \n# after", ["after"]],
  ["text after the run", "```\n```go\n# in\n```\n# after", ["after"]],
  ["other character", "~~~\n```\n# in\n~~~\n# after", ["after"]],
  ["inline code", "```x``` is code\n\n# after", ["after"]],
  ["tilde with backticks", "~~~ `x`\n# in\n~~~\n# after", ["after"]],
  ["three spaces", "   ```\n# in\n   ```\n   # after", ["after"]],
  ["four spaces", "    ```\n# in\n    ```\n    # code\n# two", ["two"]],
  ["list item", "- Run\n\n  ```sh\n  # in\n    ```\n\n# after", ["after"]],
  ["numbered item", "1. Run\n\n    ```\n# in\n   ```\n# after", ["after"]],
  ["tab", "\t```\n# in\n       ```\n# after\n\t# code", ["after"]],
  ["indented closing", "```\n    ```\n# in\n```\n# after", ["after"]],
  ["in a nested list", "1. a\n    - b\n\n        ```sh\n        # in\n        ```\n# after", ["after"]],
  ["other spaces", "\u00a0~~~\n\u00a0# no\n# one\n~~~\n~~~\u00a0\n# in", ["one"]],
  ["unclosed", "# before\r\n```\r\n# in", ["before"]],
])("finds the end of code like the server: %s", (_, body, want) => {
  expect(sections(body)).toEqual(want);
});

test("takes a moment on long runs", () => {
  const start = performance.now();
  for (const c of ["~", "`", "# #", "# "]) sections(`${c.repeat(80_000)}\u2028x`);
  expect(performance.now() - start).toBeLessThan(1000);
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
