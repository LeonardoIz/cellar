import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { useState } from "react";
import { afterEach, beforeEach, expect, test, vi } from "vitest";
import { ApiError, type Api, type Artifact } from "./api";
import { attachmentRef, Markdown } from "./markdown";
import { Attachment, attachmentMarkdown, sniff, verifiedMedia, type AttachTarget } from "./media";
import { MarkdownField } from "./Prose";

afterEach(cleanup);
beforeEach(() => {
  URL.createObjectURL = vi.fn(() => "blob:media");
  URL.revokeObjectURL = vi.fn();
});

const SHA = "a".repeat(64);
const bin = (s: string) => Uint8Array.from(s, (c) => c.charCodeAt(0));
const b64 = (s: string) => btoa(s);
const MP4 = "\x00\x00\x00\x18ftypmp42\x00\x00\x00\x00mp42isom";
const PNG = "\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR";
const MP3 = "ID3\x04\x00\x00\x00\x00\x00\x00";
const WEBM = "\x1a\x45\xdf\xa3\x9f\x42\x86\x81\x01";
const artifact = (over: Partial<Artifact> = {}) =>
  ({ id: "art-1", revision: 1, current_revision: 1, filename: "clip.mp4", declared_media_type: "video/mp4", digest: SHA, size: 24, project_id: "p1", author: { id: "o", name: "Owner", kind: "owner" }, created_at: "2026-12-21T00:00:00Z", ...over }) as Artifact;

test("media types come from the leading bytes, never from names or declared types", () => {
  expect(sniff(PNG)).toEqual({ kind: "image", type: "image/png" });
  expect(sniff(MP3)).toEqual({ kind: "audio", type: "audio/mpeg" });
  expect(sniff("\xff\xfb\x90\x64")).toEqual({ kind: "audio", type: "audio/mpeg" });
  expect(sniff(MP4)).toEqual({ kind: "video", type: "video/mp4" });
  expect(sniff(WEBM)).toEqual({ kind: "video", type: "video/webm" });
  expect(sniff("\xff\xf1\x50\x80")).toBeNull(); // AAC, not MP3
  expect(sniff("<svg xmlns=")).toBeNull();
  expect(sniff("\x00\x00\x00\x14ftypqt  ")).toBeNull();
  // A server answer is played only when its kind, type and bytes agree.
  expect(verifiedMedia({ artifact: artifact(), kind: "video", media_type: "video/mp4", data: b64(MP4) })?.url).toBe("blob:media");
  expect(verifiedMedia({ artifact: artifact(), kind: "audio", media_type: "video/mp4", data: b64(MP4) })).toBeNull();
  expect(verifiedMedia({ artifact: artifact(), kind: "video", media_type: "video/mp4", data: b64(WEBM) })).toBeNull();
  expect(verifiedMedia({ artifact: artifact(), kind: "video", media_type: "video/quicktime", data: b64(MP4) })).toBeNull();
});

test("uploads are linked by digest with a portable, escaped name; only attachments/ references are media", () => {
  const md = attachmentMarkdown({ digest: SHA, filename: "Ridge [north] (1).jpg" });
  expect(md).toBe(`![Ridge \\[north\\] \\(1\\)](attachments/${SHA}/Ridge%20%5Bnorth%5D%20%281%29.jpg)`.replace("\\(1\\)", "(1)"));
  const seen: string[] = [];
  render(<Markdown text={`${md}\n\n![p](attachments/photo.png) ![x](https://example.com/x.png) ![t](attachments/../x) ![u](ATTACHMENTS/x.png)`} media={(src, alt) => (seen.push(`${alt}|${src}`), <span>media</span>)} />);
  expect(seen).toEqual([`Ridge [north] (1)|attachments/${SHA}/Ridge [north] (1).jpg`, "p|attachments/photo.png"]);
  expect(screen.getByText(/image: x, not loaded/)).toBeTruthy();
  expect(attachmentRef("attachments/a%2Fb.png")).toBeNull();
  expect(attachmentRef("attachments/%E0%A4%A")).toBeNull();
  // Without media, as in global memory, nothing resolves.
  cleanup();
  render(<Markdown text="![p](attachments/photo.png)" />);
  expect(screen.getByText(/image: p, not loaded/)).toBeTruthy();
});

test("an attachment plays from verified bytes with controls and no autoplay, or explains what to do", async () => {
  const calls: string[] = [];
  const api = vi.fn(async (path: string) => {
    calls.push(path);
    if (path.includes("missing")) throw new ApiError(404, "not_found", "not found");
    if (path.includes("big.mp4")) return artifact({ id: "big", filename: "big.mp4", size: 9 * 1024 * 1024 });
    if (path.includes("/attachments?")) return artifact();
    return { artifact: artifact(), kind: "video", media_type: "video/mp4", data: b64(MP4) };
  }) as unknown as Api;
  const onOpen = vi.fn();
  const { container } = render(
    <>
      <Attachment api={api} projectId="p1" src={`attachments/${SHA}/clip.mp4`} alt="Dawn" onOpen={onOpen} />
      <Attachment api={api} projectId="p1" src="attachments/missing.png" alt="" onOpen={onOpen} />
      <Attachment api={api} projectId="p1" src="attachments/big.mp4" alt="" onOpen={onOpen} />
    </>,
  );
  const video = await waitFor(() => {
    const v = container.querySelector("video");
    expect(v).toBeTruthy();
    return v!;
  });
  expect(video.getAttribute("src")).toBe("blob:media");
  expect(video.hasAttribute("controls") && !video.hasAttribute("autoplay") && video.getAttribute("preload") === "metadata").toBe(true);
  expect(video.getAttribute("aria-label")).toBe("Dawn");
  expect(calls[0]).toBe(`/projects/p1/attachments?ref=${encodeURIComponent(`attachments/${SHA}/clip.mp4`)}`);
  expect(await screen.findByText("missing.png is not an artifact of this project.")).toBeTruthy();
  await screen.findByText(/big\.mp4 \(9\.0 MB\) is larger than 4\.0 MB/);
  expect(calls.some((c) => c.includes("/artifacts/big/content"))).toBe(false); // too large: never fetched
  await userEvent.click(screen.getByRole("button", { name: "Open in Artifacts" }));
  expect(onOpen).toHaveBeenCalledWith("big", 1);
  cleanup();
  expect(URL.revokeObjectURL).toHaveBeenCalledWith("blob:media");
});

