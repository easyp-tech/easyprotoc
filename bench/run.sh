#!/usr/bin/env bash
# Benchmarks easyprotoc against protoc and protocompile (the compiler inside
# buf) on pinned googleapis corpora, or checks that easyprotoc writes the same
# descriptors as protoc. Needs Go, git and network on the first run; tools and
# corpora are cached in bench/.cache.
#
#   bench/run.sh            time every implementation on every corpus
#   bench/run.sh parity     compare easyprotoc output with protoc, file by file
#
# Modes (MODES, default "full nosrc parse"):
#   full    --include_imports --include_source_info: what buf and easyp write
#   nosrc   --include_imports only, without locations and comments
#   parse   parse every file without linking, the way a linter reads them;
#           protoc has no such mode, so only protocompile and easyprotoc run
#
# Env:
#   RUNS, WARMUP      measured and warmup runs per command (default 10, 2)
#   CORPORA           default "wkt compute api-common googleapis"
#                     (parity also includes "proto2")
#   IMPLS             default "protoc protocompile easyprotoc [$CANDIDATE_NAME]"
#                     for full and nosrc
#   CANDIDATE         any other protoc-compatible binary to add to the table,
#                     named CANDIDATE_NAME (default "candidate")
#   PROTOC            use this protoc instead of downloading the pinned release;
#                     its include/ is taken from PROTOC_INCLUDE or ../include
#   GOOGLEAPIS        use this googleapis checkout instead of the pinned one
#   PROTOBUF          use this protobuf checkout instead of the pinned one (proto2 corpus)
#   OUT               results prefix (default bench/results/<date>-<os>-<arch>):
#                     <prefix>-<mode>.jsonl per mode and <prefix>.md with all tables
# Kept bash-3.2 compatible (macOS /bin/bash).
set -euo pipefail

BENCH="$(cd "$(dirname "$0")" && pwd)"
ROOT="$(dirname "$BENCH")"
CACHE="$BENCH/.cache"
BIN="$CACHE/bin"

PROTOC_VERSION=36.2
GOOGLEAPIS_REPO=https://github.com/googleapis/googleapis.git
GOOGLEAPIS_COMMIT=8f11fef85d174acbf58caac5afd6456e982c3595
PROTOBUF_REPO=https://github.com/protocolbuffers/protobuf.git
PROTOBUF_COMMIT=2c74169b34066ceb8ddb6b882fcb3fb32d737a55

command="${1:-bench}"
case "$command" in
  bench | parity) ;;
  *)
    echo "usage: bench/run.sh [bench|parity]" >&2
    exit 2
    ;;
esac

mkdir -p "$BIN"
echo "build easyprotoc and bench tools" >&2
(cd "$ROOT" && go build -o "$BIN/easyprotoc" ./cmd/easyprotoc)
(cd "$BENCH" && go build -o "$BIN/" ./cmd/benchrun ./cmd/fetch-protoc ./cmd/parsebench ./cmd/protocompile-cli)
(cd "$BENCH" && go build -tags protolegacy -o "$BIN/fdsdiff" ./cmd/fdsdiff)

if [ -z "${PROTOC:-}" ]; then
  PROTOC="$CACHE/protoc-$PROTOC_VERSION/bin/protoc"
  if [ ! -x "$PROTOC" ]; then
    "$BIN/fetch-protoc" -version "$PROTOC_VERSION" -checksums "$BENCH/checksums.txt" \
      -dir "$CACHE/protoc-$PROTOC_VERSION" >/dev/null
  fi
fi
PROTOC_INCLUDE="${PROTOC_INCLUDE:-$(dirname "$(dirname "$PROTOC")")/include}"

if [ -z "${GOOGLEAPIS:-}" ]; then
  GOOGLEAPIS="$CACHE/googleapis"
  if [ "$(git -C "$GOOGLEAPIS" rev-parse HEAD 2>/dev/null || true)" != "$GOOGLEAPIS_COMMIT" ]; then
    echo "fetch googleapis $GOOGLEAPIS_COMMIT" >&2
    rm -rf "$GOOGLEAPIS"
    git init -q "$GOOGLEAPIS"
    git -C "$GOOGLEAPIS" fetch -q --depth 1 "$GOOGLEAPIS_REPO" "$GOOGLEAPIS_COMMIT"
    git -C "$GOOGLEAPIS" -c advice.detachedHead=false checkout -q FETCH_HEAD
  fi
