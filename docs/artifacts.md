# Artifacts

An artifact is a file with versions that belongs to a project. You or an agent upload it, every client can read its details, and nothing changes a revision once it is stored.

## The artifact listener

The application never serves the raw bytes of a file, because a hostile page could then act as you. A second listener does, on its own hostname and without access to the application's cookies. It is off by default. To enable it:

```sh
CELLAR_PUBLIC_URL=https://cellar.example.org
CELLAR_ARTIFACT_PUBLIC_URL=https://artifacts.example.org   # proxied to port 8081
```

The two hostnames must differ. A different port is not enough, because browsers share cookies between ports. To try it on one machine, use `http://cellar.localhost:8080` and `http://artifacts.localhost:8081`.

Without the listener you can still upload files and preview them in the web view, but not download them one by one or share them.

## Pages

Every artifact has a lasting address, `/d/` and 12 random characters, that always shows its current revision. **Open** and **Copy link** use it.

| Visibility | Opens for |
| --- | --- |
| **Private** (`private`, the default) | You, signed in with a password or SSO |
| **Anyone with the link** (`unlisted`) | Anyone who has the address. Nothing lists it, and search engines are asked not to index it |

An HTML page runs its scripts and can load anything over `https`, inside a sandbox: it cannot read other pages, cookies or storage, and `localStorage` fails. SVG and text are shown without scripts. PDF, images, audio and video open in the browser, and anything else downloads. Add `?download` to download any of them.

## Temporary links

A temporary link gives one exact revision for 5 minutes, as a download or as a plain text preview. Anyone who has it can use it. It stops working when it expires, when the server restarts or when the client that made it is revoked.

## Previews in the web view

Cellar decides the type from the content of the file, never from its name.

| Content | Preview |
| --- | --- |
| PNG, JPEG, GIF, WebP | Shown |
| MP3, WAV, Ogg, MP4, WebM | Played, never automatically |
| Markdown | Rendered like a note, or as source |
| HTML | Static structure without scripts, or source |
| Other text | Source |
| SVG, PDF, other files | Not previewed. Open the page or download it |

Previews are limited to 4 MiB.

## Attachments in notes

A note embeds the files of its own project with image syntax:

- `![alt](attachments/<sha256>/<filename>)` always shows that exact content. **Attach files** writes this form.
- `![alt](attachments/<filename>)` shows the current revision of the only artifact with that name.

## Publish from an agent

| Operation | Use |
| --- | --- |
| `artifacts.write` | Text of up to about 1 MiB, sent in the call |
| `artifacts.upload` | Any file. Returns a one-use link and a `curl` command, so the content does not pass through the model. Start within 10 minutes |
| `artifacts.page` | Read or change the visibility, title and description of the page |
| `artifacts.grant` | A temporary link to one revision |
| `artifacts.export` | Stores chosen revisions of entries as one JSON artifact and returns only its reference |

The largest revision is `CELLAR_ARTIFACT_MAX_BYTES`, 64 MiB by default.
