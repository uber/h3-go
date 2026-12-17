#!/bin/sh
# Writes the digests group of the suite. The generator streams the text of
# each digest stream to stdout and this script pipes it into the platform's
# SHA-256 tool, so the text is never stored. See README.md.
#
#   digests.sh <path-to-gen> <suite-dir> [max-res] [seed]
#
# Writes <suite-dir>/digests/resolutions.jsonl, one line per resolution
# 0..max-res (default 8) with one digest per stream over every cell of the
# resolution; <suite-dir>/digests/samples.jsonl, one line per resolution 9..15
# and tier with one digest per stream over the first subjects of that
# resolution's sample; and <suite-dir>/digests/patterns.jsonl, one line per
# tier of the validity stream.
#
# Every digest is one pipeline, and JOBS of them (default: every online CPU)
# run at a time. A stream of resolution 8 takes about an hour, so that is how
# long the script takes on a dozen cores. To find where an implementation
# departs from a digest, compare the text itself:
#
#   gen --digest-text <stream> <res> [<first-base-cell> <last-base-cell>]
#   gen --sample-text <stream> <res> <count>
set -eu

generator=$1
out=$2/digests
maxRes=${3:-8}
seed=${4:-20260929}
jobs=${JOBS:-$(getconf _NPROCESSORS_ONLN)}

streams="cells children compact disks distances edges inspection localIj
parents polygons rings roundTrip vertexes"
polygonsMaxRes=2
sampleResolutions="9 10 11 12 13 14 15"
sampleCounts="10000 100000 1000000"
patternCounts="100000 1000000 10000000"

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

# hasStream reports whether a stream exists at a resolution.
hasStream() {
    [ "$1" != polygons ] || [ "$2" -le "$polygonsMaxRes" ]
}

# One line per digest: the file its result goes to, then the generator's
# arguments. The slowest come first so that they start at once.
{
    for res in $(seq "$maxRes" -1 0); do
        for stream in $streams; do
            if hasStream "$stream" "$res"; then
                echo "grid-$res-$stream --digest-text $stream $res"
            fi
        done
    done
    for count in $patternCounts; do
        echo "patterns-$count -s $seed --pattern-text $count"
    done
    for count in $sampleCounts; do
        for res in $sampleResolutions; do
            for stream in $streams; do
                if hasStream "$stream" "$res"; then
                    echo "samples-$res-$count-$stream -s $seed --sample-text $stream $res $count"
                fi
            done
        done
    done | sort -t- -k3,3nr
} > "$work/jobs"

# Each job hashes one stream; the cells stream of a resolution also gives its
# line count, the number of cells.
cat > "$work/run" <<'RUN'
set -eu
generator=$1
work=$2
name=$3
shift 3
if command -v sha256sum >/dev/null; then
    sha256() { sha256sum | cut -d' ' -f1; }
else
    sha256() { shasum -a 256 | cut -d' ' -f1; }
fi
"$generator" "$@" | sha256 > "$work/$name.tmp"
[ "$(wc -c < "$work/$name.tmp")" -eq 65 ]
mv "$work/$name.tmp" "$work/$name"
case "$name" in
    grid-*-cells) "$generator" "$@" | wc -l | tr -d ' ' > "$work/$name.count" ;;
esac
RUN

# The arguments are unquoted on purpose: each job line is a list of words.
# shellcheck disable=SC2016
xargs -P "$jobs" -I'{}' sh -c 'sh "$1" "$2" "$3" $4' sh "$work/run" "$generator" "$work" '{}' < "$work/jobs"

# digests prints the "digests" object of the row whose results are named
# <prefix>-<stream>, and closes the row.
digests() {
    printf '"digests":{'
    sep=
    for stream in $streams; do
        if hasStream "$stream" "$2"; then
            printf '%s"%s":"%s"' "$sep" "$stream" "$(cat "$work/$1-$stream")"
            sep=,
        fi
    done
    echo '}}'
}

mkdir -p "$out"

for res in $(seq 0 "$maxRes"); do
    printf '{"res":%d,"count":%d,' "$res" "$(cat "$work/grid-$res-cells.count")"
    digests "grid-$res" "$res"
done > "$out/resolutions.jsonl"

for res in $sampleResolutions; do
    for count in $sampleCounts; do
        printf '{"res":%d,"count":%d,' "$res" "$count"
        digests "samples-$res-$count" "$res"
    done
done > "$out/samples.jsonl"

for count in $patternCounts; do
    printf '{"count":%d,"digests":{"validity":"%s"}}\n' "$count" "$(cat "$work/patterns-$count")"
done > "$out/patterns.jsonl"
