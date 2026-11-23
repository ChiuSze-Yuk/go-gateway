#!/usr/bin/env bash
# 双后端端到端验证：两个独立后端实例 + 真网关（不是单后端跑一遍）。
#
# 默认用仓库里的 Go mock 起两个实例；有真的 C++ 服务端时用模板指过去：
#   BACKEND_TPL='./rpc_server 2 {port}' bash scripts/dual-backend-e2e.sh
# （rpc_server 已支持 ./rpc_server [thread_count] [port]，不传端口仍是 8080）
#
# 检查三项：
#   1. leastconn：6 条"只建不发"的长连接 → 两台都要分到（理想 3/3，实测允许 4/2）
#   2. roundrobin：8 条 → 严格 4/4（纯计数，不受拨号耗时影响）
#   3. 摘除：leastconn 下杀掉一台后端 → 连续失败 3 次后 alive=false，
#      之后新建的连接全部落到存活那台
#
# 关于第 1 项的宽松标准：active 的 Add(1) 发生在拨号成功之后，而选择发生在
# 拨号之前（见 backend.go 的已知限制）。用真后端时一次拨号要几百微秒到几毫秒，
# 6 条连接几乎同时到达，于是若干次选择会看到同样的计数，分配结果在 3/3 与 4/2
# 之间摆动。这是设计上有意为之的取舍，不是负载均衡坏了；判据改成"两台都分到，
# 且偏差不超过 2"，仍能抓住真正的问题（冷启动全压第一台 → 6/0）。
set -u

ROOT=$(cd "$(dirname "$0")/.." && pwd)
BIN=${BIN:-$ROOT/bin}
A_PORT=${A_PORT:-8080}
B_PORT=${B_PORT:-8802}
GW_PORT=${GW_PORT:-9000}
STATS_PORT=${STATS_PORT:-9100}
HEALTH=${HEALTH:-1s}
HOLD=${HOLD:-20}
BACKEND_TPL=${BACKEND_TPL:-"$BIN/mock -addr 127.0.0.1:{port}"}

if [ -z "${GO:-}" ]; then
	if command -v go >/dev/null 2>&1; then GO=go
	elif [ -x "$HOME/.local/go/bin/go" ]; then GO="$HOME/.local/go/bin/go"
	else GO=go; fi
fi

if [ -z "${SKIP_BUILD:-}" ]; then
	mkdir -p "$BIN" || exit 1
	(cd "$ROOT" && "$GO" build -o "$BIN/gw" . && "$GO" build -o "$BIN/mock" ./mock) || {
		echo "构建失败（若要用真后端，先编好，再 SKIP_BUILD=1 BACKEND_TPL=... 跑）"
		exit 1
	}
fi

FAILS=0
PIDS=""
cleanup() {
	# shellcheck disable=SC2086
	[ -n "$PIDS" ] && kill $PIDS 2>/dev/null
	wait 2>/dev/null
}
trap cleanup EXIT INT TERM

stats() { curl -s "http://127.0.0.1:${STATS_PORT}/stats"; }
# backends 数组顺序与 -backends 一致，所以按顺序取就是 A、B 两个值。
actives() { stats | grep -o '"active":[0-9]*' | cut -d: -f2 | tr '\n' ' ' | sed 's/ $//'; }
alives() { stats | grep -o '"alive":[a-z]*' | cut -d: -f2 | tr '\n' ' ' | sed 's/ $//'; }
totals() { stats | grep -o '"total":[0-9]*' | cut -d: -f2 | tr '\n' ' ' | sed 's/ $//'; }

check() { # 描述 期望 实际
	if [ "$2" = "$3" ]; then
		echo "  PASS  $1：$3"
	else
		echo "  FAIL  $1：期望 [$2]，实际 [$3]"
		FAILS=$((FAILS + 1))
	fi
}

