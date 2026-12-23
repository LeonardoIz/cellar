#!/usr/bin/env bash
# Builds, checks and assembles the Cellar image for .github/workflows/image.yml. Usage:
#   image.sh version                    the image version: X.Y.Z[-pre] from a vX.Y.Z[-pre] tag push, else 0.0.0-dev.g<commit>
#   image.sh build ARCH VERSION OUT     build linux/ARCH natively into the OCI archive OUT and, from the same build, cellar-ci:ARCH
#                                       (CELLAR_BUILD_CACHE=DIR reuses the layers kept there, or keeps them if it is empty)
#   image.sh crane DIR                  install the pinned crane release in DIR
#   image.sh index REPO VERSION TAR     push the archive by digest, tag its index REPO:VERSION and verify it (needs crane)
#   image.sh latest REPO VERSION       point REPO:latest at the published REPO:VERSION and verify it (needs crane)
# Never writes to a registry except in `index` and `latest`.
set -euo pipefail
cd "$(dirname "$0")/.."
die() { echo "image.sh: $*" >&2; exit 1; }
# Moby BuildKit v0.35.2, pinned so the builder that produces the release is fixed.
buildkit=moby/buildkit:v0.35.2@sha256:806a47f64ca083ba5729962932a9a5221cce2caf09948e20e671161835091f0c
platforms="linux/amd64" # every release index carries exactly this; arm64 is not a release target
revision=$(git rev-parse HEAD)

# The single manifest digest in an OCI archive from `build`, and that manifest's config digest.
manifest_of() { tar -xOf "$1" index.json | jq -er '.manifests | if length == 1 then .[0].digest else error("expected one manifest") end'; }
config_of() { tar -xOf "$1" "blobs/sha256/$(manifest_of "$1" | cut -d: -f2)" | jq -er .config.digest; }

# GHCR may answer MANIFEST_UNKNOWN for a tag it accepted a moment ago: read it for up to 30 seconds.
served() {
  local i
  for i in 1 2 3 4 5 6; do
    crane manifest "$1" 2>/dev/null && return
    sleep 5
  done
  crane manifest "$1"
}

