#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
# Regenerates internal/esphome/apipb from proto/ (SPEC §2.3, §9.4). Run via `make proto`.
# Uses the system protoc and protoc-gen-go built from the google.golang.org/protobuf version
# pinned in go.mod (v1.36.12), so the generated code always matches the linked runtime.
set -euo pipefail
cd "$(git rev-parse --show-toplevel)"
export GOTOOLCHAIN="${GOTOOLCHAIN:-go1.27.4}"

want=v1.36.12
have=$(go list -m -f '{{.Version}}' google.golang.org/protobuf)
[ "$have" = "$want" ] || { echo "gen-proto: go.mod pins protobuf $have, script expects $want" >&2; exit 1; }
command -v protoc >/dev/null || { echo "gen-proto: protoc not installed" >&2; exit 1; }

bin=$(mktemp -d)
trap 'rm -rf "$bin"' EXIT
go build -o "$bin/protoc-gen-go" google.golang.org/protobuf/cmd/protoc-gen-go

pkg=github.com/Picardas/ev-zero/internal/esphome/apipb
out=internal/esphome/apipb
mkdir -p "$out"
rm -f "$out"/*.pb.go
# go_package is supplied with M flags so the .proto files stay as close to upstream as possible.
(cd proto && protoc \
  --plugin=protoc-gen-go="$bin/protoc-gen-go" \
  --go_out=../"$out" --go_opt=paths=source_relative \
  --go_opt=Mapi_options.proto="$pkg;apipb" \
  --go_opt=Mapi_subset.proto="$pkg;apipb" \
  api_options.proto api_subset.proto)
gofmt -l "$out" | (! grep .) || { echo "gen-proto: generated code is not gofmt-clean" >&2; exit 1; }
echo "gen-proto: wrote $out ($(protoc --version), protoc-gen-go $want)"
