#!/bin/sh
set -eu

REPO_ROOT=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
GO_BIN=${MEMLANE_GO:-}
if [ -n "$GO_BIN" ] && [ -x "$GO_BIN" ]; then
    case "$GO_BIN" in
        /*) ;;
        *) GO_BIN="$PWD/$GO_BIN" ;;
    esac
elif [ -x "$REPO_ROOT/.local/toolchains/go-1.27.4/go/bin/go" ]; then
    GO_BIN="$REPO_ROOT/.local/toolchains/go-1.27.4/go/bin/go"
else
    GO_BIN=
    for candidate in "$REPO_ROOT"/.local/toolchains/go-*/go/bin/go; do
        if [ -x "$candidate" ]; then
            GO_BIN=$candidate
            break
        fi
    done
    if [ -z "$GO_BIN" ] && [ -x "$REPO_ROOT/.local/go/bin/go" ]; then
        GO_BIN="$REPO_ROOT/.local/go/bin/go"
    fi
    if [ -z "$GO_BIN" ]; then
        GO_BIN=$(command -v go || :)
        case "$GO_BIN" in
            ""|/*) ;;
            */*) GO_BIN="$PWD/$GO_BIN" ;;
        esac
    fi
fi
if [ -z "$GO_BIN" ]; then
    echo "请先运行 sh scripts/bootstrap.sh" >&2
    exit 1
fi

export GOPATH="$REPO_ROOT/.local/gopath"
export GOCACHE="$REPO_ROOT/.cache/go-build"
export GOTOOLCHAIN=local
BIN="$REPO_ROOT/.cache/devtool/devtool"
SIG_FILE="$BIN.sig"

hash_stdin() {
    if command -v sha256sum >/dev/null 2>&1; then
        sha256sum
    elif command -v shasum >/dev/null 2>&1; then
        shasum -a 256
    else
        cksum
    fi
}

MANIFEST_SIG=$(
    cd "$REPO_ROOT"
    {
        printf 'repo=%s\ngo=%s\n' "$REPO_ROOT" "$GO_BIN"
        {
            printf 'go.mod\n'
            find tools/devtool -type f -name '*.go' ! -name '*_test.go' | LC_ALL=C sort
        } | while IFS= read -r rel; do
            printf 'file=%s\n' "$rel"
            cat "$REPO_ROOT/$rel"
            printf '\n---\n'
        done
    } | hash_stdin
)
CACHED_SIG=
if [ -f "$SIG_FILE" ]; then
    CACHED_SIG=$(cat "$SIG_FILE")
fi

if ! [ -x "$BIN" ] || [ -z "$MANIFEST_SIG" ] || [ "$MANIFEST_SIG" != "$CACHED_SIG" ]; then
    mkdir -p "$REPO_ROOT/.cache/devtool"
    TMP_BIN=$(mktemp "$REPO_ROOT/.cache/devtool/.devtool.XXXXXX")
    TMP_SIG=""
    trap 'rm -f "$TMP_BIN" "$TMP_SIG"' 0
    trap 'exit 1' HUP INT TERM
    TMP_SIG=$(mktemp "$REPO_ROOT/.cache/devtool/.devtool.sig.XXXXXX")
    (cd "$REPO_ROOT" && CGO_ENABLED=0 GOFLAGS= GOPATH="$GOPATH" GOCACHE="$GOCACHE" GOTOOLCHAIN=local "$GO_BIN" build -o "$TMP_BIN" ./tools/devtool)
    chmod 0755 "$TMP_BIN"
    printf '%s\n' "$MANIFEST_SIG" > "$TMP_SIG"
    mv -f "$TMP_BIN" "$BIN"
    mv -f "$TMP_SIG" "$SIG_FILE"
    trap - 0 HUP INT TERM
fi

exec "$BIN" "$@"
