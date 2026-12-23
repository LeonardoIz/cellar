# Semantic search

Search works without AI: SQLite full-text search runs inside Cellar and needs no key or network. Semantic search is optional and adds matches by meaning. While it is on, text goes to the provider you choose.

## Turn it on

1. In **Settings**, **Search**, choose **Add provider**. Gemini needs only a key. Any service with an OpenAI-compatible `/embeddings` route also works, including local ones.
2. **Save and test** sends a fixed sample, never your content.
3. **Activate** starts indexing every project in the background.

| Field | Notes |
| --- | --- |
| Address | For an OpenAI-compatible service, the base address including any version, such as `http://embeddings:8000/v1`. Plain `http` is accepted only for local and private addresses |
| Model | Gemini default: `gemini-embedding-2` |
| Dimensions | The exact length of the vectors. Gemini default: 3072 |
| Ask the provider for this length | Only for models that can shorten their output |

Inside the container, `localhost` is the container itself. Put a local service on the same Docker network and use its service name.

## What is sent

- **Entries.** The current text of shared documents, findings, decisions, handoffs and project skills. Earlier revisions, deleted entries, Global and private notes are never sent.
- **Queries.** Every search of a project and every context task, yours and your agents'. A search across every project and Global is full-text only and sends nothing. A search for a private note also sends its words.

What the provider does with the text depends on its own terms.

**The key** is stored in the database as you typed it, because Cellar has to send it. Anyone who can read the data volume or a backup can read it. No page, API response or log shows it. Revoke it at the provider when you stop using it.

## When the provider fails

If the provider returns an error or takes more than 1.5 seconds, search returns the local results and says so. Indexing retries with increasing waits and continues where it stopped after a restart.

## Change or turn off

Test another provider and choose **Switch to**. Everything is indexed again and the previous provider receives nothing more. The active provider only accepts a new key: to change anything else, switch or disable first. **Disable semantic search** stops all requests. Vectors already computed stay in the database for reuse.

## Troubleshooting

| Symptom | What to do |
| --- | --- |
| `rate_limited` | Wait, or raise the quota at the provider |
| `transient`, `provider_failed` | Check that the container can reach the address |
| `permanent` | Check the key, model and address |
| `invalid_response` | Set the dimensions to the length the model returns |
| `409` when activating | Test the provider again |
| `unavailable` | The active provider could not be loaded, for example after an update. Test and activate it again |
| Only local results | Indexing may not have finished, or the provider is slow. The card in **Settings**, **Search** shows the last error |
