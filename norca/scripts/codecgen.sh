#!/usr/bin/env bash
# SPDX-FileCopyrightText: 2026 Norca contributors
# SPDX-License-Identifier: MPL-2.0
#
# Generates the msgpack codec of a struct package of the module with
# codecgen v1.1.5 (from PATH), in the current directory.
#
# Usage: codecgen.sh <output file> <codecgen options and input files...>
#
# The options every generated codec of the module shares are added:
# -c github.com/hashicorp/go-msgpack/codec -st codec -t codegen_generated
# -o <output file>. Callers: norca/structs/generate.sh and the go:generate
# line of client/structs/structs.go; the workflow generated.yml runs both and
# fails when a generated file differs from the committed one.

set -e

if [ "$#" -lt 2 ]; then
	echo "usage: codecgen.sh <output file> <codecgen options and input files...>" >&2
	exit 2
fi
OUT="$1"
shift

# Go 1.25+ rejects base64 alphabets with duplicate symbols, and the codecgen
# generator in go-msgpack v1.1.5 uses one ("...0123456789__") to build type
# names. That code is only compiled into the generator (codecgen.exec tag),
# never into Norca, so generate with a patched copy of the module that encodes
# with the URL alphabet and maps '-' to '_', which yields identical names.
MSGPACK_MOD="github.com/hashicorp/go-msgpack"
MSGPACK_VERSION="$(go list -m -f '{{.Version}}' "${MSGPACK_MOD}")"
MSGPACK_DIR="$(go list -m -f '{{.Dir}}' "${MSGPACK_MOD}")"
MODULE_DIR="$(go list -m -f '{{.Dir}}')"

PATCHED="$(mktemp -d)"
# codecgen removes its output file before generating; keep a copy so a failed
# run leaves the committed file intact instead of an empty one
if [ -f "${OUT}" ]; then
	cp "${OUT}" "${PATCHED}/generated.go.orig"
fi
cleanup() {
	status=$?
	if [ "${status}" -ne 0 ] && [ -f "${PATCHED}/generated.go.orig" ]; then
		cp "${PATCHED}/generated.go.orig" "${OUT}"
		echo "codecgen failed; ${OUT} restored" >&2
	fi
	chmod -R u+w "${PATCHED}"
	rm -rf "${PATCHED}"
}
trap cleanup EXIT
cp -R "${MSGPACK_DIR}/." "${PATCHED}/go-msgpack"
chmod -R u+w "${PATCHED}/go-msgpack"
sed -i \
    -e 's|base64.NewEncoding("ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789__")|base64.URLEncoding|' \
    -e 's|^\(\t*\)genBase64enc.Encode(bufx, \[\]byte(tstr))$|&\n\1bufx = bytes.ReplaceAll(bufx, []byte("-"), []byte("_"))|' \
    "${PATCHED}/go-msgpack/codec/gen.go"
grep -q 'base64.URLEncoding' "${PATCHED}/go-msgpack/codec/gen.go"
grep -q 'bytes.ReplaceAll(bufx' "${PATCHED}/go-msgpack/codec/gen.go"

cat > "${PATCHED}/go.work" <<EOF
go $(go list -m -f '{{.GoVersion}}')

use (
	${MODULE_DIR}
	${MODULE_DIR}/api
)

replace ${MSGPACK_MOD} ${MSGPACK_VERSION} => ${PATCHED}/go-msgpack
EOF
export GOWORK="${PATCHED}/go.work"

codecgen \
    -c github.com/hashicorp/go-msgpack/codec \
    -st codec \
    -t codegen_generated \
    -o "${OUT}" \
    "$@"
