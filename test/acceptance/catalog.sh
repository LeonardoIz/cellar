#!/usr/bin/env bash
# Catalog-size trial: the Python and TypeScript MCP SDK clients against the Go MCP handler
# with the content operations alone and with 500 registered operations, over loopback HTTP and a temporary SQLite store.
# Opt-in: needs Go, Node 22+ and uv. Prints one "measure" JSON line per client and catalog size.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
cache=${CELLAR_ACCEPTANCE_CACHE:-$here/.cache}
mkdir -p "$cache"
(cd "$here" && npm ci --no-audit --no-fund --silent)
[ -x "$cache/venv/bin/python" ] || uv venv -q --python 3.13 "$cache/venv"
VIRTUAL_ENV="$cache/venv" uv pip install -q -r "$here/requirements.txt"

echo "go $(go env GOVERSION), node $(node --version), MCP TypeScript SDK $(node -p 'require("'"$here"'/node_modules/@modelcontextprotocol/sdk/package.json").version'), python MCP SDK $("$cache/venv/bin/python" -c 'import importlib.metadata as m; print(m.version("mcp"))'), commit $(git -C "$here" rev-parse --short HEAD)$(git -C "$here" diff --quiet HEAD -- ../.. || echo '+dirty')"
cd "$here/../.."
CELLAR_SDK_TRIAL=1 CELLAR_ACCEPTANCE_CACHE="$cache" go test -count=1 -v -run '^TestSDKCatalogTrial$' ./internal/mcpserver/ |
  sed -n 's/^.*measure //p; /^\(--- \|FAIL\|ok \|PASS\)/p; /sdk_trial_test.go/p'
exit "${PIPESTATUS[0]}"
