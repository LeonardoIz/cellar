#!/usr/bin/env bash
# Two-client acceptance trial. Opt-in: needs Docker, Node 22+ and uv.
# Fetches every test dependency first, then runs the trial against containers on internal Docker networks.
# Usage: run.sh            the handoff trial, with a plain container restart
#        run.sh recovery   the recovery trial: hot backup, restore into an empty volume, export and imports
set -euo pipefail
case ${1:-restart} in
  restart | recovery) export CELLAR_TRIAL_MODE=${1:-restart} ;;
  *) echo "usage: $0 [recovery]" >&2; exit 2 ;;
esac
here=$(cd "$(dirname "$0")" && pwd)
cache=${CELLAR_ACCEPTANCE_CACHE:-$here/.cache}
mkdir -p "$cache"

# Prefetch: Node packages, Python packages and the cl100k_base vocabulary.
(cd "$here" && npm ci --no-audit --no-fund --silent)
[ -x "$cache/venv/bin/python" ] || uv venv -q --python 3.13 "$cache/venv"
VIRTUAL_ENV="$cache/venv" uv pip install -q -r "$here/requirements.txt"
export TIKTOKEN_CACHE_DIR="$cache/tiktoken"
"$cache/venv/bin/python" -c 'import tiktoken; tiktoken.get_encoding("cl100k_base")'

# A tag unique to this run, never one from the environment: only the image this run built is removed, without force.
export CELLAR_IMAGE="cellar-acceptance:run-$(date -u +%Y%m%d%H%M%S)-$$-$RANDOM"
built=
# Everything the trial creates carries this run's label; remove what an interrupted trial left, then the image.
sweep() {
  set +e
  local f=label=cellar.acceptance.run=$CELLAR_IMAGE
  docker ps -aq --filter "$f" | xargs -r docker rm -f >/dev/null
  docker volume ls -q --filter "$f" | xargs -r docker volume rm >/dev/null
  docker network ls -q --filter "$f" | xargs -r docker network rm >/dev/null
  [ -z "$built" ] || docker image rm "$CELLAR_IMAGE" >/dev/null || echo "left image $CELLAR_IMAGE" >&2
}
trap sweep EXIT
# CELLAR_ACCEPTANCE_IMAGE tests an image built elsewhere (CI): it only gets this run's tag, which sweep removes again.
if [ -n "${CELLAR_ACCEPTANCE_IMAGE:-}" ]; then
  docker tag "$CELLAR_ACCEPTANCE_IMAGE" "$CELLAR_IMAGE"
else
  docker build -q -t "$CELLAR_IMAGE" "$here/../.." >/dev/null
fi
built=1

# The trial itself needs no download: the container has no route out, and the clients use the prefetched files.
echo "node $(node --version), MCP TypeScript SDK $(node -p 'require("'"$here"'/node_modules/@modelcontextprotocol/sdk/package.json").version'), jsdom $(node -p 'require("'"$here"'/node_modules/jsdom/package.json").version')"
"$cache/venv/bin/python" -c 'import sys, importlib.metadata as m; print("python", sys.version.split()[0] + ",", ", ".join(f"{p} {m.version(p)}" for p in ("mcp", "httpx2", "tiktoken")))'
echo "mode $CELLAR_TRIAL_MODE, image $(docker image inspect -f '{{.Id}}' "$CELLAR_IMAGE" | cut -c8-19), commit $(git -C "$here" rev-parse --short HEAD)$(git -C "$here" diff --quiet HEAD -- ../.. || echo '+dirty')"
"$cache/venv/bin/python" -I "$here/trial.py"
