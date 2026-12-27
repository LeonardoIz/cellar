<div align="center">
  <img src="web/public/favicon.svg" width="72" height="72" alt="">
  <h1>Cellar</h1>
  <p><strong>Shared memory for you and your AI agents, on your own server.</strong></p>
  <p>
    <a href="https://github.com/LeonardoIz/cellar/actions/workflows/image.yml"><img src="https://github.com/LeonardoIz/cellar/actions/workflows/image.yml/badge.svg?branch=main" alt="Build status"></a>
    <a href="https://github.com/LeonardoIz/cellar/releases"><img src="https://img.shields.io/github/v/release/LeonardoIz/cellar" alt="Latest release"></a>
    <a href="LICENSE"><img src="https://img.shields.io/badge/licence-Apache--2.0-blue" alt="Apache 2.0 licence"></a>
  </p>
</div>

Start a task in one agent and continue it in another. Cellar keeps the decisions, findings, documents and files of your projects, and gives each agent what it needs to resume, within the number of tokens you choose.

Read [why I built it and how it works](https://me.l7i3.dev/posts/cellar/).

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/home-dark.png">
  <img src="docs/images/home-light.png" alt="Home, with the list of spaces beside a map of their entries">
</picture>

## Features

- **Context for agents.** Any MCP client, such as Claude Code or Codex, receives the open handoffs, decisions and evidence of a project in one call.
- **Evidence that lasts.** Every change is a revision with its author. References pin the exact revision they cite and say when it has changed.
- **A workspace for you.** Markdown notes, visual canvases, files and history in one web view. Your private notes stay out of reach of every agent.
- **Files and pages.** Agents publish reports, images and HTML pages. You decide which ones open with a link.
- **Skills.** Keep instructions for recurring tasks in one place, and every agent finds them.
- **Search without AI.** Full-text search runs locally. Semantic search with Gemini or an OpenAI-compatible service is optional.
- **Easy to run.** One container and one volume, with a password, SSO or a token.

## Quick start

You need Docker on `linux/amd64`. Choose your own password:

```sh
docker run -d --name cellar -p 127.0.0.1:8080:8080 -v cellar-data:/data \
  -e CELLAR_PUBLIC_URL=http://localhost:8080 \
  -e CELLAR_USERNAME=me -e CELLAR_PASSWORD='choose-a-password' \
  ghcr.io/leonardoiz/cellar:0.4.2
```

Open <http://localhost:8080>, sign in and create a project. Then connect an agent, which opens the browser for you to approve it:

```sh
claude mcp add --transport http cellar http://localhost:8080/mcp && claude mcp login cellar
```

Ask it to record a decision in your project, and ask another agent to continue from there.

To run it on a server, with HTTPS and SSO, see [Install and configure](docs/install.md).

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/document-dark.png">
  <img src="docs/images/document-light.png" alt="A document with an alert, a table and its outline">
</picture>

## Documentation

| | |
| --- | --- |
| [Install and configure](docs/install.md) | Compose, reverse proxy, settings and updates |
| [Sign in](docs/sign-in.md) | Password, SSO and connecting agents |
| [Use the web view](docs/guide.md) | Projects, writing, access and the trash |
| [Artifacts](docs/artifacts.md) | Files, pages and links |
| [Semantic search](docs/semantic-search.md) | Providers and what they receive |
| [Back up and move data](docs/backup.md) | Backups, restoring and bundles |
| [MCP](docs/mcp.md) | Tools and operations for agents |
| [REST API](docs/api.md) | Conventions and the [OpenAPI contract](docs/openapi.json) |
| [Architecture](docs/architecture.md) | How it works inside |
| [Development](docs/development.md) | Building, testing and releasing |

## Status

Cellar is young. It is made for one owner, and the API may change before 1.0. Make a [backup](docs/backup.md) before each update and read the [changelog](CHANGELOG.md).

## Licence

[Apache License 2.0](LICENSE). The licences of the software it includes are in [THIRD_PARTY_NOTICES.txt](THIRD_PARTY_NOTICES.txt). To report a vulnerability, see [SECURITY.md](SECURITY.md); to help, [CONTRIBUTING.md](CONTRIBUTING.md).
