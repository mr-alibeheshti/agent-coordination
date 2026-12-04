#!/bin/sh
set -eu

usage() {
    printf '%s\n' 'Usage: sh install-agentcoord.sh /path/to/team-invitation.json [codex|claude|both]' >&2
    exit 1
}

[ "$#" -ge 1 ] && [ "$#" -le 2 ] || usage
invite=$1
client=${2:-codex}
[ -f "$invite" ] && [ ! -L "$invite" ] || usage
case "$client" in
    codex|claude) command -v "$client" >/dev/null || { printf 'Install the %s CLI first.\n' "$client" >&2; exit 1; } ;;
    both) for cli in codex claude; do command -v "$cli" >/dev/null || { printf 'Install the %s CLI first.\n' "$cli" >&2; exit 1; }; done ;;
    *) usage ;;
esac

case "$(uname -s)" in
    Darwin) os=darwin ;;
    Linux) os=linux ;;
    *) printf '%s\n' 'Use macOS, Linux, or WSL with the agent client installed there.' >&2; exit 1 ;;
esac
case "$(uname -m)" in
    arm64|aarch64) arch=arm64 ;;
    x86_64|amd64) arch=amd64 ;;
    *) printf '%s\n' 'Agent Coordination binaries are available for arm64 and amd64.' >&2; exit 1 ;;
esac

chmod 600 "$invite"
target="$HOME/.local/bin"
mkdir -p "$target"
stage=$(mktemp -d "$target/.agentcoord-install.XXXXXX")
trap 'rm -f -- "$stage/agentcoord" "$stage/SHA256SUMS"; rmdir -- "$stage"' EXIT
trap 'exit 1' HUP INT TERM
release=https://github.com/mr-alibeheshti/agent-coordination/releases/download/v0.4.0
artifact="agentcoord-$os-$arch"
curl -fsSL "$release/$artifact" -o "$stage/agentcoord"
curl -fsSL "$release/SHA256SUMS" -o "$stage/SHA256SUMS"
expected=$(awk -v artifact="$artifact" '$2 == artifact {print $1}' "$stage/SHA256SUMS")
if command -v sha256sum >/dev/null 2>&1; then
    actual=$(sha256sum "$stage/agentcoord" | awk '{print $1}')
else
    actual=$(shasum -a 256 "$stage/agentcoord" | awk '{print $1}')
fi
[ -n "$expected" ] && [ "$actual" = "$expected" ] || { printf '%s\n' 'Downloaded binary checksum mismatch.' >&2; exit 1; }
chmod 755 "$stage/agentcoord"
mv "$stage/agentcoord" "$target/agentcoord"
"$target/agentcoord" setup --invite "$invite" --client "$client"