function Field({ attach }: { attach?: AttachTarget }) {
  const [value, setValue] = useState("Intro");
  const [preview, setPreview] = useState(false);
  return (
    <MarkdownField value={value} onValue={setValue} preview={preview} onPreview={setPreview} attach={attach}>
      <textarea aria-label="Body" value={value} onChange={(e) => setValue(e.target.value)} />
    </MarkdownField>
  );
}
const box = () => screen.getByRole("textbox", { name: "Body" }) as HTMLTextAreaElement;
const file = (bytes: string, name: string, type = "") => new File([bin(bytes)], name, { type });
const drop = (files: File[]) => fireEvent.drop(box(), { dataTransfer: { files, types: ["Files"] } });

test("dropped files wait for consent; a private note also needs explicit acknowledgement", async () => {
  const user = userEvent.setup();
  const sent: { path: string; key: string; body: unknown }[] = [];
  const api = vi.fn(async (path: string, init?: { body?: unknown; headers?: Record<string, string> }) => {
    sent.push({ path, key: init!.headers!["Idempotency-Key"], body: init!.body });
    if (sent.length === 1) throw new ApiError(0, "network", "Network error");
    return artifact({ filename: "song.mp3", digest: SHA });
  }) as unknown as Api;
  render(<Field attach={{ api, projectId: "p1", projectName: "Atlas", isPrivate: true }} />, { reactStrictMode: true });
  box().setSelectionRange(5, 5);
  drop([file(MP3, "song.mp3", "audio/mpeg"), file("%PDF-1.7", "doc.pdf", "image/png")]);
  await screen.findByText("Upload to Atlas?");
  expect(api).not.toHaveBeenCalled();
  expect(screen.getByText(/every connected client and agent can list, read and download/)).toBeTruthy();
  expect(screen.getByText(/stay in the project even if you discard this draft/)).toBeTruthy();
  expect(screen.getByText(/This note is private, but its attachments will not be/)).toBeTruthy();
  expect(screen.getByText(/Not a PNG, JPEG, GIF or WebP image/)).toBeTruthy(); // declared image/png, but PDF bytes
  const upload = screen.getByRole("button", { name: "Upload and insert" });
  expect((upload as HTMLButtonElement).disabled).toBe(true);
  await user.click(screen.getByRole("checkbox", { name: /Share these files with every client of Atlas/ }));
  await user.click(upload);
  await screen.findByText(/Try again: a retry never stores the file twice/);
  expect(box().value).toBe("Intro");
  await user.click(screen.getByRole("button", { name: "Try again" }));
  await screen.findByText(/Uploaded 1 file to the artifacts of Atlas/);
  expect(sent.map((s) => s.path)).toEqual(["/projects/p1/artifacts?filename=song.mp3", "/projects/p1/artifacts?filename=song.mp3"]);
  expect(sent[0].key).toBe(sent[1].key); // the retry is idempotent
  expect(box().value).toBe(`Intro\n![song](attachments/${SHA}/song.mp3)\n`);
});

test("pasting into a shared entry asks before uploading, and Cancel uploads nothing", async () => {
  const user = userEvent.setup();
  const api = vi.fn() as unknown as Api;
  render(<Field attach={{ api, projectId: "p1", projectName: "Atlas", isPrivate: false }} />);
  const paste = new Event("paste", { bubbles: true, cancelable: true });
  Object.assign(paste, { clipboardData: { files: [file(PNG, "image.png", "image/png")] } });
  box().dispatchEvent(paste);
  expect(paste.defaultPrevented).toBe(true);
  await screen.findByText("Upload to Atlas?");
  expect(screen.queryByRole("checkbox")).toBeNull();
  await user.click(screen.getByRole("button", { name: "Cancel" }));
  expect(screen.queryByText("Upload to Atlas?")).toBeNull();
  expect(api).not.toHaveBeenCalled();
  expect(box().value).toBe("Intro");
  expect(screen.getByRole("button", { name: "Attach files" })).toBeTruthy();
});

test("without a project, as in global memory, files are refused and nothing is uploaded", async () => {
  render(<Field />);
  expect(screen.queryByRole("button", { name: "Attach files" })).toBeNull();
  drop([file(PNG, "image.png", "image/png")]);
  await screen.findByText(/Files cannot be attached here: global entries hold text only/);
  expect(screen.queryByText(/Upload to/)).toBeNull();
  expect(box().value).toBe("Intro");
});

test("large notes load extra attachments only on request", async () => {
  render(<Markdown text={"![map](attachments/ridge.png)\n\n".repeat(11)} media={() => <span>Loaded</span>} />);
  expect(screen.getAllByText("Loaded")).toHaveLength(10);
  await userEvent.click(screen.getByRole("button", { name: "Load map" }));
  expect(screen.getAllByText("Loaded")).toHaveLength(11);
});
