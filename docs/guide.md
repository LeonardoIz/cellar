# Use the web view

## Find your way

- **Home** lists your spaces, which are **Global** and every project, with the latest open handoffs to resume and what changed last. The map draws your items and the references between them. Turn it off in **Settings**, **Account**.
- **Global** holds instructions, decisions, findings and skills for any task, outside every project.
- **Artifacts** lists the files of every project.
- **Search and commands** opens with **Ctrl** or **Cmd** + **K**, or `/`. It finds entries, moves between pages and creates new ones. As you type it also looks inside the text of every project and Global. On a project's results, **Search in every project** widens the same search.

A project has four sections:

| Section | Holds |
| --- | --- |
| **Documents** | Notes in Markdown and visual canvases, private or shared |
| **Memory** | Handoffs, decisions, findings and skills, and a preview of what an agent receives |
| **Artifacts** | Files with versions, previews and links |
| **Activity** | Every change in the project, with its author |

## Private and shared

Notes and canvases are **Private** by default. Only you can see them, and no agent can, whatever its access. **Shared** ones, and everything in **Memory** and **Artifacts**, are readable by every connected client. You choose when you create an entry.

## Write

Notes are GitHub-flavoured Markdown, with tables, task lists, alerts, footnotes, highlighted code, math and Mermaid diagrams. HTML in a note is shown as text, except `<kbd>`, `<mark>` and `<details>`. Images are never loaded from other sites.

- Type `[[` to link another entry of the project, as in `[[Title]]`. The link pins the current revision of that entry as a reference. For an entry of another project, write its slug first: `[[harbor-survey:Title]]`.
- **Attach files**, paste or drop to add images, audio or video. They become [artifacts](artifacts.md) that every client can read, also when the note is private, so Cellar asks first.
- A reference pins one revision of an entry, and optionally one section. When the entry changes later, the reference says that it is outdated and shows both versions. It can point at any project of the same Cellar. Only private notes can cite private notes.
- An entry can also cite artifacts of its project, such as the data behind a finding. Under **References**, choose **Artifact** and pin one revision. The entry says when a newer one exists, and still shows the filename after the artifact is deleted. The artifact lists what cites it under **Cited by**. A canvas shows artifacts as images instead.
- **Cited by**, under an entry, lists the entries of every project that cite it now.
- **Outdated citations**, in a project, lists what cites an older revision. **Cite r…** saves the citing entry with that one reference moved to the current revision. Historical entries and finished handoffs are not listed.

Drafts live only in the open page. Leaving one asks first.

**Revisions and conflicts.** Every save adds a revision. If someone else saved first, Cellar shows their version beside your draft and you choose which to keep. **Revision history** compares revisions and undoes the last one. On an earlier revision, **Restore this revision** saves it again as a new one, in projects and in Global.

**Superseded entries.** Choose **Mark as historical** on a document, canvas, note, finding or decision that no longer holds, and optionally say which entry replaces it. Agents stop receiving it as context, but it stays searchable and shows that it is historical. **Mark as current** brings it back.

**Handoffs** say where a piece of work stands and what comes next. Choose **Mark as done** when it is finished: agents then stop receiving it as context, but it stays searchable, and **Reopen** brings it back.

**Canvases** hold text, sticky notes, shapes, groups, images, cards that cite an entry of any project and arrows. Double-click an element, or press Enter, to write on it. Copy, cut and paste also work between canvases, and Ctrl+D duplicates. Drag the background with Shift, or with **Select an area**, to select several elements and then align or distribute them. A dragged element snaps to its neighbours; hold Alt to move it freely. Bring elements to the front or send them to the back with `]` and `[`; groups stay below the rest and arrows between both. An arrow can start and end at a fixed side, with an arrowhead at either end. Paste or drop images to place them: they become artifacts too, so Cellar asks first. If an agent changes a canvas while you edit it, your changes are applied on top of its revision. Export a canvas as PNG, SVG or JSON.

## Connections and access

**Settings**, **Account** lists the connected agents. Each has one level of access for every project, including future ones. A change applies from its next request. Each also shows when it was last used, within a few minutes, counted from version 0.4.0 on.

| Access | Projects | Global |
| --- | --- | --- |
| **Read and write, with Global** (`full`) | Read, write, create, rename, delete and undo | Read, write, delete and restore |
| **Read and write, without Global** (`projects`) | Read and write | None |
| **Read only** (`read`) | Read | Read |

Private notes, connections, sign-in, semantic search settings and deleting for good always stay with the owner. Agents that can write can also open an artifact to anyone with its link. Give `read` to one that must not.

Revoking a client is permanent and stops it at its next request. What it wrote keeps its name.

## Delete and restore

**Delete…** moves a project, artifact or entry to **Settings**, **Trash** for 30 days, with its history. After that it is gone for good. If other entries cite it, they keep its title, and the name of its project if that is what was deleted. A canvas with an image of a deleted artifact shows it as unavailable. The slug of a project stays taken while the project is in the trash.

The trash is in the same database as everything else, so it does not replace a [backup](backup.md).

## Take your data out

**Settings**, **Data**, **Download ZIP** saves the current state of everything as files that open without Cellar: Markdown with YAML front matter, [JSON Canvas](https://jsoncanvas.org) and your artifacts. It includes private notes and leaves out earlier revisions and the trash. Historical entries keep `status` and, when set, `replaced_by` in the Markdown front matter or at the top level of the canvas. The replacement is a path from the ZIP root if included, otherwise its ID. Cellar cannot import it. To move a project, use a [bundle](backup.md#move-one-project).

## Stored in the browser

The theme and the choice of the map belong to your account. Favorites, folder labels and recent items stay in each browser and are never sent to Cellar.
