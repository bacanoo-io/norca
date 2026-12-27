#!/usr/bin/env bash
# SPDX-FileCopyrightText: 2026 Norca contributors
# SPDX-License-Identifier: MPL-2.0

# Generates the *.pb.go files of the norca module from its .proto files: make
# proto, and the check in .github/workflows/generated.yml.
#
# There are two sets, made by other versions of the plugins, whose programs have
# the same name. So the tools are not looked for on the PATH, but built here with
# the versions that made the files in the repository:
#
#   - the protos inherited from Nomad: protoc-gen-go v1.3.4, which writes the
#     gRPC code too. It is built with an older Go, because the bytes of the
#     packed descriptors that it writes depend on compress/gzip, which gives
#     others since Go 1.27;
#   - norca/autoscaler, from Nomad Autoscaler v0.6.0: the versions in the head of
#     its files, and the buf of that repository. Its protos import each other by
#     their path there.
set -euo pipefail

cd "$(dirname "$0")/../.."
bin="$PWD/bin/proto"

GOBIN="$bin/nomad" go install github.com/bufbuild/buf/cmd/buf@v0.36.0
GOTOOLCHAIN=go1.26.0 GOBIN="$bin/nomad" go install github.com/golang/protobuf/protoc-gen-go@v1.3.4
GOBIN="$bin/autoscaler" go install github.com/bufbuild/buf/cmd/buf@v1.45.0
GOBIN="$bin/autoscaler" go install google.golang.org/protobuf/cmd/protoc-gen-go@v1.36.11
GOBIN="$bin/autoscaler" go install google.golang.org/grpc/cmd/protoc-gen-go-grpc@v1.5.1

PATH="$bin/nomad:$PATH" buf generate \
	--config tools/buf/buf.yaml --template tools/buf/buf.gen.yaml

# The plugins copy the head of the .proto. The files in the repository have one
# of their own there, which names their source; it is kept.
new="$(mktemp -d)"
trap 'rm -rf "$new"' EXIT
PATH="$bin/autoscaler:$PATH" buf generate norca/autoscaler \
	--config tools/buf/buf.autoscaler.yaml --template tools/buf/buf.gen.autoscaler.yaml -o "$new"
(cd "$new" && find . -name '*.pb.go') | while read -r f; do
	old="norca/autoscaler/$f"
	{
		sed '/^\/\/ Code generated /,$d' "$old"
		sed -n '/^\/\/ Code generated /,$p' "$new/$f"
	} >"$new/file"
	cat "$new/file" >"$old"
done
