import mermaid from "mermaid";

// The page inside a Mermaid diagram's frame. The frame is sandboxed (scripts only, opaque origin) and served with a CSP
// that allows no requests, so neither Mermaid nor the diagram source can reach the app, its cookies or the network. It
// draws one diagram from its parent and answers with its height, or with a failure.
const XLINK = "http://www.w3.org/1999/xlink";
const out = document.getElementById("out")!;
document.body.style.margin = "0";
let done = false;

const report = () => parent.postMessage({ type: "size", height: document.documentElement.scrollHeight }, "*");

addEventListener("message", async (e) => {
  if (e.source !== parent || done) return;
  const { code, dark } = (e.data ?? {}) as { code?: unknown; dark?: unknown };
  if (typeof code !== "string") return;
  done = true;
  document.documentElement.style.colorScheme = dark ? "dark" : "light"; // a matching scheme keeps the frame transparent
  const [text, muted, line, surface] = dark ? ["#e7e5e4", "#a8a29e", "#57534e", "#1c1917"] : ["#1c1917", "#78716c", "#a8a29e", "#f5f5f4"];
  mermaid.initialize({
    startOnLoad: false,
    securityLevel: "strict",
    maxTextSize: 20_000,
    theme: "base",
    fontFamily: 'ui-sans-serif, system-ui, -apple-system, "Segoe UI", Roboto, sans-serif',
    themeVariables: { darkMode: !!dark, background: "transparent", primaryColor: surface, primaryTextColor: text, primaryBorderColor: line, lineColor: muted, secondaryColor: surface, tertiaryColor: surface, textColor: text },
  });
  try {
    const { svg } = await mermaid.render("diagram", code);
    out.innerHTML = svg; // Mermaid's strict mode has sanitized the labels; this document has no access to anything anyway
    // A drawn diagram never navigates or loads anything: links and external references lose their targets.
    for (const el of out.querySelectorAll("[href], [*|href]")) {
      if (!el.getAttribute("href")?.startsWith("#")) el.removeAttribute("href");
      if (!el.getAttributeNS(XLINK, "href")?.startsWith("#")) el.removeAttributeNS(XLINK, "href");
    }
    report();
    new ResizeObserver(report).observe(out);
  } catch {
    parent.postMessage({ type: "error" }, "*");
  }
});

parent.postMessage({ type: "ready" }, "*");
