import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { useRef, useState } from "react";
import { afterEach, expect, test } from "vitest";
import { Markdown } from "./markdown";
import { MarkdownField, Outline, readingTime } from "./Prose";

afterEach(cleanup);

function Field({ initial = "" }: { initial?: string }) {
  const [value, setValue] = useState(initial);
  const [preview, setPreview] = useState(false);
  return (
    <MarkdownField value={value} onValue={setValue} preview={preview} onPreview={setPreview}>
      <textarea aria-label="Body" value={value} onChange={(e) => setValue(e.target.value)} />
    </MarkdownField>
  );
}
const box = () => screen.getByRole("textbox", { name: "Body" }) as HTMLTextAreaElement;
const select = (a: number, b: number) => box().setSelectionRange(a, b);

test("toolbar buttons wrap the selection or insert a sample to type over", async () => {
  const user = userEvent.setup();
  render(<Field initial="make this bold" />);
  select(5, 9);
  await user.click(screen.getByRole("button", { name: "Bold" }));
  expect(box().value).toBe("make **this** bold");
  expect(box().value.slice(box().selectionStart, box().selectionEnd)).toBe("this");
  select(0, 0);
  await user.click(screen.getByRole("button", { name: "Heading" }));
  expect(box().value).toBe("## make **this** bold");
  await user.click(screen.getByRole("button", { name: "Heading" }));
  expect(box().value).toBe("### make **this** bold");
  select(box().value.length, box().value.length);
  await user.click(screen.getByRole("button", { name: "Collapsible" }));
  expect(box().value).toBe("### make **this** bold\n\n<details>\n<summary>Details</summary>\n\nHidden content\n\n</details>");
  expect(box().value.slice(box().selectionStart, box().selectionEnd)).toBe("Hidden content");
  select(0, 0);
  await user.click(screen.getByRole("button", { name: "Highlight" }));
  expect(box().value.startsWith("<mark>highlighted text</mark>###")).toBe(true);
});

test("tasks apply to every selected line and keyboard shortcuts format in place", async () => {
  const user = userEvent.setup();
  render(<Field initial={"one\n- two\n\nthree"} />);
  select(0, box().value.length);
  await user.click(screen.getByRole("button", { name: "Task" }));
  expect(box().value).toBe("- [ ] one\n- [ ] two\n\n- [ ] three");
  select(6, 9);
  fireEvent.keyDown(box(), { key: "i", ctrlKey: true });
  expect(box().value).toBe("- [ ] _one_\n- [ ] two\n\n- [ ] three");
  select(0, 0);
  fireEvent.keyDown(box(), { key: "e", metaKey: true });
  expect(box().value.startsWith("`code`- [ ]")).toBe(true);
});

test("Enter continues lists, tasks, numbers and quotes, and ends them on an empty item", async () => {
  const user = userEvent.setup();
  render(<Field />);
  await user.click(box());
  await user.keyboard("- [[x] done{Enter}next{Enter}{Enter}1. a{Enter}b{Enter}{Enter}> q{Enter}r");
  expect(box().value).toBe("- [x] done\n- [ ] next\n1. a\n2. b\n> q\n> r");
});

test("the toolbar is one tab stop with arrow keys, and Preview keeps the source mounted", async () => {
  const user = userEvent.setup();
  render(<Field initial={"**hi** <kbd>K</kbd>"} />);
  const bar = screen.getByRole("toolbar", { name: "Formatting" });
  expect([...bar.querySelectorAll("button")].filter((b) => b.tabIndex === 0)).toHaveLength(1);
  screen.getByRole("button", { name: "Heading" }).focus();
  await user.keyboard("{ArrowRight}");
  expect(document.activeElement).toBe(screen.getByRole("button", { name: "Bold" }));
  await user.keyboard("{End}");
  expect(document.activeElement).toBe(screen.getByRole("button", { name: "Preview" }));
  await user.keyboard("{Enter}");
  const preview = screen.getByRole("region", { name: "Preview" });
  expect(preview.querySelector("strong")!.textContent).toBe("hi");
  expect(preview.querySelector("kbd")!.textContent).toBe("K");
  expect(screen.getByRole("button", { name: "Bold" })).toHaveProperty("disabled", true);
  expect(screen.getByRole("button", { name: "Preview" }).tabIndex).toBe(0); // still reachable while the formats are off
  expect(screen.queryByRole("textbox", { name: "Body" })).toBeNull();
  await user.click(screen.getByRole("button", { name: "Preview" }));
  expect(box().value).toBe("**hi** <kbd>K</kbd>");
});

function Page({ text }: { text: string }) {
  const ref = useRef<HTMLElement>(null);
  return (
    <>
      <Outline root={ref} text={text} />
      <article ref={ref}>
        <Markdown text={text} />
      </article>
    </>
  );
}

test("the outline lists top-level headings, moves focus to one, and hides for a single heading", async () => {
  const user = userEvent.setup();
  const { rerender } = render(<Page text={"# One\n\ntext\n\n## Two\n\n> ## Quoted\n\n### Three"} />);
  const nav = screen.getByRole("navigation", { name: "On this page" });
  const items = [...nav.querySelectorAll("li button")].map((b) => b.textContent);
  expect(items).toEqual(["One", "Two", "Three"]);
  const toggle = screen.getByRole("button", { name: "On this page" });
  await user.click(toggle);
  expect(toggle.getAttribute("aria-expanded")).toBe("true");
  await user.click(screen.getByRole("button", { name: "Two" }));
  expect(document.activeElement).toBe(screen.getByRole("heading", { name: "Two" }));
  expect(toggle.getAttribute("aria-expanded")).toBe("false");
  rerender(<Page text={"# Only"} />);
  expect(screen.queryByRole("navigation", { name: "On this page" })).toBeNull();
});

test("reading time counts the words after the front matter", () => {
  expect(readingTime("---\ntags: [a]\n---\n" + "word ".repeat(10))).toBe("1 min read");
  expect(readingTime("word ".repeat(441))).toBe("3 min read");
});
