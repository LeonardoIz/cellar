import { expect, test } from "vitest";
import { sections } from "./References";

test("lists headings outside code fences like the server, once each", () => {
  const body = "# Intro\n\ntext\n\n## Findings ##\n\n```\n# not a heading\n```\n\n### C# notes\n\n#nospace\n\n## Findings\n\n~~~\n## fenced\n~~~\n#### Last #";
  expect(sections(body)).toEqual(["Intro", "Findings", "C# notes", "Last"]);
});
