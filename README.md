# Go 版连接级 RPC 网关

[![ci](https://github.com/ChiuSze-Yuk/go-gateway/actions/workflows/ci.yml/badge.svg)](https://github.com/ChiuSze-Yuk/go-gateway/actions/workflows/ci.yml)

一个**协议无感**的 TCP 连接级网关：为后端的 C++ RPC 服务端（epoll ET + 线程池）
提供负载均衡、健康检查、统计与优雅关闭。网关只搬字节，不解析 JSON-RPC。

```
客户端 ──TCP──> 网关 :9000 ──按策略选后端──> 后端 A :8080
                                    └──────> 后端 B :8802（双后端端到端验证见下文）
```

## 快速开始

```bash
go build -o gw .             # 网关
go build -o bench ./bench    # 压测客户端

./gw -listen :9000 \
     -backends 127.0.0.1:8080 \
     -lb roundrobin \
     -stats 127.0.0.1:9100

curl -s 127.0.0.1:9100/stats
```

| 参数 | 默认 | 说明 |
|---|---|---|
| `-listen` | `:9000` | 网关监听地址（裸 TCP，不是 HTTP） |
| `-backends` | 必填 | 逗号分隔，如 `127.0.0.1:8080,127.0.0.1:8802` |
| `-lb` | `roundrobin` | `roundrobin` 或 `leastconn` |
| `-dial-timeout` | `2s` | 拨后端超时 |
| `-idle-timeout` | `60s` | 连接空闲超时（两个方向都连续 idle 该时长才关） |
| `-health-interval` | `2s` | 健康检查间隔 |
| `-grace` | `10s` | 优雅关闭宽限期，到期强关剩余连接 |
| `-stats` | 空（关闭） | `/stats` 监听地址，独立端口 |
| `-pprof` | 空（关闭） | pprof 监听地址，独立端口 |

`/stats` 输出（字段名固定）：

```json
{"uptime_seconds":166,"listen":"127.0.0.1:9000","lb":"roundrobin",
 "accepted_total":41,"active_conns":0,"rejected_no_backend_total":0,
 "dial_fail_total":0,"force_closed_total":0,
 "backends":[{"addr":"127.0.0.1:8080","alive":true,"active":0,"total":41,"fails":0}]}
```

**没有 qps / latency / p99 字段**，这是刻意的：网关不解析协议，看不到"一条连接里跑了几个
请求"，也就无从计算 QPS 与延迟。这两项只能由压测客户端给出——那才是唯一诚实的来源。

## 模块

| 文件 | 职责 |
|---|---|
| `main.go` | 参数解析、装配、信号与关闭编排 |
| `gateway.go` | Accept 循环、每连接一个 goroutine、选后端、拨号、连接级统计 |
| `proxy.go` | 双向转发、半关闭、空闲超时 |
| `backend.go` | 后端结构体、`roundrobin` / `leastconn` 选择 |
| `health.go` | 主动探测（真发一次 `math.add`），连续失败摘除 / 连续成功恢复 |
| `shutdown.go` | 连接表、强制关闭、优雅关闭四步 |
| `stats.go` | `/stats` 快照（独立 mux，避免泄露 pprof） |
| `bench/main.go` | Go 压测客户端（每连接一个 goroutine、连接内串行） |
| `mock/main.go` | 同协议 mock 后端（回 `params` 之和），协议上忠实：错误码、1 MiB 上限、超限关连接；`-mutate` 可注入缺陷 |
| `*_test.go` | 网关单元测试：LB 语义、半关闭/空闲超时、健康摘除恢复、优雅关闭、`/stats` 快照 |
| `prototest/` | 协议一致性套件（原始字节层面），一套用例同时打 mock 与真 C++ 后端 |
| `prototest/CASES.md` | 用例清单：20 条候选的采纳/丢弃理由、覆盖矩阵、与规范的偏离 |
| `scripts/run-matrix.sh` | 服务器侧交替矩阵脚本（S0/S1 各 3 轮 + 进程级 CPU 归属） |
| `scripts/local-bench.sh` | 本地一键压测（自动构建 → 起 mock 与网关 → 矩阵 → 中位数 → 清理） |
| `scripts/dual-backend-e2e.sh` | 双后端端到端检查（分配、摘除、恢复，逐项 PASS/FAIL，跑完自己清理） |
| `scripts/mutation-check.sh` | 变异检查：向 mock 注入 3 种缺陷，确认协议套件都能抓到 |
| `scripts/check-all.sh` | 本地一键全检（格式→静态→单测→竞态→变异→交叉编译→脚本语法） |
| `.github/workflows/ci.yml` | CI：把 `check-all.sh` 的步骤搬到流水线上 |

## 测试与质量

三层，各管一件事，不混在一起：

| 层 | 位置 | 管什么 | 怎么跑 |
|---|---|---|---|
| 单元测试 | `*_test.go` | 网关自身逻辑（LB 语义、半关闭、健康状态机、优雅关闭、stats 快照） | `go test . -count=1` |
| 协议一致性 | `prototest/` | 线上字节行为（分帧、错误码、id 回显、1 MiB 上限） | `go test ./prototest -count=1` |
| 端到端 | `scripts/dual-backend-e2e.sh` | 真实进程编排（分配、摘除、恢复、连接表回收） | `bash scripts/dual-backend-e2e.sh` |

一条命令全跑：`scripts/check-all.sh`（约 1 分钟，含竞态检测与变异检查）。
**逐条命令级的执行步骤（含登入服务器、传包、清理）见 [`docs/test-runbook.md`](docs/test-runbook.md)。**

### 单元测试覆盖了什么

全套 26 个测试函数，下面挑「和具体缺陷最接近」的 15 条列出来，其余是同一批代码的补充分支：

| 用例 | 守的是什么坑 |
|---|---|
| `TestPickRoundRobinSkipsDead` | 摘除的后端必须被跳过，且游标继续前进（不能原地打转） |
| `TestPickLeastConnTieBreaksEvenly` | 冷启动 `active` 全为 0 时，若直接取最小值就会永远压第一个后端 |
| `TestPickLeastConnSkipsDeadEvenIfIdlest` | leastconn 不能绕过健康状态去选一个「最闲的死人」 |
| `TestPipeHalfCloseKeepsData` | 对端 EOF 只能半关闭写方向，已写入的数据必须完整送达 |
| `TestPipeIdleTimeoutClosesBoth` | 空闲超时若只 return 不关对端，实际释放时间翻倍 |
| `TestPipeWriteErrorClosesBoth` | 写失败必须两端一起关，否则另一方向的 goroutine 永远挂着 |
| `TestProxyPropagatesHalfCloseThenReturns` | 客户端走了只传半关闭，不替后端决定关不关连接 |
| `TestProbeRejectsBadResponses` | 探测的五项校验（换行/JSON/jsonrpc/id/result）逐项生效 |
| `TestProbeTimesOutOnSilentBackend` | 后端假死（能连不回包）时，探测器不能自己永久阻塞 |
| `TestCheckOneDropAndRecover` | 连续 3 次失败摘除、连续 2 次成功恢复（1 次就恢复会 flapping） |
| `TestCheckOneFailureCounterResetsOnSuccess` | 失败与成功交替时失败计数必须清零，否则会累积成误摘除 |
| `TestGracefulShutdownDrainsWithinGrace` | 宽限期内自然结束的连接不该被强关（`force_closed` 保持 0） |
| `TestGracefulShutdownForceClosesAfterGrace` | 长连接等不完，宽限期到必须强关并计数 |
| `TestServeReturnsNilWhenQuitting` | 主动退出时 `serve` 返回 nil，退出码不能被打成 1 |
| `TestServeStatsDoesNotExposePprof` | `/stats` 端口回到 404 上，绝不能顺带暴露 `/debug/pprof/` |

### 协议套件为什么能同时打两个实现

`mock` 不是随手写的假后端：它的错误码分类（结构错 `-32600` / 参数错 `-32602` /
未知方法 `-32601` / 解析错 `-32700`）、1 MiB 单行上限、超限后关连接，都对齐 C++ 侧
（`validate_request` + `wire_test.py` 的 9 项 wire 用例）。每条用例的采纳/丢弃理由见
[`prototest/CASES.md`](prototest/CASES.md)——20 条候选里有 6 条「决定不写」，理由都留着。

```bash
go test ./prototest -count=1                          # 打 mock 子进程
RPC_ADDR=127.0.0.1:8080 go test ./prototest -count=1  # 打真 C++ 后端
```

**为什么值得这么做**：性能结论全部建立在 mock 之上。如果替身在协议上不忠实，
那么「过网关慢 2 倍」这类结论也可能只是替身的行为差异。让同一套断言同时约束替身与真身，
是对替身可信度的显式检查——而不是相信它是忠实的。

云机上通常不装 Go，测试二进制可以本地交叉编译后带过去：

```bash
GOOS=linux GOARCH=amd64 go test -c -o /tmp/dist/prototest_linux ./prototest
RPC_ADDR=127.0.0.1:8080 ./prototest_linux -test.v    # 设置了 RPC_ADDR 就不起 mock、不调 go
```

### 变异检查：用例有杀伤力吗

用例全绿只证明「当前实现与用例一致」，不证明「用例能抓到缺陷」。一个写错的期望值、
一条恒真的断言，同样会显示 PASS。这里用故意写坏的替身反向验证：

```bash
scripts/mutation-check.sh
# 基线（无注入）        → 必须通过
# mutate=id    不回显 id → 5 条用例变红
# mutate=sticky 粘包只回第一条 → 2 条变红
# mutate=nonl  响应缺 \n → 7 条变红
```

三种缺陷全部被抓到，才说明这批用例真的在做事。

### 与规范的两处偏离（写进用例，不装作没看见）

1. **不支持通知**：缺 `id` 的请求按结构非法处理，回 `-32600` 而不是「静默执行、不回包」。
2. **params 只能是数组**：具名参数（object 形式）回 `-32600`。

这两条是实现的明确选择（`validate_request` 里写死的），用例断言的是「实现声明的行为」。
真正的风险不是偏离规范，而是**偏离了却没人知道**——所以它们必须进用例注释和这份文档。


## 关键取舍（每条都附"为什么不是另一种写法"）

1. **协议无感，不做请求级解析**。好处是任何换行分帧的协议都能过；代价是拿不到 QPS 与
   延迟，`/stats` 只能报连接级指标。要换 QPS 就得解析请求边界，一解析就得跟着协议演进，
   网关立刻变成最脆的一环。
2. **没有可用后端时直接关连接，不伪造错误响应**。硬编一个 JSON-RPC `-32603` 会让客户端
   误以为"请求已被处理过"，而它其实从没到达后端。关连接让客户端自己感知失败，更诚实。
3. **`active` 在拨号成功后才 `Add(1)`**。若在选后端之前加，拨号失败就必须记得 `Add(-1)`，
   漏一处就是永久泄漏的计数——比"拨号中的连接不计入 leastconn"这个短暂不均危险得多。
   leastconn 平局时复用 roundrobin 游标打散，否则冷启动时所有后端 `active=0`，流量全压第一个。
4. **空闲超时要每轮 `Read` 前重设 deadline**。只建连时设一次的话，连接会在建立后硬性
   `idle` 秒被砍断，长连接根本活不过一分钟。一侧超时必须两端一起关，否则实际释放时间
   变成 `2×idle`。
5. **`EOF` 只半关闭本方向写**（`CloseWrite`），另一方向继续把剩余数据送完；只有读/写错误
   与空闲超时才两端全关。这是"半关闭正确"的全部要点。
6. **`/stats` 用独立 `http.NewServeMux`**，绝不用 `ListenAndServe(addr, nil)`。`nil` 就是
   `http.DefaultServeMux`，而 `import _ "net/http/pprof"` 正把 `/debug/pprof/` 注册在它
   上面——那样统计端口会连带暴露一个能 dump 全部 goroutine 栈的后门。
7. **优雅关闭不是"等所有连接自然结束"**。连接级代理是长连接，可能存活数小时，等不完；
   正确顺序是：关 listener → 等 serve 退出（保证不再 `wg.Add`）→ 停健康检查 → 宽限窗口内
   照常服务 → 到期强关剩余连接。第二次信号立即强关并 `os.Exit(1)`。
8. **健康探测发真实请求并五项校验**（`\n` 结尾一行 → 可 JSON 解析 → `jsonrpc=="2.0"` →
   `id` 匹配 → `result==3`）。只做 `Dial` 会把"端口还在但进程假死"判成健康。连续失败 3 次
   摘除、连续成功 2 次恢复，避免抖动导致 flapping。

## 压测

### 环境与方法

- 服务器：腾讯云 2 核 / 2 GiB / Ubuntu 26.04（kernel 7.0.0），后端、网关、客户端**同机**，
  全程走 `127.0.0.1`，不受公网带宽干扰。
- 后端：配套 C++ 服务端 `./rpc_server 2`（1 个 reactor 线程 + 2 个 worker，`RPC_VERBOSE` 关闭），
  监听 `0.0.0.0:8080`。
- 客户端：`bench`（Go），**连接内严格串行**（不开 pipelining），每连接预热 200 条后计时。
- 两个场景**交替**执行，各 3 轮，轮间 `sleep 3`：`S0` 直连 `127.0.0.1:8080`；`S1` 经网关
  `127.0.0.1:9000` → 后端。交替是为了让 page cache、降频、后台抖动均摊到两边，而不是把
  先跑的那一方算成"慢"。
- 下表为 **3 轮中位数**；QPS 用墙钟（全体首条发出到末条收完），百分位为所有样本合并排序后
  取最近秩 `ceil(p/100*n)`。

### 结果

| 场景 | conns | QPS | p50 | p95 | p99 |
|---|---:|---:|---:|---:|---:|
| S0 直连 | 1 | 15,449 | 0.06 ms | 0.11 ms | 0.13 ms |
| S1 过网关 | 1 | 8,505 | 0.12 ms | 0.15 ms | 0.18 ms |
| S0 直连 | 4 | 39,396 | 0.07 ms | 0.20 ms | 0.49 ms |
| S1 过网关 | 4 | 19,396 | 0.19 ms | 0.34 ms | 0.42 ms |
| S0 直连 | 8 | 44,267 | 0.11 ms | 0.39 ms | 1.03 ms |
| S1 过网关 | 8 | 24,275 | 0.31 ms | 0.57 ms | 0.86 ms |

6 个配置点（3 档并发 × 2 场景）各跑 3 轮，共 18 次运行、**78,000 条计时请求，err 全为 0**
（每轮每场景 1,000 + 4×1,000 + 8×1,000 = 13,000 条）；`/stats` 收尾时 `dial_fail_total=0`、
`rejected_no_backend_total=0`、`active_conns=0`。

进程级 CPU（4 连接那轮，单位"核"，`/proc/<pid>/stat` 的 `utime+stime` 差值）：

| 场景 | rpc_server | 网关 | 客户端 bench | 合计 |
|---|---:|---:|---:|---:|
| S0 | 0.93 | — | 0.74 | 1.67 / 2 |
| S1 | 0.50 | 0.62 | 0.50 | 1.62 / 2 |

CPU 一列在另一轮独立测量里复核过（1/2/4 连接、每连接 2000 请求）：S0 档网关恒为 `0.00`（没有流量经过它），
S1 档网关 `0.42 / 0.58 / 0.66` 核、后端 `0.36 / 0.48 / 0.53` 核——与上表同一量级，且**网关始终没有比后端更吃 CPU**。
（附带一条排障经验：若 S1 档的网关也显示 `0.00`，先怀疑 `/proc/<pid>/stat` 读错了 pid，而不是"网关开销可忽略"。）

### 结论

- **一跳的代价（1 连接、无争抢）：p50 +0.04~0.06 ms，吞吐降到 55~60%。** 这是最干净的一个数——
  单连接时网关上只有两条转发 goroutine，调度争抢最小。
- **每请求 CPU 成本约翻倍：42 µs → 84 µs**（`合计核数 / QPS`）。多出来的是每条连接多一次
  `read`+`write` 与两轮 goroutine 唤醒/调度。2 核机上 CPU 是硬边界，所以"吞吐比 0.49~0.55"
  与"每请求 CPU 翻倍"是同一件事的两种说法。
- **并发升高后延迟代价被争抢放大**：4 连接 +0.12 ms、8 连接 +0.20 ms（p50）。
  注意 S0 自己在 8 连接时 p99 已从 0.49 ms 涨到 1.03 ms（三轮 0.77/1.03/1.31，波动极大），
  说明此时两边都接近 CPU 饱和，尾部由调度排队主导。
- **p99 不能用来证明"网关让尾延迟变差"**：实测 S1 的 p99 在 4/8 连接下反而**低于** S0
  （0.42 vs 0.49、0.86 vs 1.03）。这不代表网关"优化了尾延迟"，而是 S0 的尾部本身噪声极大
  （跨轮 0.17~1.31 ms），两者在该量级不可区分。能写的只有：本轮未观测到网关使 p99 变差。
- **别拿配套 C++ 服务端 README 里的 84k req/s 当参照**：那是 pipeline（64 连接连发不等回）
  的数字，与本次"连接内串行"不是同一模型；同一份 README 的 keep-alive 是 11.6k，且客户端是
  Python（GIL 会先成为瓶颈）。换 Go 客户端后 S0 到 39k 是客户端变轻的结果，不是网关的功劳。

### 复现

```bash
# 服务器上（后端与网关已启动，pid 分别写在 /tmp/rpc.pid、/tmp/gw.pid）
GWDIR=~/gw bash scripts/run-matrix.sh            # 默认 CONNS_LIST="1 4 8" ROUNDS=3，就是上面这张表
CONNS_LIST=4 ROUNDS=1 GWDIR=~/gw bash scripts/run-matrix.sh   # 只想快速跑单点
# 原始输出在 /tmp/matrix.txt（OUT=... 可改），一行一组，含并发、QPS、百分位、cpu_core 归属
```

脚本自动交替跑 S0/S1，并输出每个进程的 `cpu_core` 归属——不用 `top` 采样，因为
4×1000 在这台机上只跑 0.1~0.3 秒，`top -b -n 2 -d 1` 大概率抓不到有效样本。
其它可覆盖项：`REQS`/`WARMUP`（每连接请求数/预热数）、`BENCH`（客户端路径）、
`S0_ADDR`/`S1_ADDR`/`STATS_ADDR`（地址），本地调试也可以 `RPID=`/`GPID=` 直接指定 pid。

## 本地压测（macOS，不用 Docker）

配套 C++ 后端依赖 `sys/epoll.h`，macOS 编不出来；早先的 Python mock 又被 GIL 拖成瓶颈，
会得出"过网关比直连还快"的假结论。所以仓库里带了一个**同协议的 Go mock 后端**
（`mock/main.go`，回 `params` 之和，正好满足健康检查要 3、bench 要 42），一条命令跑完：

```bash
bash scripts/local-bench.sh                                  # 默认 1/4/8 连接 × 3 轮 × 1000 请求
CONNS_LIST="1 4" ROUNDS=5 REQS=2000 bash scripts/local-bench.sh   # 自定义
SKIP_BUILD=1 bash scripts/local-bench.sh                     # 复用 bin/ 下的二进制
```

脚本做的事：构建 `gw`/`bench`/`mock` → 先冒烟（各打 50 条，不通就直接报错退出）→
交替跑 S0（直连 8080）与 S1（过网关 9000）→ 打印每轮原始行 + 各组中位数 → 收尾打 `/stats`
→ `trap` 清理进程。产物落在 `bin/`，日志在 `/tmp/local-mock.log`、`/tmp/local-gw.log`。

本机（Intel x86_64 / macOS 15.7.3 / 8 线程）实测，`bash scripts/local-bench.sh` 默认参数
（1/4/8 连接 × 3 轮 × 1000 请求）跑出来的 3 轮中位数：

| 场景 | conns | QPS | p50 | p95 | p99 | S1/S0 |
|---|---:|---:|---:|---:|---:|---:|
| S0 直连 | 1 | 13,644 | 0.07 ms | 0.11 ms | 0.18 ms | |
| S1 过网关 | 1 | 7,774 | 0.12 ms | 0.17 ms | 0.24 ms | 0.57 |
| S0 直连 | 4 | 36,989 | 0.10 ms | 0.17 ms | 0.22 ms | |
| S1 过网关 | 4 | 17,629 | 0.20 ms | 0.39 ms | 0.70 ms | 0.48 |
| S0 直连 | 8 | 35,747 | 0.19 ms | 0.45 ms | 0.78 ms | |
| S1 过网关 | 8 | 21,669 | 0.31 ms | 0.61 ms | 1.09 ms | 0.61 |

18 次运行、共 78,000 条计时请求 `err=0`（算法同上：3 轮 × 2 场景 × 13,000）。
读这张表要注意四点：

- **比值可复现，绝对值不可比**：本机 8 线程，单连接 S0 只有 13.6k，仍低于云上 2 核的
  15.4k（macOS socket 栈 + Intel 老核 + 客户端同机）；而 8 连接时 S0 只有 35.7k，**比 4 连接
  的 37.0k 还低**——云上同一档还能从 39.4k 涨到 44.3k。本机在 8 条连接时就已内耗，不是网关的问题。
- **S1/S0 落在 0.48~0.61**，与云上 0.49~0.55 是同一区间：说明"多一跳就砍掉近一半吞吐"
  是可复现的结论，不是某一台机器的偶然。这一版表格重测过两遍，比值稳定、绝对 QPS 不稳定。
- **延迟差比吞吐比更稳**：p50 分别 +0.05 / +0.10 / +0.12 ms，跨轮波动远小于 QPS。
  要写"网关开销是多少"，用延迟差；要写"吞吐代价"，必须交代机器是否是 CPU 边界。
- macOS 不是实时系统，同配置跨轮差可达 2~3 倍（本机 c1 的 S0 三轮 14.4k / 13.6k / 6.2k）。
  所以脚本默认 3 轮取中位数；**同一台机器上被其它程序占用时，绝对值会整体腰斩**——早先
  机器忙时跑出过 S0 7.7k，这一版是在空闲时重测的。跑的时候别开着编译、录屏或视频会议。

要与**真的 C++ 后端**对比，只能在 Linux 上跑，用 `scripts/run-matrix.sh`（见上节）。

## 双后端端到端（LB / 摘除 / 恢复）

单后端只能证明"能转发"，证明不了负载均衡与健康检查真的在工作。这一节用**两个独立后端
实例 + 真网关**把这部分变成一条可复现的检查：

```bash
bash scripts/dual-backend-e2e.sh
# 有真的 C++ 服务端时（已支持第二个参数指定端口）：
SKIP_BUILD=1 BACKEND_TPL='./rpc_server 2 {port}' bash scripts/dual-backend-e2e.sh
```

脚本先起 A=`127.0.0.1:8080`、B=`127.0.0.1:8802` 两个实例，然后每组都**重启网关**再测
（避免上一组残留连接污染 `active`）。本机实测输出，全 7 项 PASS：

| 检查 | 期望 | 实测 |
|---|---|---|
| leastconn，6 条只建不发的长连接 | 3 / 3（两台都分到，偏差 ≤ 2） | 3 / 3 |
| roundrobin，8 条长连接 | 4 / 4 | 4 / 4 |
| leastconn，4 条长连接（摘除前） | 2 / 2（两台都分到，偏差 ≤ 2） | 2 / 2 |
| `kill` 掉 B（检查间隔 1s、连续失败 3 次摘除） | `alive=[true false]` | 一致 |
| 摘除后新建 4 条 | 4 / 0（全部落 A） | 4 / 0 |
| 重启 B（连续成功 2 次恢复） | `alive=[true true]` | 一致 |
| 恢复后新建 2 条 | 1 / 1 | 1 / 1 |

leastconn 两项用「合计正确 + 两台偏差 ≤ 2」而不是严格 3/3、2/2：`active` 的 `Add(1)`
发生在拨号成功之后、而选择发生在拨号之前（见 `backend.go` 的已知限制），换成真 C++
后端后一次拨号要几百微秒，6 条连接几乎同时到达，分配会在 3/3 与 4/2 之间摆动。
roundrobin 是纯计数、不依赖拨号耗时，所以仍按严格 4/4 判。

收尾 `/stats`：`accepted_total=10, active_conns=0, dial_fail_total=0, force_closed_total=0`，
后端 `total` 为 `7 / 3`（与各阶段实际分配次数吻合）。三个数字能对上，说明连接表没有泄漏。

**为了让"两个真实例"成立，配套 C++ 服务端加了一个可选端口参数**：

```bash
./rpc_server            # 默认 8080，行为与之前完全一致
./rpc_server 2 8802     # 2 个 worker，监听 8802
```

改动只在 `main()` 的启动参数解析（`kPort` 保留为默认值），请求处理路径一行未动，
所以不影响上一节"直连 vs 过网关"的任何数字。

诚实说明验证到哪一步：这台 Mac 没有 `sys/epoll.h`，C++ 改动是用 **epoll 桩 +
`-fsyntax-only`** 验的——`-Wall -Wextra` 零告警；六种参数逐一对过
（`4`、`4 8802`、`4 99999`、`4 8802 extra`、`0`、`4 abc`，后四种按预期打用法并 `exit 1`）；
再让桩假装 epoll 可用，确认两个实例真的同时 bind 了 `8080` 与 `8802`（`lsof` 可见）。
**用真 epoll 编出来的双 C++ 实例链路，本轮没有跑**，这台机器编不出那个二进制。

### 在服务器上复跑（一条 runbook）

> 下面这段是**通用版**，用 `<ip>` 占位（README 会公开，故意不放真实地址）。
> 你本机的具体值、每一步的门禁和预期输出，见 [`docs/test-runbook.md`](docs/test-runbook.md) 第 1–5 步。

本地交叉编译 + 打包（服务器不需要装 Go）：

```bash
cd go-gateway && mkdir -p /tmp/dist
GOOS=linux GOARCH=amd64 go build -o /tmp/dist/gw_linux .
GOOS=linux GOARCH=amd64 go build -o /tmp/dist/bench_linux ./bench
GOOS=linux GOARCH=amd64 go build -o /tmp/dist/mock_linux ./mock
# 测试二进制也一起交叉编译：服务器不用装 Go 就能跑协议一致性套件
GOOS=linux GOARCH=amd64 go test -c -o /tmp/dist/prototest_linux ./prototest
tar czf /tmp/gw-bundle.tgz -C /tmp/dist gw_linux bench_linux mock_linux prototest_linux \
  -C "$PWD" scripts README.md *.go go.mod mock bench prototest
scp /tmp/gw-bundle.tgz root@<ip>:~/
# 后端源码在配套的 rpc_server 仓库里（rpc_server.cpp + nlohmann/json.hpp）
RPC_SRC=~/Desktop/outputs_        # 换成你机器上的路径
scp "$RPC_SRC/rpc_server.cpp" root@<ip>:~/
scp -r "$RPC_SRC/nlohmann" root@<ip>:~/
```

服务器上（Ubuntu，2 核）：

```bash
mkdir -p ~/gw/bin && tar xzf ~/gw-bundle.tgz -C ~/gw
mv ~/gw/gw_linux ~/gw/bin/gw && chmod +x ~/gw/bin/* ~/gw/bench_linux ~/gw/prototest_linux
sudo apt-get install -y g++ python3 curl
cd ~ && g++ -std=c++11 -O2 -Wall -Wextra -pedantic -I. rpc_server.cpp -o rpc_server -pthread

# ① 双真 C++ 实例端到端：7 项检查（SIGTERM 优雅退出 ≤1s，摘除/恢复都够快）
cd ~/gw && SKIP_BUILD=1 BACKEND_TPL="$HOME/rpc_server 2 {port}" \
  bash scripts/dual-backend-e2e.sh | tee /tmp/e2e-cpp.txt

# ② 直连 vs 过网关：1/4/8 档 × 3 轮，约 1 分钟，原始数据进 /tmp/matrix.txt
cd ~
./rpc_server 2 >/tmp/rpc.log 2>&1 &
echo $! >/tmp/rpc.pid
cd ~/gw
./bin/gw -listen 127.0.0.1:9000 -backends 127.0.0.1:8080 \
  -stats 127.0.0.1:9100 -health-interval 2s >/tmp/gw.log 2>&1 &
echo $! >/tmp/gw.pid
sleep 2 && curl -s 127.0.0.1:9100/stats          # alive 必须为 true 再开跑
GWDIR=~/gw bash scripts/run-matrix.sh

# ③ 协议一致性：同一套用例打真 C++ 后端（RPC_ADDR 指后端，不经网关）
RPC_ADDR=127.0.0.1:8080 ./prototest_linux -test.v | tee /tmp/prototest-cpp.txt
```

第 ③ 步验的是「mock 替身与真后端在协议上是否等价」；要验网关的透传性，把它指向网关
端口（`RPC_ADDR=127.0.0.1:9000`）再跑一遍，两份输出应当形状一致。`RPC_ADDR` 一旦设置，
`TestMain` 就不再自己起 mock，所以服务器上没有 Go 也能跑。

只把网关端口开到公网（`iptables -A INPUT -p tcp --dport 9000 -j ACCEPT`），后端的
8080/8802 保持本机或 DROP；跑完 `kill` 掉三个进程，`ss -ltnp | grep -E '8080|8802|9000|9100'`
确认端口已释放。

## 已知限制

1. **不复用上游连接**：每条客户端连接拨一条新的后端连接。本次压测 S0/S1 的后端连接数相同
   （4 条），不构成偏差；但短连接、高并发场景下这会显著放大开销，需要连接池。
2. **后端列表只在启动参数里**：健康检查只能摘除/恢复，不能新增，也没有注册中心。
3. **`-pprof` 打开后无鉴权**，只应绑 `127.0.0.1`。
4. **没有 TLS / 认证 / 限流**，定位是内网或本机自用，不适合直接暴露公网。
5. **双真 C++ 实例的完整链路仍未跑**：上面"双后端端到端"用的是两个 **Go mock** 实例
   （协议与 C++ 端一致），不是两个 C++ 实例。C++ 端已支持
   `./rpc_server [thread_count] [port]`（默认 8080），补这一步只需在 Linux 上
   `BACKEND_TPL='./rpc_server 2 {port}' bash scripts/dual-backend-e2e.sh`。
   mock 与真后端的差别主要在"单请求成本"，不影响连接分配与健康状态机。
6. **该 C++ 服务端仍然 bind `0.0.0.0`**（端口现在可配，但绑定地址写死）。压测期间对公网
   可见，本次在启动前用
   `iptables -I INPUT 1 -p tcp -m multiport --dports 8080,9000,9100 ! -i lo -j DROP`
   封住，测完删除。要长期跑，应让绑定地址也可配并只绑 `127.0.0.1`。
7. **压测客户端自身占 0.5~0.8 核**：2 核机上 S0 基线已被客户端污染，绝对 QPS 不代表网关
   上限，可信的是同机 S1/S0 的比值与延迟差。要测上限，应把客户端放到另一台机器。

## 阶段验收

| 阶段 | 内容 | 结论 |
|---|---|---|
| 2 | TCP 代理、双向转发与半关闭、roundrobin | 通过 |
| 3a | 空闲超时（每轮重设 deadline）、pprof 独立端口 | 通过 |
| 3b | 主动健康检查（连续失败 3 摘除 / 连续成功 2 恢复） | 通过 |
| 3c | 优雅关闭（正常 / 宽限到期强关 / 二次信号立即退出） | 通过 |
| 4a | leastconn（平局用 rr 游标打散） | 通过：6 条连接两台都分到（理想 3/3），rr 严格 4/4 |
| 4b | `/stats`（5 项校验、pprof 不泄露、同址冲突 Fatal） | 通过 |
| 4c | 双后端端到端（分配 / 摘除 / 恢复） | 通过：7 项全 PASS，见上节（两个 Go mock 实例 + 真网关；两个真 C++ 实例未跑，见已知限制第 5 条） |
| 5a | Go 压测客户端 `bench` | 通过：错误分类 id/result/read/write/json |
| 5b | 直连 vs 过网关对比 | 通过：见上表，err=0，一跳 p50 +0.06 ms（1 连接） |
| 6a | 单元测试（LB / 半关闭 / 空闲超时 / 健康状态机 / 优雅关闭 / stats） | 通过：`go test -race` 全绿 |
| 6b | 协议一致性套件（13 例 / 32 条断言组，mock 与真后端同一套） | 通过：同一份 `prototest_linux` 打 mock / 真后端 / 网关三个目标各 13/13，14/15 两份 `PASS/FAIL` 文本 diff 为空（见 `prototest/CASES.md` 第五节） |
| 6c | 变异检查（id / sticky / nonl 三种注入） | 通过：3 种缺陷全部被抓到，`check-all.sh` exit=0 |
| 6d | CI（gofmt / vet / test / race / 变异 / 交叉编译 / 脚本语法） | 已接入 `.github/workflows/ci.yml` |




