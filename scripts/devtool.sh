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
NEED_BUILD=0
if ! [ -x "$BIN" ] ||
    [ -n "$(find "$REPO_ROOT/go.mod" -newer "$BIN" 2>/dev/null)" ] ||
    [ -n "$(find "$REPO_ROOT/tools/devtool" -type f -name '*.go' ! -name '*_test.go' -newer "$BIN" 2>/dev/null)" ]; then
    NEED_BUILD=1
fi

if [ "$NEED_BUILD" = 1 ]; then
    mkdir -p "$REPO_ROOT/.cache/devtool"
    TMP_BIN=$(mktemp "$REPO_ROOT/.cache/devtool/.devtool.XXXXXX")
    trap 'rm -f "$TMP_BIN"' 0
    trap 'exit 1' HUP INT TERM
    (cd "$REPO_ROOT" && CGO_ENABLED=0 GOPATH="$GOPATH" GOCACHE="$GOCACHE" GOTOOLCHAIN=local "$GO_BIN" build -o "$TMP_BIN" ./tools/devtool)
    chmod 0755 "$TMP_BIN"
    mv -f "$TMP_BIN" "$BIN"
    trap - 0 HUP INT TERM
fi

exec "$BIN" "$@"
