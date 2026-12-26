#!/bin/bash
# 用途: 回归验证 deploy.sh #3（DEPLOY_CFG 前置解析 WORKDIR、向上查找 daemon.pid、
# 严禁裸 mkdir -p "$WORKDIR/.codegraph" / 空锁文件创建）与 #1 fallback socket 清理对齐。
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "$0")/.." && pwd)"
DEPLOY_SCRIPT="$SCRIPT_DIR/deploy.sh"

TOTAL=0
PASSED=0
pass() { echo "OK"; PASSED=$((PASSED + 1)); }
fail() { echo "FAILED ($1)"; exit 1; }
run_test() { TOTAL=$((TOTAL + 1)); echo -n "Test $TOTAL: $1 ... "; }

TEST_DIR="$(mktemp -d /tmp/cg-dep-wd.XXXXXX)"
trap 'rm -rf "$TEST_DIR"' EXIT

# Extract the DEPLOY_CFG + WORKDIR resolution & fallback socket helper section from deploy.sh.
RES_SECTION="$TEST_DIR/resolve_section.sh"
awk '/^echo "=== 停止旧进程 ==="$/{f=1} /^# daemon_matches /{f=0} f' "$DEPLOY_SCRIPT" >"$RES_SECTION"
[ -s "$RES_SECTION" ] || fail "failed to extract resolve section from deploy.sh"

echo "=== 场景 0: 静态检查 ==="
run_test "deploy.sh has no bare mkdir -p \"\$WORKDIR/.codegraph\""
if grep -Eq '^[[:space:]]*mkdir[[:space:]]+-p[[:space:]]+"\$WORKDIR/\.codegraph"' "$DEPLOY_SCRIPT"; then
  fail "bare mkdir -p \"\$WORKDIR/.codegraph\" still exists"
else
  pass
fi

run_test "deploy.sh does not create empty codegraph.lock"
if grep -Eq '>[[:space:]]*"\$WORKDIR/\.codegraph/codegraph\.lock"' "$DEPLOY_SCRIPT"; then
  fail "empty codegraph.lock creation still exists"
else
  pass
fi

run_test "DEPLOY_CFG is resolved before WORKDIR"
cfg_line="$(grep -n '^DEPLOY_CFG=""$' "$DEPLOY_SCRIPT" | head -1 | cut -d: -f1)"
wd_line="$(grep -n '^WORKDIR=""$' "$DEPLOY_SCRIPT" | head -1 | cut -d: -f1)"
if [ -n "$cfg_line" ] && [ -n "$wd_line" ] && [ "$cfg_line" -lt "$wd_line" ]; then
  pass
else
  fail "DEPLOY_CFG line=$cfg_line WORKDIR line=$wd_line"
fi

echo "=== 场景 1: 配置文件 workdirs 优先于子目录孤儿 .codegraph ==="
WS1="$TEST_DIR/ws1"
REPO1="$WS1/codegraph-go"
HOME1="$TEST_DIR/home1"
mkdir -p "$WS1/.codegraph" "$REPO1/.codegraph" "$HOME1/.config/codegraph"
cat > "$HOME1/.config/codegraph/config.yaml" <<YAML
workdirs:
  - $WS1
YAML
printf '{"pid":99999}\n' > "$WS1/.codegraph/daemon.pid"

run_test "resolves WORKDIR to config workdirs[0] even when repo subdir has orphan .codegraph"
OUT1="$(ROOT="$REPO1" HOME="$HOME1" CODEGRAPH_HOME="$HOME1/.codegraph" CODEGRAPH_CONFIG="" bash -c 'set -euo pipefail; source "$1"; printf "WD=%s\nCFG=%s\n" "$WORKDIR" "$DEPLOY_CFG"' _ "$RES_SECTION")"
GOT_WD1="$(printf '%s\n' "$OUT1" | awk -F= '/^WD=/{print $2}')"
[ "$GOT_WD1" = "$WS1" ] && pass || fail "got WORKDIR=$GOT_WD1, want $WS1"

