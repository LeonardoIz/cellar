# MCP

Cellar serves the Model Context Protocol over Streamable HTTP at `/mcp`. It uses the same services and access checks as the web view and the REST API.

## Connect

Most clients only need the address and [sign in through the browser](sign-in.md#mcp-clients):

```sh
claude mcp add --transport http cellar https://cellar.example.org/mcp && claude mcp login cellar
codex mcp add cellar --url https://cellar.example.org/mcp
```

For the rest, create a [client token](sign-in.md#client-tokens) and send it as a header:

```ts
import { Client } from "@modelcontextprotocol/sdk/client/index.js";
import { StreamableHTTPClientTransport } from "@modelcontextprotocol/sdk/client/streamableHttp.js";

const transport = new StreamableHTTPClientTransport(new URL("https://cellar.example.org/mcp"), {
  requestInit: { headers: { Authorization: `Bearer ${token}` } },
});
const client = new Client({ name: "my-agent", version: "1.0.0" });
await client.connect(transport);
const result = await client.callTool({ name: "context", arguments: { project: "harbor-survey" } });
```

The server is stateless. It checks the token on every request, so a revoked client fails at its next call. A request holds at most 1 MiB.

## Tools

The client sees six tools, however many operations Cellar has, so the catalog costs few tokens.

| Tool | Arguments (required in bold) | Use |
| --- | --- | --- |
| `context` | **`project`**, `task`, `max_tokens` (1 to 32,000, default 2,000) | Resume work: handoffs, decisions, findings and documents within a budget |
| `search` | **`query`**, `project`, `limit` (1 to 50, default 10) | Find current entries |
| `read` | **`project`**, **`object_id`**, `revision`, `section` | Read an entry, one of its revisions or one section |
| `discover` | `query` | Find operations by what they do |
| `describe` | **`name`** | The schemas, permissions and limits of an operation |
| `execute` | **`name`**, `arguments` | Run an operation |

`project` accepts a slug or an ID.

Without `project`, `search` covers every project and, if the client's access includes it, [global memory](#global-memory). A result names its project with `project_id`, `project` and `project_slug`, or has `global: true`, its kind as `type`, and an `object_id` that `global.read` takes. This search is full-text only: nothing is sent to an embedding provider.

### Context

`context` returns compact JSON of at most `max_tokens` tokens, counted with `cl100k_base`. Open handoffs come first, then decisions, findings and documents. Matches for `task` lead each group. Each reference gives the cited and the current revision, so an agent can tell when the evidence has changed. One to another project names it with `project_id` and `project_slug`, to read the entry there: its text is not in this context. What does not fit is named in `more`, to read or search later. Private notes are never included.

## Operations

`describe` is the reference for the arguments. Operations marked `full` need that [access](guide.md#connections-and-access).

| Operations | Use |
| --- | --- |
| `projects.list` | List projects |
| `projects.create`, `projects.update`, `projects.delete` | Manage projects (`full`) |
| `objects.list` | List the entries of a project, 50 per page unless `limit` says otherwise |
| `citations.list` | List the entries that cite an entry, of every project, or an artifact (`artifact_id`) |
| `citations.outdated` | List a project's references to older revisions. Fix one with `references` in `memory.update` or `documents.update`, or for a canvas, its card in `canvases.apply`; `section_missing` says that the cited section is gone |
| `objects.delete` | Move an entry to the trash (`full`) |
| `objects.restore_revision` | Save an earlier revision of an entry again as a new one. Not `trash.restore`, which brings back what was deleted |
| `findings.record`, `decisions.record`, `handoffs.record` | Record memory with pinned references, to entries of any project, and cited `artifacts` of its own |
| `memory.update` | Revise a finding, decision or handoff, close a handoff with `closed`, or mark the others `historical` |
| `documents.create`, `documents.update` | Write shared Markdown documents, with references and cited `artifacts` |
| `canvases.list`, `canvases.read`, `canvases.create`, `canvases.apply` | Read and edit shared canvases by element |
| `artifacts.list`, `artifacts.get` | Read the details of artifacts |
| `artifacts.write`, `artifacts.upload`, `artifacts.export`, `artifacts.page`, `artifacts.grant` | [Publish and share files](artifacts.md#publish-from-an-agent) |
| `artifacts.delete` | Move an artifact to the trash (`full`) |
| `skills.list`, `skills.read`, `skills.record`, `skills.update` | Use and write [skills](#skills). Writing Global ones needs `full` |
| `global.list`, `global.read` | Read Global (`full` or `read`) |
| `global.record`, `global.update`, `global.remove`, `global.restore`, `global.restore_revision`, `global.revisions` | Manage Global (`full`) |
| `revisions.list` | The history of an entry |
| `revisions.undo` | Undo the last revision of an entry (`full`) |
| `trash.list`, `trash.restore` | See and restore what was deleted (`full`) |
| `log.list`, `log.revert` | See and revert renames, page changes and deletions (`full`) |

Clients cannot see or create private notes, manage connections, change semantic search or delete for good.

An example, recording a decision that cites one section of a report:

```json
{"name": "execute", "arguments": {"name": "decisions.record", "arguments": {
  "project": "harbor-survey",
  "title": "Replace gauge G-7 before March",
  "body": "It drifts 4 mm per month.",
  "references": [{"object_id": "<report id>", "revision": 1, "section": "Findings"}],
  "idempotency_key": "decision-g7"}}}
```

### Safe writes

- Updates need `expected_revision`, the revision the agent last read. If the entry changed since, the call fails with `conflict:` and names the current revision.
- With an `idempotency_key`, repeating a call returns the first result and writes nothing new. Use it for retries when the operation's input schema includes it. Repeating `artifacts.write` or an upload does not change the page again: the answer has the page as it is now.

## Skills

A skill is a set of instructions for one kind of task, in **Global** for any project or in one project. On connecting, a client receives the names and descriptions of the Global skills it can read, and `context` names those of the project. An agent opens one with `skills.read` when the task matches.

A level 1 heading after the start of the body opens a reference page. `skills.read` returns the instructions and the names of the pages, and a page only when asked for it. Cellar serves the text and never runs it.

## Errors

A failed call returns `isError: true` and a text that starts with a stable code:

| Code | Meaning |
| --- | --- |
| `invalid:` | Wrong arguments or values |
| `not_found:` | It does not exist, or the client may not see it |
| `forbidden:` | The access of the client does not allow it |
| `conflict:` | The entry changed, or the idempotency key was used for something else |
| `too_large:` | The result or the file is over its limit. For a write, the message says whether it took effect |
| `timeout:` | It took too long. A write may have taken effect: retry with the same `idempotency_key` if supplied |
| `unavailable:` | Too many open links. Retry later |
| `internal:` | Unexpected. The server log has the details |
