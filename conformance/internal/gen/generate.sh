#!/bin/sh
# Builds gen.c against the H3 sources pinned in third_party/h3 (see build.sh)
# and writes the suite into the directory given as the first argument
# (default: testdata, relative to the current directory). Requires a C99
# compiler and sha256sum or shasum.
#
# The record files take seconds; the digests group takes about an hour on a
# dozen cores (see digests.sh). SKIP_DIGESTS=1 leaves the digests files of
# the directory as they are, for a change that does not touch them.
set -eu

out=${1:-testdata}
here=$(cd "$(dirname "$0")" && pwd)
build=$(mktemp -d)
trap 'rm -rf "$build"' EXIT
seed=${H3_CONFORMANCE_SEED:-20260929}

sh "$here/build.sh" "$build/gen"

mkdir -p "$out/inspection" "$out/hierarchy" "$out/traversal" "$out/unsafe" "$out/edges" "$out/vertexes" "$out/localij" "$out/sets" "$out/regions" "$out/digests" "$out/floats"
"$build/gen" -o "$out" -s "$seed"

if [ -z "${SKIP_DIGESTS:-}" ]; then
    sh "$here/digests.sh" "$build/gen" "$out" 8 "$seed"
fi

# The manifest lists the record files by the hashes the platform's tool
# prints for them.
if command -v sha256sum >/dev/null; then
    (cd "$out" && sha256sum ./*/*.jsonl)
else
    (cd "$out" && shasum -a 256 ./*/*.jsonl)
fi | "$build/gen" -o "$out" -s "$seed" --manifest
