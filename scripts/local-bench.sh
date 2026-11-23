#!/usr/bin/env bash
# 本地压测（macOS / 任意无 epoll 的环境）：构建三个二进制 → 起 mock 后端与网关 →
# 交替跑 S0（直连 8080）与 S1（过网关 9000）→ 打印中位数 → 清理。
#
# 用法：
#   bash scripts/local-bench.sh
#   CONNS_LIST="1 4" ROUNDS=2 REQS=2000 bash scripts/local-bench.sh
#   SKIP_BUILD=1 bash scripts/local-bench.sh          # 复用 bin/ 里已编好的
#
# 环境变量：BIN SRV_PORT GW_PORT STATS_PORT CONNS_LIST ROUNDS REQS SLEEP GO
set -u

ROOT=$(cd "$(dirname "$0")/.." && pwd)
BIN=${BIN:-$ROOT/bin}
SRV_PORT=${SRV_PORT:-8080}
GW_PORT=${GW_PORT:-9000}
STATS_PORT=${STATS_PORT:-9100}
CONNS_LIST=${CONNS_LIST:-"1 4 8"}
ROUNDS=${ROUNDS:-3}
REQS=${REQS:-1000}
SLEEP=${SLEEP:-2}

# go 不一定在 PATH 里（本机装在 ~/.local/go/bin），找不到就回退到常见位置。
if [ -z "${GO:-}" ]; then
	if command -v go >/dev/null 2>&1; then
		GO=go
	elif [ -x "$HOME/.local/go/bin/go" ]; then
		GO="$HOME/.local/go/bin/go"
	else
		GO=go
	fi
fi
"$GO" version >/dev/null 2>&1 || {
	echo "找不到可用的 go（可用 GO=/path/to/go 指定）"
	exit 1
}

if [ -z "${SKIP_BUILD:-}" ]; then
	mkdir -p "$BIN" || exit 1
	(
		cd "$ROOT" || exit 1
		"$GO" build -o "$BIN/gw" . &&
			"$GO" build -o "$BIN/bench" ./bench &&
			"$GO" build -o "$BIN/mock" ./mock
	) || {
		echo "构建失败"
		exit 1
	}
fi

TSV=$(mktemp)
: >"$TSV"
PIDS=""
cleanup() {
	# shellcheck disable=SC2086
	[ -n "$PIDS" ] && kill $PIDS 2>/dev/null
	wait 2>/dev/null
	rm -f "$TSV"
}
trap cleanup EXIT INT TERM

"$BIN/mock" -addr "127.0.0.1:${SRV_PORT}" >>/tmp/local-mock.log 2>&1 &
PIDS="$PIDS $!"
"$BIN/gw" -listen "127.0.0.1:${GW_PORT}" -backends "127.0.0.1:${SRV_PORT}" \
	-stats "127.0.0.1:${STATS_PORT}" >>/tmp/local-gw.log 2>&1 &
PIDS="$PIDS $!"
sleep 1

if ! "$BIN/bench" -addr "127.0.0.1:${SRV_PORT}" -conns 1 -reqs 50 -warmup 0 >/dev/null 2>&1; then
	echo "冒烟失败：mock 后端 127.0.0.1:${SRV_PORT} 不通"
	exit 1
fi
if ! "$BIN/bench" -addr "127.0.0.1:${GW_PORT}" -conns 1 -reqs 50 -warmup 0 >/dev/null 2>&1; then
	echo "冒烟失败：网关 127.0.0.1:${GW_PORT} 不通"
	exit 1
fi

echo "# machine: $(uname -m) macOS $(sw_vers -productVersion 2>/dev/null) cpus=$(sysctl -n hw.ncpu 2>/dev/null) reqs=$REQS rounds=$ROUNDS"
echo "# S0=直连 mock:${SRV_PORT}  S1=过网关:${GW_PORT}"
if [ $((ROUNDS % 2)) -eq 0 ]; then
	echo "# 注意：ROUNDS=${ROUNDS} 是偶数，中位数取的是排序后中间偏上的那一轮；建议用奇数（默认 3）"
fi

# field <行> <key>：从 bench 输出里取 qps/p50/p95/p99 的数值（去掉 ms 后缀）。
field() {
	echo "$1" | tr ' ' '\n' | awk -F= -v k="$2" '$1==k { sub(/ms$/, "", $2); print $2 }'
}

for c in $CONNS_LIST; do
	for r in $(seq 1 "$ROUNDS"); do
		out=$("$BIN/bench" -addr "127.0.0.1:${SRV_PORT}" -conns "$c" -reqs "$REQS" 2>&1)
		printf '%s\n' "[c$c r$r S0] $out"
		printf 'c%s-S0\t%s\t%s\t%s\t%s\n' "$c" "$(field "$out" qps)" "$(field "$out" p50)" \
			"$(field "$out" p95)" "$(field "$out" p99)" >>"$TSV"
		sleep "$SLEEP"
		out=$("$BIN/bench" -addr "127.0.0.1:${GW_PORT}" -conns "$c" -reqs "$REQS" 2>&1)
		printf '%s\n' "[c$c r$r S1] $out"
		printf 'c%s-S1\t%s\t%s\t%s\t%s\n' "$c" "$(field "$out" qps)" "$(field "$out" p50)" \
			"$(field "$out" p95)" "$(field "$out" p99)" >>"$TSV"
		sleep "$SLEEP"
	done
done

echo
echo "中位数（QPS / p50 / p95 / p99，单位 ms）："
printf '%-8s %10s %8s %8s %8s\n' 场景 QPS p50 p95 p99
# 中位数：每组按列排序后取中间那一行（轮数为奇数时即中位数）。
median() { # 组名 列号
	awk -F'\t' -v g="$1" -v c="$2" '$1==g {print $c}' "$TSV" |
		sort -n | sed -n "$(((ROUNDS + 1) / 2))p"
}
for g in $(cut -f1 "$TSV" | awk '!seen[$0]++'); do
	printf '%-8s %10s %8s %8s %8s\n' "$g" "$(median "$g" 2)" "$(median "$g" 3)" \
		"$(median "$g" 4)" "$(median "$g" 5)"
done

echo
echo "stats: $(curl -s "127.0.0.1:${STATS_PORT}/stats" 2>/dev/null || echo 'curl 不可用')"
echo
echo "提示：macOS 不是实时系统，同一配置的跨轮抖动可达 30%；看交替跑出来的 S1/S0 比值，"
echo "      别把绝对值当基准。要在 Linux 上跑真正的 C++ 后端对比，用 scripts/run-matrix.sh。"
