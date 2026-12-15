#!/bin/sh
# Optional, isolated bridge for Claude Code 2.1.309. Keep it off the global PATH.
set -eu

for executable in npm node dspool claude; do
  if ! command -v "$executable" >/dev/null 2>&1; then
    printf '缺少 %s，无法准备 Claude Code 适配器。\n' "$executable" >&2
    exit 1
  fi
done

version=0.97.0
parent="$HOME/.local/share/swarx/adapters"
target="$parent/claude-dspool-$version"
umask 077
mkdir -p "$parent"
if [ -e "$target" ] || [ -L "$target" ]; then
  printf '保留已有目录 %s，请检查其中的 bin/claude-code-acp。\n' "$target" >&2
  exit 1
fi

work=$(mktemp -d "$parent/.claude-dspool.XXXXXXXX")
trap 'rm -rf "$work"' EXIT
mkdir "$work/bin"
npm install --prefix "$work" --ignore-scripts --omit=optional --no-fund --no-audit \
  --save-exact "@agentclientprotocol/claude-agent-acp@$version"

cat > "$work/bin/claude-dspool" <<'EOF'
#!/bin/sh
exec dspool -no-start claude "$@"
EOF
cat > "$work/bin/claude-code-acp" <<'EOF'
#!/bin/sh
set -eu
here=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
export CLAUDE_CODE_EXECUTABLE="$here/claude-dspool"
export CLAUDE_AGENT_ACP_PROTOCOL=v1
exec "$here/../node_modules/.bin/claude-agent-acp" "$@"
EOF
chmod 700 "$work/bin/claude-code-acp" "$work/bin/claude-dspool"
test -x "$work/node_modules/.bin/claude-agent-acp"
mv "$work" "$target"
printf '适配器已准备好。启动 daemon 前请确认 dspool 正在运行。\nPATH="%s/bin:$PATH" swarx daemon\n' "$target"
