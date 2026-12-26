# REST API

The [OpenAPI 3.1 contract](openapi.json) describes every operation under `/api/v1`, with its parameters, bodies, responses and errors. The tests check that it lists exactly the routes the server has. This page covers what applies to all of them.

```sh
curl -sS https://cellar.example.org/api/v1/projects/harbor-survey/search?q=gauge \
  -H "Authorization: Bearer $TOKEN"
```

## Requests

- **Authentication.** `Authorization: Bearer <token>` with the owner's or a client's token. Access is read from the database on every request, so a change applies to the next one.
- **Bodies** are a single JSON object of at most 1 MiB with `Content-Type: application/json` (parameters such as `charset=utf-8` are allowed), with no unknown fields. Artifact uploads are the raw file.
- **`{project}`** accepts a slug or an ID.
- **Times** are RFC 3339 in UTC. IDs are UUIDv7.

## Objects and revisions

An entry of a project is an *object* of type `document`, `note`, `finding`, `decision`, `handoff` or `skill`. A `note` is private to the owner. Documents and notes have the format `markdown` or `canvas`, fixed when they are created. Global entries are separate, under `/api/v1/global`.

Every change adds an immutable revision, numbered from 1. Undoing and deleting also add one. `POST …/objects/{object}/restore` with `expected_revision` and `revision` saves an earlier revision again as a new one, with its title, body, fields and references as they were; for global entries it is `POST /api/v1/global/entries/{entry}/restore-revision`.

- **Conflicts.** An update sends `expected_revision`, the last revision it saw. If the object changed since, the answer is `409` with `error.current_revision`.
- **Handoffs.** `status` set to `done` in `fields` closes one, and context leaves it out. An update replaces every field, so send it again to keep a handoff closed.
- **Historical entries.** `status` set to `historical` in `fields` marks a superseded document, note, finding or decision, canvases included: context leaves it out, and listings, search and the overview flag it with `historical`. `replaced_by` may name the entry that replaces it; the reference to it is added if missing. Send both again to keep them. Canvas edits keep them by themselves.
- **Pages.** The history returns 100 revisions unless `limit` says otherwise. While older ones remain, the answer has `next_before`, to pass as `before`. A list of objects is complete unless you send `limit`, and then continues with `next_after` and `after`.
- **Retries.** With an `Idempotency-Key` header, repeating a write returns the first result. The same key with a different request is `409`.
- **References** pin a revision of another object and optionally a section, by its exact heading. At most 50. The object can be in another project: its `object_id` is enough to cite it, and the answer then adds `project_id`, `project` and `project_slug`. `GET …/objects/{object}/citations` lists the objects of every project that cite one. `GET /api/v1/projects/{project}/citations/outdated` lists the references of a project's current entries to revisions that are no longer current, except those of historical entries and finished handoffs. To fix one, save the citing entry with the newer revision.
- **Artifacts** of the same project are cited apart from references: `artifacts: [{"artifact_id", "revision"}]`, at most 50, where revision 0 or absent pins the current one. Like `references`, a new revision cites only what it lists. A read entry shows each with its `filename` as cited, `cited_revision`, `current_revision` and whether it is `outdated`, `removed` or `purged`. One in the trash or deleted for good stays cited as an earlier revision of the entry cites it, but cannot be newly cited. A canvas takes no `artifacts`: it shows them as images. `GET …/artifacts/{artifact}/citations` lists the objects that cite one, canvases that show it included.

## Search

Every word of a query must match, ignoring case and most accents, in the title or the body of current entries. `GET /api/v1/search` does the same across every project and Global at once. Punctuation has no special meaning. `search_modes` in the answer says whether [semantic search](semantic-search.md) took part; its matches may not contain the words.

## Errors

```json
{"error": {"code": "not_found", "message": "not found"}}
```

| Status | Code | Meaning |
| --- | --- | --- |
| 400 | `invalid_json`, `invalid` | Malformed body or invalid value |
| 401 | `unauthenticated` | Missing, unknown or revoked token |
| 403 | `forbidden` | The caller may not do this |
| 404 | `not_found` | It does not exist, or the caller may not see it |
| 409 | `conflict` | Stale revision, used slug or reused idempotency key |
| 413 | `too_large` | Over the size limit |
| 415 | `unsupported_media_type` | Wrong content type |
| 429 | `rate_limited` | Too many failed sign-ins |
| 500 | `internal` | Unexpected error |
| 503 | `unavailable` | The database does not answer, or too many open artifact links |

## Live updates

`GET /api/v1/live` is a WebSocket that tells the owner's web view what changed. It accepts only same-origin browser connections.

1. Within 5 seconds the page sends `{"type":"auth","token":"<owner token>"}`, or `{"type":"auth"}` to use its session cookie.
2. The server answers `{"type":"ready"}`.
3. After each write it sends a notice with identifiers only, such as `{"type":"change","kind":"objects","project_id":"…","object_id":"…","revision":3}`. `kind` is `projects`, `clients`, `objects`, `artifacts` or `global`.

Notices are not stored. A page that reconnects reloads what it shows. The stream closes with `4401` when the token or session ends, `4403` for a client token and `1013` when there are too many streams or the page falls behind.
