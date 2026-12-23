# Architecture

One Go process serves the web view, REST, MCP and live updates, and embeds the built frontend. SQLite and a directory of files hold everything. There are no other services.

```mermaid
flowchart LR
  Owner([Owner's browser]) --> App
  Agent([MCP and REST clients]) --> App
  Visitor([Anyone with a link]) --> Files
  subgraph Cellar
    App["Application :8080<br>web view, REST, MCP"] --> Core
    Files["Artifact listener :8081"] --> Core
    Core[Core services and access rules] --> DB[(SQLite)]
    Core --> Blobs[(Artifact files)]
    Indexer --> Core
  end
  Indexer -. only when enabled .-> Provider([Embedding provider])
```

## Principles

- **One owner, many agents.** Each client has its own identity and level of access, which the owner can revoke. Every revision records its author.
- **One set of rules.** REST, MCP and the web view call the same services in `internal/core`, which check access on every request. Nothing is cached between requests.
- **History instead of overwriting.** Revisions are immutable. References pin a revision, so evidence stays readable after its source changes.
- **Works alone.** Search and context need no network, model or key. A failing provider never blocks local work.
- **Text is data.** What agents write is shown as restricted Markdown and never becomes executable HTML in the application.

## Storage

The database runs in WAL mode with one serialized writer and a pool of readers. A change, its references, its search index and its idempotency key are committed together. Migrations run at startup, and an older build refuses a newer database.

Artifact bytes are stored once per SHA-256 under `blobs/`. An upload is synced and published under its hash before the database refers to it, so a recorded revision always has its bytes. An hourly task removes files that no revision uses and that are more than 24 hours old. A file lock keeps it apart from uploads and backups. It needs a local file system: network file systems are not supported.

## Isolation of artifacts

Files from agents are untrusted. The application never serves their raw bytes; the listener on port 8081 does, on another hostname, with no API and no application session. HTML pages run in a sandbox with an opaque origin. The web view previews files from a bounded copy and checks the type from their content.

## A small catalog for agents

MCP exposes six tools. Everything else is an operation in a registry, with a schema, permissions, a timeout and a limit on its output, found with `discover` and run with `execute`. The initial catalog stays the same size as operations are added. `test/acceptance/catalog.sh` measures it.

## Code layout

| Path | Responsibility |
| --- | --- |
| `cmd/cellar` | Commands, configuration and both listeners |
| `internal/core` | Services and access rules: objects, canvases, artifacts, Global, trash, search and context |
| `internal/store` | SQLite connections and migrations |
| `internal/blobs` | Artifact files by content hash |
| `internal/httpapi`, `internal/live` | REST and the stream of live updates |
| `internal/mcpserver`, `internal/registry` | MCP tools and the registry of operations |
| `internal/documents`, `internal/artifactops`, `internal/revisions` | Modules of operations |
| `internal/delivery` | The artifact listener |
| `internal/webauth`, `internal/oauthserver` | Owner sign-in, and OAuth for MCP clients |
| `internal/embeddings`, `internal/semantic` | Embedding providers and the indexer |
| `internal/backup`, `internal/bundle`, `internal/download` | Backups, project bundles and the ZIP download |
| `internal/webui`, `web` | The embedded web view and its source, in React and TypeScript |

## Not included

Several users, simultaneous editing with presence, plugins from third parties, and running agents or skills.
