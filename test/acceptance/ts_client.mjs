// TypeScript MCP SDK client driven by trial.py over stdin/stdout, one JSON object per line.
// First line: {"url", "token"}. Then {"tool", "arguments"} per call, answered with
// {"isError", "text", "ms"} or {"error", "ms"}, or {"list": true}, answered with {"tools", "ms"}.
// EOF closes the session. The token never reaches stdout.
import { createInterface } from "node:readline";
import { Client } from "@modelcontextprotocol/sdk/client/index.js";
import { StreamableHTTPClientTransport } from "@modelcontextprotocol/sdk/client/streamableHttp.js";

const lines = createInterface({ input: process.stdin })[Symbol.asyncIterator]();
const say = (x) => process.stdout.write(JSON.stringify(x) + "\n");

const { value: first } = await lines.next();
const { url, token } = JSON.parse(first);
const transport = new StreamableHTTPClientTransport(new URL(url), {
  requestInit: { headers: { Authorization: `Bearer ${token}` } },
});
const client = new Client({ name: "cellar-acceptance-ts", version: "1.0.0" });
try {
  await client.connect(transport);
  say({ connected: true, server: client.getServerVersion() });
} catch (err) {
  say({ error: String(err?.message ?? err) });
  process.exit(0);
}

for (let next = await lines.next(); !next.done; next = await lines.next()) {
  const { tool, arguments: args, list } = JSON.parse(next.value);
  const start = performance.now();
  const ms = () => Math.round((performance.now() - start) * 1000) / 1000;
  try {
    if (list) {
      const tools = [];
      let cursor;
      do {
        const page = await client.listTools(cursor ? { cursor } : undefined);
        tools.push(...page.tools);
        cursor = page.nextCursor;
      } while (cursor);
      say({ tools, ms: ms() });
    } else {
      const result = await client.callTool({ name: tool, arguments: args });
      say({ isError: !!result.isError, text: result.content[0].text, ms: ms() });
    }
  } catch (err) {
    say({ error: String(err?.message ?? err), ms: ms() });
  }
}
await client.close();
