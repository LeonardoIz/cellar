// What the trials share: redacted evidence output, the server process and an MCP client that records what it receives.
import { spawn } from "node:child_process";
import { createInterface } from "node:readline";
import { Client } from "@modelcontextprotocol/sdk/client/index.js";
import { StreamableHTTPClientTransport } from "@modelcontextprotocol/sdk/client/streamableHttp.js";

export const secrets = [];
export const secret = (v) => (secrets.push(v), v);
export const redact = (s) => secrets.reduce((t, x) => t.split(x).join("[redacted]"), String(s));
export const record = (step, observed = {}) => console.log(redact(JSON.stringify({ step, ...observed })));
export function check(cond, what) {
  if (!cond) throw new Error(`check failed: ${what}`);
}

// Starts `cellar serve` with only the given environment and resolves with the match of `ready` in its log.
export async function startServer(bin, data, addr, env, log, ready) {
  const server = spawn(bin, ["serve", "-addr", addr, "-data", data], { env: { PATH: process.env.PATH, HOME: process.env.HOME, ...env }, stdio: ["ignore", "ignore", "pipe"] });
  const lines = createInterface({ input: server.stderr });
  const match = await new Promise((resolve, reject) => {
    server.once("exit", (c) => reject(new Error(`server exited ${c}`)));
    setTimeout(() => reject(new Error("server did not report its address within 10 s")), 10_000).unref();
    lines.on("line", (l) => {
      log.push(l);
      const m = l.match(ready);
      if (m) resolve(m);
    });
  }).catch(async (err) => {
    await stopServer(server, "SIGKILL");
    throw err;
  });
  server.removeAllListeners("exit");
  return { server, match };
}

export async function stopServer(server, signal = "SIGTERM") {
  if (!server || server.exitCode !== null || server.signalCode !== null) return;
  const exited = new Promise((r) => server.once("exit", r));
  server.kill(signal);
  await exited;
}

export async function mcpConnect(base, token, seen) {
  const c = new Client({ name: "cellar-e2e", version: "1.0.0" });
  await c.connect(new StreamableHTTPClientTransport(new URL(`${base}/mcp`), { requestInit: { headers: { Authorization: `Bearer ${token}` } } }));
  return {
    instructions: c.getInstructions() ?? "",
    async call(name, args) {
      const r = await c.callTool({ name, arguments: args });
      seen.push(r.content[0].text);
      return { isError: !!r.isError, text: r.content[0].text };
    },
    async ok(name, args) {
      const r = await this.call(name, args);
      if (r.isError) throw new Error(`check failed: ${name} ${redact(JSON.stringify(args))}: ${redact(r.text).slice(0, 200)}`);
      return JSON.parse(r.text);
    },
    close: () => c.close(),
  };
}