fi

if [ "$command" = parity ]; then
  corpora="${CORPORA:-wkt proto2 compute api-common googleapis}"
else
  corpora="${CORPORA:-wkt compute api-common googleapis}"
fi

need_protobuf=0
for c in $corpora; do
  if [ "$c" = proto2 ]; then
    need_protobuf=1
  fi
done
if [ "$need_protobuf" -eq 1 ]; then
  if [ -z "${PROTOBUF:-}" ]; then
    PROTOBUF="$CACHE/protobuf"
    if [ "$(git -C "$PROTOBUF" rev-parse HEAD 2>/dev/null || true)" != "$PROTOBUF_COMMIT" ]; then
      echo "fetch protobuf $PROTOBUF_COMMIT" >&2
      rm -rf "$PROTOBUF"
      git init -q "$PROTOBUF"
      git -C "$PROTOBUF" sparse-checkout set --no-cone '/src/google/protobuf'
      git -C "$PROTOBUF" fetch -q --depth 1 --filter=blob:none "$PROTOBUF_REPO" "$PROTOBUF_COMMIT"
      git -C "$PROTOBUF" -c advice.detachedHead=false checkout -q FETCH_HEAD
    fi
  fi
fi

# Corpus lists, one proto path per line relative to googleapis (or protobuf/src for proto2):
#   wkt         google/protobuf/descriptor.proto: process startup
#   proto2      upstream protobuf proto2 test suite (groups, MessageSet, custom options, defaults)
#   compute     google/cloud/compute/v1/compute.proto: one 4 MB file
#   api-common  google/{api,rpc,type,longrunning}: a small real project
#   googleapis  google/** and grafeas/**, about 7.4k files
# The top-level preview/ is left out: it redefines packages from google/.
CORPUS_DIR="$CACHE/corpus"
mkdir -p "$CORPUS_DIR"
list() { (cd "$GOOGLEAPIS" && find "$@" -name '*.proto' | LC_ALL=C sort); }
echo "google/protobuf/descriptor.proto" >"$CORPUS_DIR/wkt.args"
echo "google/cloud/compute/v1/compute.proto" >"$CORPUS_DIR/compute.args"
list google/api google/rpc google/type google/longrunning >"$CORPUS_DIR/api-common.args"
list google grafeas >"$CORPUS_DIR/googleapis.args"
cat >"$CORPUS_DIR/proto2.args" <<'EOF'
google/protobuf/map_proto2_unittest.proto
google/protobuf/test_messages_proto2.proto
google/protobuf/unittest.proto
google/protobuf/unittest_custom_options.proto
google/protobuf/unittest_embed_optimize_for.proto
google/protobuf/unittest_empty.proto
google/protobuf/unittest_enormous_descriptor.proto
google/protobuf/unittest_extension_set.proto
google/protobuf/unittest_lite_imports_nonlite.proto
google/protobuf/unittest_mset.proto
google/protobuf/unittest_mset_wire_format.proto
google/protobuf/unittest_no_generic_services.proto
google/protobuf/unittest_optimize_for.proto
google/protobuf/unittest_retention.proto
EOF

CANDIDATE_NAME="${CANDIDATE_NAME:-candidate}"
impl_cmd() {
  case "$1" in
    protoc) echo "$PROTOC" ;;
    protocompile) echo "$BIN/protocompile-cli" ;;
    easyprotoc) echo "$BIN/easyprotoc" ;;
    "$CANDIDATE_NAME") echo "${CANDIDATE:?CANDIDATE is not set}" ;;
    *)
      echo "unknown implementation: $1" >&2
      return 1
      ;;
  esac
}

