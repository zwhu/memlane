#!/bin/sh
set -eu

VERSION="1.27.4"
if [ "$(uname -s)" != Darwin ] || [ "$(uname -m)" != arm64 ]; then
    echo "当前工具链脚本仅验证 macOS Apple Silicon。" >&2
    exit 1
fi

FILENAME="go1.27.4.darwin-arm64.tar.gz"
EXPECTED="91a44a2b8a716600ad94a4f143e156116620db8828086a6e3602291be9bd0bb4"
ROOT=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
TOOLS="$ROOT/.local/toolchains"
DEST="$TOOLS/go-$VERSION"
BINARY="$DEST/go/bin/go"
ARCHIVE="$TOOLS/$FILENAME"
PARTIAL="$ARCHIVE.part"

if [ -x "$BINARY" ]; then
    "$BINARY" version
    exit 0
fi

mkdir -p "$TOOLS"
if [ ! -f "$ARCHIVE" ]; then
    trap 'rm -f "$PARTIAL"' 0
    trap 'exit 1' HUP INT TERM
    echo "下载 Go 工具链（约 68 MB，仅开发使用）…"
    curl -fsSL --connect-timeout 60 -o "$PARTIAL" "https://go.dev/dl/$FILENAME"
    mv -f "$PARTIAL" "$ARCHIVE"
    trap - 0 HUP INT TERM
fi

if ! HASH_LINE=$(shasum -a 256 "$ARCHIVE") ||
    [ "$(printf '%s\n' "$HASH_LINE" | awk '{print $1}')" != "$EXPECTED" ]; then
    echo "Go 归档 SHA-256 不匹配；未解包，请移走错误归档后重试。" >&2
    exit 1
fi

if ! PATHS=$(tar -tzf "$ARCHIVE") ||
    ! DETAILS=$(LC_ALL=C tar -tvzf "$ARCHIVE") ||
    ! printf '%s\n' "$PATHS" | awk '/^\/|(^|\/)\.\.(\/|$)/ { bad = 1 } END { exit bad }' ||
    ! printf '%s\n' "$DETAILS" | awk '/^[lh]/ { bad = 1 } END { exit bad }' ||
    { [ -e "$DEST" ] && [ -n "$(find "$DEST" -type l)" ]; } ||
    [ -L "$DEST" ]; then
    echo "Go 归档包含非预期路径或链接；停止解包。" >&2
    exit 1
fi

mkdir -p "$DEST"
tar -xzf "$ARCHIVE" -C "$DEST"
"$BINARY" version
