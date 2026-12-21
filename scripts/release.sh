#!/usr/bin/env bash
# Prepare or tag a coordinated multi-module release for go-atlas.
#
# Usage:
#   ./scripts/release.sh v0.10.0 --dry-run   # preview checks, go.mod updates, and tags
#   ./scripts/release.sh v0.10.0             # bump sub-module go.mod versions, verify, and create local annotated tags
#
# This script never pushes to origin automatically; inspect the generated tags
# and push with the printed git push command when ready.

set -euo pipefail

ROOT_MOD="github.com/shiliu-ai/go-atlas"
SUBMODULES=(
  "pillar/storage"
  "pillar/sms"
  "pillar/email"
)

usage() {
  echo "Usage: $0 <vMAJOR.MINOR.PATCH> [--dry-run]" >&2
  exit 1
}

[[ $# -ge 1 && $# -le 2 ]] || usage
VERSION="$1"
DRY_RUN=false
if [[ $# -eq 2 ]]; then
  [[ "$2" == "--dry-run" ]] || usage
  DRY_RUN=true
fi

if [[ ! "$VERSION" =~ ^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$ ]]; then
  echo "error: version must look like v0.10.0 (got: $VERSION)" >&2
  exit 1
fi

REPO_ROOT="$(git rev-parse --show-toplevel)"
cd "$REPO_ROOT"

if [[ -n "$(git status --porcelain)" ]]; then
  echo "error: working tree is not clean; commit or stash changes first" >&2
  exit 1
fi

TAGS=("$VERSION")
for sub in "${SUBMODULES[@]}"; do
  TAGS+=("${sub}/${VERSION}")
done

for tag in "${TAGS[@]}"; do
  if git rev-parse -q --verify "refs/tags/${tag}" >/dev/null; then
    echo "error: tag ${tag} already exists" >&2
    exit 1
  fi
done

echo "==> Checking gofmt"
unformatted="$(gofmt -l .)"
if [[ -n "$unformatted" ]]; then
  echo "error: unformatted files:" >&2
  echo "$unformatted" >&2
  exit 1
fi

echo "==> Checking sub-module go.mod alignment -> ${VERSION}"
NEEDS_BUMP=()
for sub in "${SUBMODULES[@]}"; do
  current="$(awk -v m="$ROOT_MOD" '$1 == m && $2 ~ /^v/ { print $2 }' "${sub}/go.mod")"
  if [[ "$current" != "$VERSION" ]]; then
    NEEDS_BUMP+=("$sub ($current -> $VERSION)")
  fi
done

if [[ "$DRY_RUN" == true ]]; then
  if [[ ${#NEEDS_BUMP[@]} -gt 0 ]]; then
    echo "[dry-run] would update require ${ROOT_MOD} to ${VERSION} in:"
    printf '  - %s\n' "${NEEDS_BUMP[@]}"
    echo "[dry-run] would commit: chore(release): align sub-module go.mod versions to ${VERSION}"
  else
    echo "[dry-run] all sub-modules already reference ${ROOT_MOD} ${VERSION}"
  fi
  echo "[dry-run] would vet & test all 4 modules"
  echo "[dry-run] would create tags:"
  printf '  - %s\n' "${TAGS[@]}"
  exit 0
fi

if [[ ${#NEEDS_BUMP[@]} -gt 0 ]]; then
  echo "==> Updating sub-module go.mod files to ${VERSION}"
  for sub in "${SUBMODULES[@]}"; do
    go -C "$sub" mod edit -require="${ROOT_MOD}@${VERSION}"
  done
fi

echo "==> Running go vet, go build, and go test -race across all modules"
for mod in . "${SUBMODULES[@]}"; do
  echo "  -> $mod"
  go -C "$mod" vet ./...
  go -C "$mod" build ./...
  go -C "$mod" test -race -count=1 ./...
done

if [[ -n "$(git status --porcelain)" ]]; then
  git add pillar/storage/go.mod pillar/sms/go.mod pillar/email/go.mod
  git commit -m "chore(release): align sub-module go.mod versions to ${VERSION}"
fi

echo "==> Creating annotated tags"
for tag in "${TAGS[@]}"; do
  git tag -a "$tag" -m "Release ${tag}"
done

echo ""
echo "Release ${VERSION} prepared locally. Review and push when ready:"
echo "  git push origin main ${TAGS[*]}"