# compile_args <corpus> <out> [mode]: protoc arguments; full is what buf and
# easyp ship descriptors with.
compile_args() {
  local source_info="--include_source_info"
  if [ "${3:-full}" = nosrc ]; then
    source_info=""
  fi
  if [ "$1" = proto2 ]; then
    echo "-I$PROTOBUF/src -I$PROTOC_INCLUDE --include_imports $source_info --descriptor_set_out=$2 @$CORPUS_DIR/$1.args"
  else
    echo "-I$GOOGLEAPIS -I$PROTOC_INCLUDE --include_imports $source_info --descriptor_set_out=$2 @$CORPUS_DIR/$1.args"
  fi
}

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

if [ "$command" = parity ]; then
  status=0
  for corpus in $corpora; do
    for impl in protoc easyprotoc; do
      retain_options=""
      if [ "$impl" = protoc ]; then
        # Match easyprotoc's descriptors, which retain source-only options.
        retain_options="--retain_options"
      fi
      # Both print unused-import warnings on googleapis; show output only on failure.
      # shellcheck disable=SC2046,SC2086
      if ! $(impl_cmd "$impl") $retain_options $(compile_args "$corpus" "$tmp/$impl.pb") >"$tmp/log" 2>&1; then
        cat "$tmp/log" >&2
        echo "$corpus: $impl failed" >&2
        exit 1
      fi
    done
    if "$BIN/fdsdiff" "$tmp/protoc.pb" "$tmp/easyprotoc.pb" >"$tmp/log" 2>&1; then
      echo "$corpus: same as protoc"
    else
      cat "$tmp/log"
      echo "$corpus: DIFFERENT from protoc"
      status=1
    fi
  done
  exit "$status"
fi

impls="${IMPLS:-protoc protocompile easyprotoc}"
if [ -n "${CANDIDATE:-}" ] && [ -z "${IMPLS:-}" ]; then
  impls="$impls $CANDIDATE_NAME"
fi
mkdir -p "$BENCH/results"
prefix="${OUT:-$BENCH/results/$(date +%Y%m%d)-$(uname -s | tr 'A-Z' 'a-z')-$(uname -m)}"
versions="$("$PROTOC" --version 2>/dev/null || echo "protoc $PROTOC_VERSION (not run)"), protocompile $(cd "$BENCH" && go list -m -f '{{.Version}}' github.com/bufbuild/protocompile), easyprotoc $(git -C "$ROOT" rev-parse --short HEAD 2>/dev/null || echo unknown), googleapis $(git -C "$GOOGLEAPIS" rev-parse --short HEAD 2>/dev/null || echo unknown)"
modes="${MODES:-full nosrc parse}"
for mode in $modes; do
  out="$prefix-$mode.jsonl"
  rm -f "$out"
  for corpus in $corpora; do
    if [ "$mode" = parse ]; then
      parse_inc="$GOOGLEAPIS"
      if [ "$corpus" = proto2 ]; then
        parse_inc="$PROTOBUF/src"
      fi
      for impl in protocompile easyprotoc; do
        "$BIN/benchrun" run -name "$impl" -corpus "$corpus/$mode" \
          -n "${RUNS:-10}" -warmup "${WARMUP:-2}" -out "$out" -- \
          "$BIN/parsebench" -impl "$impl" -I "$parse_inc" -I "$PROTOC_INCLUDE" "@$CORPUS_DIR/$corpus.args"
      done
      continue
    fi
    for impl in $impls; do
      # shellcheck disable=SC2046
      "$BIN/benchrun" run -name "$impl" -corpus "$corpus/$mode" \
        -n "${RUNS:-10}" -warmup "${WARMUP:-2}" -out "$out" -- \
        $(impl_cmd "$impl") $(compile_args "$corpus" "$tmp/$impl.pb" "$mode")
    done
  done
done
{
  echo "$versions"
  for mode in $modes; do
    baseline=protoc
    case "$mode $impls " in
      parse*) baseline=protocompile ;;
      *" protoc "*) ;;
      *) baseline="${impls%% *}" ;;
    esac
    "$BIN/benchrun" report -baseline "$baseline" "$prefix-$mode.jsonl"
  done
} | tee "$prefix.md"