echo "=== 场景 2: 配置 workdirs 存在但无 daemon.pid（空闲退出后）仍定位到主根 ==="
rm -f "$WS1/.codegraph/daemon.pid"
run_test "resolves WORKDIR to config workdirs[0] after idle exit without creating repo .codegraph"
OUT2="$(ROOT="$REPO1" HOME="$HOME1" CODEGRAPH_HOME="$HOME1/.codegraph" CODEGRAPH_CONFIG="" bash -c 'set -euo pipefail; source "$1"; printf "WD=%s\n" "$WORKDIR"' _ "$RES_SECTION")"
GOT_WD2="$(printf '%s\n' "$OUT2" | awk -F= '/^WD=/{print $2}')"
[ "$GOT_WD2" = "$WS1" ] && pass || fail "got WORKDIR=$GOT_WD2, want $WS1"

echo "=== 场景 3: 无配置时向上查找最近 .codegraph/daemon.pid ==="
WS3="$TEST_DIR/ws3"
REPO3="$WS3/codegraph-go"
HOME3="$TEST_DIR/home3"
mkdir -p "$WS3/.codegraph" "$REPO3" "$HOME3"
printf '{"pid":88888}\n' > "$WS3/.codegraph/daemon.pid"

run_test "walks up from ROOT to find nearest parent .codegraph/daemon.pid"
OUT3="$(ROOT="$REPO3" HOME="$HOME3" CODEGRAPH_HOME="$HOME3/.codegraph" CODEGRAPH_CONFIG="" bash -c 'set -euo pipefail; source "$1"; printf "WD=%s\n" "$WORKDIR"' _ "$RES_SECTION")"
GOT_WD3="$(printf '%s\n' "$OUT3" | awk -F= '/^WD=/{print $2}')"
[ "$GOT_WD3" = "$WS3" ] && pass || fail "got WORKDIR=$GOT_WD3, want $WS3"
[ ! -e "$REPO3/.codegraph" ] || fail "resolution must not create $REPO3/.codegraph"

echo "=== 场景 4: fallback socket 清理对齐 0700 专属目录且拒绝不安全目录 ==="
XDG4="$TEST_DIR/xdg4"
TMP4="$TEST_DIR/tmp4"
mkdir -p -m 0700 "$XDG4/codegraph-go" "$TMP4/codegraph-go-$(id -u)"
HASH4="$(printf '%s' "$WS3" | sha256sum | cut -c1-16)"
touch "$XDG4/codegraph-go/${HASH4}.sock" "$TMP4/codegraph-go-$(id -u)/${HASH4}.sock"

run_test "cleanup_fallback_sockets_for removes sockets inside 0700 private dirs"
ROOT="$REPO3" HOME="$HOME3" CODEGRAPH_HOME="$HOME3/.codegraph" CODEGRAPH_CONFIG="" XDG_RUNTIME_DIR="$XDG4" TMPDIR="$TMP4" \
  bash -c 'set -euo pipefail; source "$1"; cleanup_fallback_sockets_for "$2"' _ "$RES_SECTION" "$WS3"
[ ! -e "$XDG4/codegraph-go/${HASH4}.sock" ] && [ ! -e "$TMP4/codegraph-go-$(id -u)/${HASH4}.sock" ] && pass || fail "sockets not removed"

run_test "cleanup_fallback_sockets_for refuses 0755 dir"
chmod 0755 "$TMP4/codegraph-go-$(id -u)"
touch "$TMP4/codegraph-go-$(id -u)/${HASH4}.sock"
ROOT="$REPO3" HOME="$HOME3" CODEGRAPH_HOME="$HOME3/.codegraph" CODEGRAPH_CONFIG="" XDG_RUNTIME_DIR="" TMPDIR="$TMP4" \
  bash -c 'set -euo pipefail; source "$1"; cleanup_fallback_sockets_for "$2"' _ "$RES_SECTION" "$WS3"
[ -e "$TMP4/codegraph-go-$(id -u)/${HASH4}.sock" ] && pass || fail "touched file inside 0755 dir"
chmod 0700 "$TMP4/codegraph-go-$(id -u)"

echo "=== 全部通过 ($PASSED/$TOTAL) ==="
