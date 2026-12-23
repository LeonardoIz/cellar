# Development

You need Go and Node at the versions in [`go.mod`](../go.mod) and the [Dockerfile](../Dockerfile). Docker is needed only for the image.

```sh
(cd web && npm ci && npm run build)          # embeds the web view in the binary
go run ./cmd/cellar bootstrap -data ./data   # prints the owner token
go run ./cmd/cellar serve -data ./data       # http://127.0.0.1:8080
```

Go builds and tests also work without the first step; the server then shows a notice instead of the web view.

For the frontend, run `npm run dev` in `web/` beside the server. It reloads on changes and forwards the API to port 8080.

## Tests

```sh
go vet ./... && go test -race ./...
(cd web && npm test && npm run typecheck)
```

These trials start a real server with synthetic data. They need more tools, listed at the top of each script:

| Command | Covers |
| --- | --- |
| `test/e2e/run.sh` | The web view in Chromium, with an MCP client |
| `test/e2e/run.sh oidc` | SSO against a local provider |
| `test/e2e/run.sh artifacts` | Artifact pages and links |
| `test/e2e/run.sh semantic` | Semantic search against simulated providers |
| `test/acceptance/run.sh` | Work handed over between the Python and TypeScript MCP SDKs, in Docker |
| `test/acceptance/run.sh recovery` | The same, with a backup, a restore and bundles |
| `test/acceptance/catalog.sh` | The size of the MCP catalog with 500 operations |

CI runs the Go and web tests and the recovery trial on every push and pull request.

`node test/e2e/screenshots.mjs` renews the images of the README.

## Dependencies

After changing one, run `node scripts/notices.mjs` to update `THIRD_PARTY_NOTICES.txt`, which ships in the image.

## Release

1. Set `Version` in `internal/mcpserver/mcpserver.go` and describe the changes in [`CHANGELOG.md`](../CHANGELOG.md).
2. Merge to `main` and wait for CI.
3. Tag that commit and push the tag: `git tag v0.1.0 && git push origin v0.1.0`.
4. Create the GitHub release from the changelog.

The [workflow](../.github/workflows/image.yml) repeats every check on a tag, publishes `ghcr.io/leonardoiz/cellar:<version>` and verifies what the registry serves. A published version is never replaced. Stable releases also move `latest`; pre-releases such as `v0.2.0-rc.1` do not.

[`.github/image.sh`](../.github/image.sh) holds the steps, which also run locally:

```sh
.github/image.sh build amd64 "$(.github/image.sh version)" /tmp/cellar.tar
CELLAR_ACCEPTANCE_IMAGE=cellar-ci:amd64 test/acceptance/run.sh recovery
```
