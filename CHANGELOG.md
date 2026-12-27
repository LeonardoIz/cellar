# Changelog

Versions follow [Semantic Versioning](https://semver.org). Before 1.0, a minor version may change the API or the MCP operations.

## 0.4.2 - 2026-12-27

Fixed:

- The status of an entry and its button share one line, and radio buttons and checkboxes line up with their labels.
- The revision history of a global entry no longer shows bullets, and lists inside panels no longer end in a double line.
- More even spacing around **Revision history**, **Cited by**, the version in **Settings**, and quotes and alerts in Markdown.
- Canvas: on a phone, the toolbar takes two rows instead of three and the note being edited no longer covers the inspector. On a desktop, all the colors fit in one row.

This version does not change the database.

## 0.4.1 - 2026-12-26

Fixed:

- Repeating `artifacts.write` with the same `idempotency_key`, or an upload to the same link, no longer undoes later changes to the artifact's page. Before, a page made private could become unlisted again. The same key with a different page is now a conflict.
- Changing only the title or description of a page over MCP no longer makes it unlisted again if it was made private at the same moment.
- Sections and skill pages are found after a code block that contains other fences, and after a line that starts with inline code. Existing citations stay valid, and semantic search needs no new index.
- `cellar import` says how many artifacts it brought back from the trash, instead of reporting the project as unchanged.
- **Download ZIP**: file names fit in 255 bytes and avoid the names Windows reserves, empty canvas notes are valid JSON Canvas, and a historical entry says which one replaces it, in `replaced_by`.
- Canvas: a tall image keeps its shape inside 320x240, the card of a handoff says Handoff, and the names of exported files keep accented letters without the accent.
- In the API, `Content-Type` must be `application/json`, in any case and with any parameters, instead of anything that starts that way. A body over the limit is always `413`. OAuth registration refuses anything after the JSON object.
- Over MCP, the instructions stay within 2 KiB with any alphabet, and the descriptions of `search`, `execute` and `trash.restore` say what they accept.

Removed:

- Addresses from before 0.1 that start with `#/`, and `/settings/projects`. `/map` still leads to Home.

This version does not change the database. If you go back to 0.4.0, repeating an artifact write made with 0.4.1 is a conflict, and a bundle that cites a section only 0.4.1 finds cannot be imported.

## 0.4.0 - 2026-12-23

- Documents, canvases, notes, findings and decisions can be marked as historical, optionally naming the entry that replaces them. Agents no longer receive them as context, and they stay searchable and flagged. Over MCP, `memory.update` and `documents.update` accept `historical` and `replaced_by`; in the API, they are the fields `status` and `replaced_by`.
- A bundle of a project with historical entries cannot be imported by 0.3.0 or earlier.
- An entry can cite artifacts of its project, each pinned to a revision, and an artifact lists what cites it. Over MCP and in the API it is `artifacts`; in the API a new revision without it cites none. A bundle of a project that cites artifacts cannot be imported by 0.3.0 or earlier.
- **Outdated citations**, in a project, lists the references to older revisions and pins the current one. Over MCP it is `citations.outdated`, and in the API `GET …/citations/outdated`.
- **Restore this revision**, on an earlier revision of an entry or a global entry, saves it again as a new one. Over MCP it is `objects.restore_revision` and `global.restore_revision`, and in the API `POST …/objects/{object}/restore` and `POST …/global/entries/{entry}/restore-revision`.
- Search in every project and Global at once: as you type in **Search and commands** and with **Search in every project** on a project's results. Over MCP, `search` without `project`; in the API, `GET /api/v1/search`. It is full-text only.
- **Settings**, **Account** shows when each connection was last used, counted from this version on. In the API it is `last_used_at` in `GET /api/v1/clients`.
- **Settings** shows the installed version, with a link to its release notes.

This version changes the database, and 0.3.0 refuses to open it afterwards.

## 0.3.0 - 2026-12-23

- Entries and canvas cards can cite entries of other projects. In a note, write `[[slug:Title]]`. References name the project, over MCP and in the API too, with `project_id`, `project` and `project_slug`.
- **Cited by** lists the entries that cite one, from every project. Over MCP it is `citations.list`, and in the API `GET …/objects/{object}/citations`.
- A bundle of a project that cites others does not include what it cites. After an import, those citations keep the title and the name of the project. 0.2.0 cannot import such a bundle.
- Deleting for good a project that others cite keeps its name and the titles they cite.
- A canvas with an image whose artifact was deleted can be edited again. Before, every change failed until the image was removed.
- A project with such a canvas can be imported from its bundle. Before, the export worked but `verify-bundle` and `import` refused the result. Bundles already exported work too.
- Before an update changes the database, Cellar keeps a copy of it for 30 days in `/data/cellar-before-upgrade.db`, and does not start if it cannot.
- `restore` accepts backups made by earlier versions.
- Handoffs can be marked as done, and reopened. Agents no longer receive finished ones as context. Over MCP, `memory.update` accepts `closed`; in the API, a handoff has the field `status`.
- A search that finds nothing with every word returns what has some of them, and says so with `partial`.
- Activity loads in pages. **In the API, the two histories of a project now return 100 revisions** unless `limit` says otherwise, and continue with `next_before`.
- **Over MCP, `objects.list` and `canvases.list` now return 50 entries** unless `limit` says otherwise, and continue with `next_after`. The list of objects in the API stays complete, and accepts `limit` and `after`.

This version changes the database, and 0.2.0 refuses to open it afterwards. 0.2.0 also refuses to import a bundle with a handoff that is marked as done.

## 0.2.0 - 2026-12-23

- Canvas: write directly on an element, copy, cut, paste and duplicate, select an area, align and distribute, and snap to neighbours while dragging.
- Canvas: paste, drop or upload images, which become artifacts after you agree. A placed image keeps its proportions.
- Canvas: bring to front and send to back, and connectors with fixed sides and an arrowhead at either end. In the API and over MCP, a change accepts `front`, and an arrow accepts `from_side`, `to_side`, `from_end` and `to_end`.
- The wheel zooms the map on Home without holding Ctrl.

0.1.0 refuses to edit or import a canvas whose arrows use the new attributes, so keep a backup from before the upgrade if you may go back.

## 0.1.0 - 2026-12-23

First public release.

- Projects with Markdown notes, canvases, decisions, findings, handoffs, skills and versioned files, and a Global space for everything else.
- Immutable revisions with author, comparison, undo and references pinned to a revision.
- An MCP server with six tools: context within a token budget, search, reading, and a catalog of operations on demand.
- A REST API with an OpenAPI 3.1 contract.
- Sign-in with OpenID Connect, a password or a token, and OAuth for MCP clients, with three levels of access.
- Local full-text search, and optional semantic search with Gemini or an OpenAI-compatible service.
- Artifact pages and temporary links on a separate, sandboxed hostname.
- A 30-day trash, consistent backups, project bundles and a ZIP download.
