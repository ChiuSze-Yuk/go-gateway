#!/usr/bin/env bash
# S0（直连后端）与 S1（过网关）交替跑，默认 1/4/8 三档并发 × 3 轮，对应 README 的压测表；
# CONNS_LIST=4 ROUNDS=1 就是只跑单点。每连接默认 1000 计时请求 + 200 预热，低于饱和点。
# 每组额外打印 rpc / gw / bench 的平均核数（/proc/<pid>/stat 差值，比 top 采样稳）。
# 只输出原始数字，不取中位数、不挑最好的一轮。
# 环境变量：
#   CONNS_LIST  并发档位，默认 "1 4 8"
#   ROUNDS      每档轮数，默认 3
#   REQS        每连接计时请求数，默认 1000
#   WARMUP      每连接预热请求数，默认 200
#   GWDIR       工作目录（bench 二进制所在），默认 $HOME/gw
#   BENCH       压测客户端路径，默认 ./bench_linux（本地调试可指向 bin/bench）
#   RPID / GPID 后端与网关 pid（默认读 /tmp/rpc.pid、/tmp/gw.pid，再退回 pgrep）
#   S0_ADDR / S1_ADDR / STATS_ADDR  默认 127.0.0.1:8080 / 127.0.0.1:9000 / 127.0.0.1:9100
set -u
# 目录不写死 /root：普通用户（ubuntu/lighthouse）也能直接跑。
cd "${GWDIR:-$HOME/gw}" || exit 1

OUT=${OUT:-/tmp/matrix.txt}
CLK=$(getconf CLK_TCK 2>/dev/null || echo 100)
CONNS_LIST=${CONNS_LIST:-"1 4 8"}
ROUNDS=${ROUNDS:-3}
REQS=${REQS:-1000}
WARMUP=${WARMUP:-200}
BENCH=${BENCH:-./bench_linux}
S0_ADDR=${S0_ADDR:-127.0.0.1:8080}
S1_ADDR=${S1_ADDR:-127.0.0.1:9000}
STATS_ADDR=${STATS_ADDR:-127.0.0.1:9100}
TIMEFORMAT='@@BENCH@@ %R %U %S'

log() { echo "$*" | tee -a "$OUT"; }

pick_pid() { # $1=pid 文件 $2=pgrep 模式
  if [ -r "$1" ] && kill -0 "$(cat "$1")" 2>/dev/null; then
    cat "$1"
    return
  fi
  pgrep -f "$2" | head -1
}

ticks() { awk '{print $14+$15}' "/proc/$1/stat" 2>/dev/null || echo 0; }

core() { # $1=ticks 差 $2=墙钟秒
  awk -v d="$1" -v h="$CLK" -v w="$2" 'BEGIN { if (w <= 0) { print "0.00"; exit } printf "%.2f", d / h / w }'
}

benchcore() { # $1=real $2=user $3=sys
  awk -v r="$1" -v u="$2" -v s="$3" 'BEGIN { if (r <= 0) { print "0.00"; exit } printf "%.2f", (u + s) / r }'
}

now() { # 秒 + 小数；macOS 的 date 不认 %N，退回 python3
  local t
  t=$(date +%s.%N 2>/dev/null)
  if [ "${t%N}" = "$t" ]; then
    echo "$t"
  elif command -v python3 >/dev/null 2>&1; then
    python3 -c 'import time; print("%.6f" % time.time())'
  else
    date +%s
  fi
}

RPID=${RPID:-$(pick_pid /tmp/rpc.pid 'rpc_server')}
GPID=${GPID:-$(pick_pid /tmp/gw.pid 'gw_linux')}
CORES=$(nproc 2>/dev/null || sysctl -n hw.ncpu 2>/dev/null || echo '?')
MEM=$(free -m 2>/dev/null | awk 'NR==2{print $2"MB"}')
NOW=$(date -Is 2>/dev/null || date) # macOS 的 date 不认 -Is
echo "# date=$NOW arch=$(uname -m) cores=$CORES kernel=$(uname -r) mem=${MEM:-?}" | tee "$OUT"
log "# clk_tck=$CLK rpc_pid=${RPID:-空} gw_pid=${GPID:-空}"
log "# load: conns=[$CONNS_LIST] reqs=$REQS warmup=${WARMUP}（每连接）rounds=$ROUNDS"
if [ -z "$RPID" ] || [ -z "$GPID" ]; then
  log "!! 进程没起来；先启动后端和网关（runbook Step 4/5）"
  exit 1
fi
if [ ! -x "$BENCH" ]; then
  log "!! 缺少可执行文件 ${BENCH}（或没有 +x 权限）"
  exit 1
fi

run() { # $1=标签 $2=地址 $3=并发数
  local label=$1 addr=$2 conns=$3 r0 g0 r1 g1 t0 t1 rc wall bw bu bs
  local bo=/tmp/.bo.$$ bt=/tmp/.bt.$$
  r0=$(ticks "$RPID")
  g0=$(ticks "$GPID")
  t0=$(now)
  { time "$BENCH" -addr "$addr" -conns "$conns" -reqs "$REQS" -warmup "$WARMUP" >"$bo" 2>&1; } 2>"$bt"
  rc=$?
  t1=$(now)
  r1=$(ticks "$RPID")
  g1=$(ticks "$GPID")
  wall=$(awk -v a="$t0" -v b="$t1" 'BEGIN { printf "%.3f", b - a }')
  read -r bw bu bs < <(grep '@@BENCH@@' "$bt" | tail -1 | sed 's/@@BENCH@@//')
  log "[$label] $(tr '\n' ' ' <"$bo")"
  log "[$label] rc=$rc run_wall=${wall}s cpu_core: rpc=$(core "$((r1 - r0))" "$wall") gw=$(core "$((g1 - g0))" "$wall") bench=$(benchcore "${bw:-0}" "${bu:-0}" "${bs:-0}")"
  rm -f "$bo" "$bt"
}

for conns in $CONNS_LIST; do
  for round in $(seq 1 "$ROUNDS"); do
    log "=== c$conns round ${round} / S0 直连 $S0_ADDR ==="
    run "c${conns}-r${round}-S0" "$S0_ADDR" "$conns"
    sleep 3
    log "=== c$conns round ${round} / S1 过网关 $S1_ADDR ==="
    run "c${conns}-r${round}-S1" "$S1_ADDR" "$conns"
    sleep 3
  done
done

log "# stats: $(curl -s "$STATS_ADDR/stats" 2>/dev/null || echo 'curl 不可用')"
log "# done $(date -Is 2>/dev/null || date)"
echo
echo "原始数据已写入 $OUT"