# check_balanced 描述 期望总数 实际"a b"
# leastconn 的分配受拨号耗时影响（见文件头的说明），所以不要求 3/3，
# 只要求：总和 = 建连数，且两台都分到、偏差 ≤ 2。
check_balanced() {
	local total dev
	total=$(echo "$3" | awk '{print $1 + $2}')
	dev=$(echo "$3" | awk '{d = $1 - $2; if (d < 0) d = -d; print d}')
	if [ "$total" = "$2" ] && [ "$dev" -le 2 ] && [ "$3" != "0 0" ]; then
		echo "  PASS  $1：$3（合计 $2，两台偏差 $dev ≤ 2）"
	else
		echo "  FAIL  $1：期望合计 $2 且两台偏差 ≤ 2，实际 [$3]"
		FAILS=$((FAILS + 1))
	fi
}

wait_http() { # url 最多等 5 秒
	local i=0
	while [ "$i" -lt 50 ]; do
		curl -sf "$1" >/dev/null 2>&1 && return 0
		sleep 0.1
		i=$((i + 1))
	done
	return 1
}

wait_port() { # port 最多等 5 秒；只用于后端（一建即关，mock 无所谓）
	local i=0
	while [ "$i" -lt 50 ]; do
		(exec 3<>/dev/tcp/127.0.0.1/"$1") 2>/dev/null && return 0
		sleep 0.1
		i=$((i + 1))
	done
	return 1
}

port_busy() { (exec 3<>/dev/tcp/127.0.0.1/"$1") 2>/dev/null; }

wait_port_closed() { # port [最多等几秒]
	local i=0
	while [ "$i" -lt $((${2:-5} * 10)) ]; do
		port_busy "$1" || return 0
		sleep 0.1
		i=$((i + 1))
	done
	return 1
}

# 停一台后端并确认端口真的释放。
# 为什么不能只 kill 就完事：如果 pid 指错了（比如打到 sh 壳上），后端会变成孤儿
# 继续活着，后面的"重启 B 并自动恢复"就会绑不上端口却因为旧进程还在而假 PASS。
kill_backend() { # pid port 描述
	kill "$1" 2>/dev/null
	if wait_port_closed "$2" 5; then
		echo "  （已停 $3 pid=$1，端口 $2 已释放）"
		return 0
	fi
	echo "  FAIL  $3（pid=$1）5 秒内没退出，端口 $2 仍被占用"
	FAILS=$((FAILS + 1))
	kill -9 "$1" 2>/dev/null
	wait_port_closed "$2" 3 || echo "  FAIL  kill -9 之后端口 $2 仍被占用"
	return 1
}

