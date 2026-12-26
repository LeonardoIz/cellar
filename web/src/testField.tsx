import { screen } from "@testing-library/react";
import { useState } from "react";
import type { AttachTarget } from "./media";
import { MarkdownField } from "./Prose";

export function Field({ initial = "", attach }: { initial?: string; attach?: AttachTarget }) {
  const [value, setValue] = useState(initial);
  const [preview, setPreview] = useState(false);
  return (
    <MarkdownField value={value} onValue={setValue} preview={preview} onPreview={setPreview} attach={attach}>
      <textarea aria-label="Body" value={value} onChange={(e) => setValue(e.target.value)} />
    </MarkdownField>
  );
}
export const box = () => screen.getByRole("textbox", { name: "Body" }) as HTMLTextAreaElement;
