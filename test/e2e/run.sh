#!/usr/bin/env bash
# End-to-end trials. `run.sh` runs the owner workspace, `run.sh oidc`
# the OIDC sign-in against a synthetic loopback provider, `run.sh artifacts` the
# artifact delivery on a second loopback host with an OIDC owner browser and an MCP client, `run.sh semantic` the
# optional semantic search against synthetic loopback Gemini and OpenAI-compatible providers with fake keys,
# inside a private network namespace when unprivileged ones are available (util-linux unshare). Opt-in: needs Go, Node 22.12+
# and Playwright's Chromium headless shell revision 1255 in ~/.cache/ms-playwright (or PLAYWRIGHT_BROWSERS_PATH).
# Fetches and builds everything first; the scenarios themselves only talk to loopback hosts (127.0.0.1-5).
set -euo pipefail
case "${1:-}" in "") scenario=scenario.mjs ;; oidc) scenario=oidc.mjs ;; artifacts) scenario=artifacts.mjs ;; semantic) scenario=semantic.mjs ;; *) echo "usage: $0 [oidc|artifacts|semantic]" >&2; exit 2 ;; esac
here=$(cd "$(dirname "$0")" && pwd)
root=$(cd "$here/../.." && pwd)

(cd "$here" && npm ci --no-audit --no-fund --silent)
(cd "$root/web" && npm ci --no-audit --no-fund --silent && npm run -s build >/dev/null) # writes internal/webui/build/dist (ignored)

# Binary, data and the owner token's only file-free home (process memory) live in a throwaway directory.
work=$(mktemp -d "${TMPDIR:-/tmp}/cellar-e2e.XXXXXX")
trap 'rm -rf "$work"' EXIT
(cd "$root" && go build -o "$work/cellar" ./cmd/cellar)

echo "go $(go env GOVERSION), node $(node --version), commit $(git -C "$root" rev-parse --short HEAD)$(git -C "$root" diff --quiet HEAD -- . ':!test/e2e' ':!docs' || echo '+dirty')"
# Only loopback exists inside the namespace: the scenario, the server, the providers and Chromium cannot reach anything else.
if [ "$scenario" = semantic.mjs ] && unshare --map-current-user --net --keep-caps ip link set lo up 2>/dev/null; then
  unshare --map-current-user --net --keep-caps sh -c 'ip link set lo up && CELLAR_E2E_NETNS=1 node "$1" "$2"' sh "$here/$scenario" "$work"
else
  node "$here/$scenario" "$work"
fi