start_backend() { # port
	local cmd=${BACKEND_TPL//\{port\}/$1}
	# 一定要 exec：Ubuntu 的 /bin/sh（dash）执行 `sh -c "cmd"` 时会给 cmd 再 fork
	# 一个子进程，$! 拿到的是那个壳的 pid。kill 壳 -> 后端变孤儿继续占端口。
	sh -c "exec $cmd" >>"/tmp/e2e-backend-$1.log" 2>&1 &
	LAST_PID=$!
	PIDS="$PIDS $LAST_PID"
	wait_port "$1" || {
		echo "后端 $1 没起来，见 /tmp/e2e-backend-$1.log"
		exit 1
	}
}

GW_PID=""
start_gw() { # lb
	[ -n "$GW_PID" ] && kill "$GW_PID" 2>/dev/null && sleep 0.3
	"$BIN/gw" -listen "127.0.0.1:${GW_PORT}" \
		-backends "127.0.0.1:${A_PORT},127.0.0.1:${B_PORT}" \
		-lb "$1" -health-interval "$HEALTH" -stats "127.0.0.1:${STATS_PORT}" \
		>>/tmp/e2e-gw.log 2>&1 &
	GW_PID=$!
	PIDS="$PIDS $GW_PID"
	wait_http "http://127.0.0.1:${STATS_PORT}/stats" || {
		echo "网关没起来，见 /tmp/e2e-gw.log"
		exit 1
	}
}

HOLD_PID=""
hold() { # n：用 python3 建立 n 条连接并挂住，不发任何数据
	# 为什么要 python：bash 的 /dev/tcp 连完要 sleep，kill 掉子 shell 后 sleep 子进程
	# 仍持有 fd，连接不会断（实测会把下一组的 active 计数污染成 3/3）。
	# 这里只用它持住 socket，不跑任何请求，所以与"Python 压测被 GIL 拖慢"无关。
	command -v python3 >/dev/null 2>&1 || {
		echo "需要 python3 来持住长连接（仅测试脚本用）"
		exit 1
	}
	python3 -c '
import socket, sys, time
port = int(sys.argv[1]); n = int(sys.argv[2])
socks = [socket.create_connection(("127.0.0.1", port)) for _ in range(n)]
time.sleep(float(sys.argv[3]))
' "${GW_PORT}" "$1" "$HOLD" >/dev/null 2>&1 &
	HOLD_PID=$!
	disown "$HOLD_PID" 2>/dev/null || true # 免得 kill 时 bash 打印 "Killed: 9"
	sleep 1
}

release() {
	[ -n "$HOLD_PID" ] && kill -9 "$HOLD_PID" 2>/dev/null
	HOLD_PID=""
	# 等 active 归零，避免上一组的连接串到下一组
	local i=0
	while [ "$i" -lt 30 ]; do
		[ "$(actives)" = "0 0" ] && return 0
		sleep 0.1
		i=$((i + 1))
	done
	echo "  警告：释放后 active 未归零（$(actives)）"
}

echo "== 启动两个后端：127.0.0.1:${A_PORT} / 127.0.0.1:${B_PORT}"
echo "   模板：$BACKEND_TPL"
# 前置检查：上一次没清干净的进程会让后端静默绑不上端口（日志里只有一行 bind 失败），
# 然后整套检查都在测旧进程，结果看起来"跑完了"其实无效。
for p in "$A_PORT" "$B_PORT" "$GW_PORT" "$STATS_PORT"; do
	if port_busy "$p"; then
		echo "端口 $p 已被占用：先清掉残留进程再跑"
		echo "  排查：sudo ss -ltnp | grep -E ':(${A_PORT}|${B_PORT}|${GW_PORT}|${STATS_PORT})\\b'"
		exit 1
	fi
done
: >/tmp/e2e-gw.log
start_backend "$A_PORT"
A_PID=$LAST_PID
start_backend "$B_PORT"
B_PID=$LAST_PID

wait_alive() { # 期望的 alive 串，如 "true false"，最多等 10 秒
	local i=0
	while [ "$i" -lt 100 ]; do
		[ "$(alives)" = "$1" ] && return 0
		sleep 0.1
		i=$((i + 1))
	done
	return 1
}

echo
echo "== 1) leastconn：6 条长连接 → 两台都要分到（理想 3/3）"
start_gw leastconn
hold 6
check_balanced "leastconn active" 6 "$(actives)"
release

echo
echo "== 2) roundrobin：8 条长连接 → 期望 4/4"
start_gw roundrobin
hold 8
check "roundrobin active" "4 4" "$(actives)"
release

echo
echo "== 3) 摘除与恢复：leastconn 下杀掉后端 B（127.0.0.1:${B_PORT}）"
start_gw leastconn
hold 4
check_balanced "摘除前 active" 4 "$(actives)"
kill_backend "$B_PID" "$B_PORT" "后端 B"
release
wait_alive "true false"
check "连续失败 3 次后摘除 B" "true false" "$(alives)"
hold 4
check "新连接全落到 A" "4 0" "$(actives)"
release

echo "   重启 B，等它连续成功 2 次后自动恢复"
start_backend "$B_PORT"
B_PID=$LAST_PID
wait_alive "true true"
check "恢复后重新存活" "true true" "$(alives)"
hold 2
check "恢复后重新参与分配" "1 1" "$(actives)"
release

echo
echo "== /stats 最终快照"
stats
echo
echo "== 后端累计连接数（total，A B）：$(totals)"

echo
if [ "$FAILS" -eq 0 ]; then
	echo "全部检查通过"
	exit 0
fi
echo "$FAILS 项检查失败"
exit 1