case ${1:-} in
version)
  if [ "${GITHUB_EVENT_NAME:-}" = push ] && [ "${GITHUB_REF_TYPE:-}" = tag ]; then
    id='(0|[1-9][0-9]*|[0-9]*[A-Za-z-][0-9A-Za-z-]*)' # SemVer 2.0 pre-release identifier; build metadata is not a valid image tag
    [[ $GITHUB_REF_NAME =~ ^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-$id(\.$id)*)?$ ]] ||
      die "tag $GITHUB_REF_NAME is not vMAJOR.MINOR.PATCH[-PRERELEASE]"
    (( ${#GITHUB_REF_NAME} <= 129 )) || die "image tag exceeds 128 characters"
    version=${GITHUB_REF_NAME#v}
    # The server reports its own version over MCP; a release must not disagree with it.
    grep -qF "const Version = \"${version%%-*}\"" internal/mcpserver/mcpserver.go ||
      die "tag $GITHUB_REF_NAME does not match Version in internal/mcpserver/mcpserver.go"
    echo "$version"
  else
    echo "0.0.0-dev.g$(git rev-parse --short=12 HEAD)"
  fi
  ;;

build)
  [ $# -eq 4 ] || die "usage: build ARCH VERSION OUT"
  arch=$2 version=$3 out=$4
  [ "linux/$arch" = "$platforms" ] || die "only $platforms is supported"
  # Native only: RUN ct check and the trial must execute on the architecture they vouch for, never under emulation.
  [ "$(docker version -f '{{.Server.Arch}}')" = "$arch" ] || die "the Docker host is not $arch"
  builder=cellar-ci-$$
  docker buildx create --name "$builder" --driver docker-container --driver-opt "image=$buildkit" >/dev/null
  trap 'docker buildx rm -f "$builder" >/dev/null' EXIT
  source=${GITHUB_SERVER_URL:-https://github.com}/${GITHUB_REPOSITORY:-LeonardoIz/cellar}
  # No provenance or SBOM: the archive holds one plain manifest, pushed later byte for byte.
  # Every OCI label ct-base sets is overridden, so they describe this image and not its base.
  cache=()
  if [ -n "${CELLAR_BUILD_CACHE:-}" ]; then
    if [ -f "$CELLAR_BUILD_CACHE/index.json" ]; then cache=(--cache-from "type=local,src=$CELLAR_BUILD_CACHE")
    else cache=(--cache-to "type=local,dest=$CELLAR_BUILD_CACHE,mode=max"); fi
  fi
  docker buildx build --builder "$builder" "${cache[@]}" --platform "linux/$arch" --provenance=false --sbom=false \
    --label "org.opencontainers.image.title=cellar" \
    --label "org.opencontainers.image.description=Cellar: memory, notes, artifacts and tools shared by one owner's agents" \
    --label "org.opencontainers.image.source=$source" --label "org.opencontainers.image.url=$source" \
    --label "org.opencontainers.image.licenses=Apache-2.0" \
    --label "org.opencontainers.image.created=$(git log -1 --format=%cI HEAD)" \
    --label "org.opencontainers.image.version=$version" \
    --label "org.opencontainers.image.revision=$revision" \
    --output "type=oci,dest=$out" --output "type=docker,name=cellar-ci:$arch" .
  # The classic image store cannot `docker load` an OCI archive, so the same solve also exports a Docker
  # tarball for the local checks. Prove it is the archive's image: same platform, revision and layer diff IDs.
  manifest=$(manifest_of "$out") config=$(config_of "$out")
  want=$(tar -xOf "$out" "blobs/sha256/${config#sha256:}" |
    jq -c '[.os + "/" + .architecture, .config.Labels["org.opencontainers.image.revision"], .rootfs.diff_ids]')
  got=$(docker image inspect -f '{{json .}}' "cellar-ci:$arch" |
    jq -c '[.Os + "/" + .Architecture, .Config.Labels["org.opencontainers.image.revision"], .RootFS.Layers]')
  jq -e --arg p "linux/$arch" --arg r "$revision" '.[0] == $p and .[1] == $r and (.[2] | length > 0)' <<<"$want" >/dev/null ||
    die "archive is $want, expected linux/$arch at $revision"
  [ "$got" = "$want" ] || die "loaded cellar-ci:$arch is $got, but the archive is $want"
  echo "cellar-ci:$arch is $manifest (config $config), $(du -h "$out" | cut -f1)"
  ;;

crane)
  [ $# -eq 2 ] || die "usage: crane DIR"
  tar=$(mktemp)
  curl -fsSL --retry 3 -o "$tar" https://github.com/google/go-containerregistry/releases/download/v0.22.1/go-containerregistry_Linux_x86_64.tar.gz
  echo "0ab7a1d6932a213aed964ce97666c3077fe691c8606413674a8b3e0b9ec4cda0  $tar" | sha256sum -c --quiet || die "crane does not match its checksum"
  mkdir -p "$2"
  tar -xzf "$tar" -C "$2" crane
  rm "$tar"
  ;;

index)
  [ $# -ge 4 ] && [ -n "$3" ] || die "usage: index REPO VERSION TAR"
  repo=${2,,} version=$3 # image names must be lowercase
  shift 3
  # Only a definite "unknown" allows a push: an existing tag is immutable, and an outage or auth error is not absence.
  if out=$(crane manifest "$repo:$version" 2>&1); then die "$repo:$version already exists; versions are immutable"; fi
  grep -qE 'MANIFEST_UNKNOWN|NAME_UNKNOWN' <<<"$out" || die "cannot tell whether $repo:$version exists: $out"
  # Check every archive before writing anything: one image per platform, each labelled with this version and commit,
  # and together exactly $platforms.
  want=() have=()
  for tar in "$@"; do
    got=$(tar -xOf "$tar" "blobs/sha256/$(config_of "$tar" | cut -d: -f2)" |
      jq -r '"\(.os)/\(.architecture) \(.config.Labels["org.opencontainers.image.version"]) \(.config.Labels["org.opencontainers.image.revision"])"')
    [ "${got#* }" = "$version $revision" ] || die "$tar is '$got', expected version $version at $revision"
    want+=("$(manifest_of "$tar") ${got%% *}") have+=("${got%% *}")
  done
  [ "$(printf '%s\n' "${have[@]}" | sort | paste -sd' ')" = "$platforms" ] || die "archives are for '${have[*]}', expected '$platforms'"

  refs=()
  for tar in "$@"; do
    digest=$(manifest_of "$tar") layout=$(mktemp -d)
    tar -xf "$tar" -C "$layout"
    crane push "$layout" "$repo@$digest" >/dev/null
    rm -rf "$layout"
    refs+=(-m "$repo@$digest")
  done
  crane index append -t "$repo:$version" "${refs[@]}" >/dev/null

  # Verify what the registry now serves under the tag: an OCI index of exactly the checked manifests and platforms.
  index=$(served "$repo:$version")
  jq -e '.mediaType == "application/vnd.oci.image.index.v1+json"' <<<"$index" >/dev/null || die "not an OCI index"
  got=$(jq -r '.manifests[] | "\(.digest) \(.platform.os)/\(.platform.architecture)"' <<<"$index" | sort)
  [ "$got" = "$(printf '%s\n' "${want[@]}" | sort)" ] || die "$repo:$version serves '$got', not the checked archives"
  echo "$repo:$version is $(crane digest "$repo:$version"): $platforms at $revision"
  ;;

latest)
  [ $# -eq 3 ] && [ -n "$3" ] || die "usage: latest REPO VERSION"
  repo=${2,,} version=$3
  crane tag "$repo:$version" latest
  want=$(crane digest "$repo:$version") got=$(crane digest "$repo:latest")
  [ "$got" = "$want" ] || die "$repo:latest is $got, expected $want"
  echo "$repo:latest is $version ($got)"
  ;;

*) die "usage: image.sh version | build ARCH VERSION OUT | crane DIR | index REPO VERSION TAR | latest REPO VERSION" ;;
esac
