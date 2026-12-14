#!/usr/bin/env bash
# The SBOM of the community edition: the server binary, the dashboard, the CLI crates, and the OS packages of
# the published image. Writes sbom/ and copies the files the dashboard's licences page reads into its public/.
#   scripts/sbom/generate.sh [image]     (default: the published image of control-plane/VERSION, if pulled)
set -euo pipefail
root="$(cd "$(dirname "$0")/../.." && pwd)"
cd "$root"
version="$(tr -d '[:space:]' < control-plane/VERSION)"
image="${1:-ghcr.io/agentoven/agentoven:$version}"
tmp="$(mktemp -d)"; trap 'rm -rf "$tmp"' EXIT
(cd control-plane && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o "$tmp/agentoven-server" ./cmd/server)
args=(--name agentoven --version "$version" --out sbom
      --go-binary "$tmp/agentoven-server=$root/control-plane"
      --npm-dir "control-plane/dashboard=dashboard"
      --cargo-dir "$root=cli-and-python-sdk")
if docker image inspect "$image" >/dev/null 2>&1; then args+=(--image "$image"); else echo "! $image is not pulled: OS packages left out"; fi
python3 -I scripts/sbom/sbom.py "${args[@]}"
cp sbom/sbom.cdx.json sbom/third-party-licenses.json sbom/THIRD-PARTY-LICENSES.txt control-plane/dashboard/public/
