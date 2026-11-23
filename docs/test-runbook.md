# 测试执行手册（单线顺序，不跳步）

**机器**：`ubuntu@175.24.191.199`（Ubuntu 26.04，2 核 / 1962 MB，g++ 15.2，Python 3.14，**无 Go**）

## 怎么用这份手册

- **从头往下，一步一条，不要跳步。** 每步开头标了在哪敲：【本机】或【云机】。
- 【云机】= 已经 `ssh ubuntu@175.24.191.199` 之后那个 shell（提示符 `ubuntu@VM-0-5-ubuntu:~$`）。
- 每步末尾有 **✅ 门禁**：看到期望输出才进下一步；不对就先按提示修。
- **机器切换只有两次**：①→② 本机全部准备完再上云机；④→⑤ 云机全部跑完再回本机。中途不需要来回切。
- 只要快速验证，直接看最后「附录 D：十分钟版」。

| 阶段 | 在哪 | 步数 | 干什么 |
|---|---|---|---|
| ① 准备与上传 | 【本机】 | 1–5 | 设变量、配免密、传 C++ 源码、交叉编译并传 Go 包 |
| ② C++ 服务端 | 【云机】 | 6–11 | 编译、起服务端、`wire_test.py`、压测三模式、worker 对比 |
| ③ Go 网关 | 【云机】 | 12–18 | 解包、起网关、协议套件打真后端、打网关、双后端 E2E、压测矩阵、优雅关闭 |
| ④ 本机质量闸门 | 【本机】 | 19–23 | 单元测试、`-race`、变异检查、`check-all.sh` |
| ⑤ 收尾 | 【本机】 | 24–25 | 取回证据、清理云机进程 |

---

# ① 准备与上传（全部在【本机】Mac 上）

## 1. 设好变量并确认源码在

【本机】

```bash
export LOCAL_CPP="$HOME/Desktop/outputs_"
export LOCAL_GW="$HOME/.cline/data/workspaces/chat/go-gateway"
export PATH="$HOME/.local/go-1.23.4/bin:$PATH"

ls "$LOCAL_CPP/rpc_server.cpp" "$LOCAL_CPP/wire_test.py" \
   "$LOCAL_CPP/bench_client.py" "$LOCAL_CPP/nlohmann/json.hpp" \
   "$LOCAL_GW/go.mod"
go version
```

**✅ 门禁**：5 个文件全部列出、`go version` 报 `go1.23.4`。
缺 Go 就说明 PATH 不对；缺文件说明仓库路径不是这两个。

## 2. 配免密（只需一次）

【本机】

```bash
ssh-copy-id ubuntu@175.24.191.199
ssh ubuntu@175.24.191.199 'echo ok'
```

**✅ 门禁**：输出 `ok`，且不再问密码。
若提示 `All keys were skipped because they already exist` 属正常，直接看下一行是否有 `ok`。

## 3. 传 C++ 源码上去

【本机】

```bash
ssh ubuntu@175.24.191.199 'mkdir -p ~/out'
scp "$LOCAL_CPP/rpc_server.cpp" "$LOCAL_CPP/rpc_client.cpp" \
    "$LOCAL_CPP/wire_test.py" "$LOCAL_CPP/bench_client.py" \
    ubuntu@175.24.191.199:~/out/
scp -r "$LOCAL_CPP/nlohmann" ubuntu@175.24.191.199:~/out/
ssh ubuntu@175.24.191.199 'ls ~/out'
```

**✅ 门禁**：最后一行列出 `rpc_server.cpp rpc_client.cpp wire_test.py bench_client.py nlohmann`。

## 4. 交叉编译 Go 二进制并打包

【本机】

```bash
cd "$LOCAL_GW" && rm -rf /tmp/dist && mkdir -p /tmp/dist
GOOS=linux GOARCH=amd64 go build -o /tmp/dist/gw_linux .
GOOS=linux GOARCH=amd64 go build -o /tmp/dist/bench_linux ./bench
GOOS=linux GOARCH=amd64 go build -o /tmp/dist/mock_linux ./mock
GOOS=linux GOARCH=amd64 go test -c -o /tmp/dist/prototest_linux ./prototest
# --no-mac-metadata --no-xattrs：别把 macOS 的扩展属性塞进包里，
# 否则云机上的 GNU tar 每读一个文件就念一句
# "tar: Ignoring unknown extended header keyword 'LIBARCHIVE.xattr.com.apple.provenance'"
COPYFILE_DISABLE=1 tar --no-mac-metadata --no-xattrs -czf /tmp/gw-bundle.tgz \
  -C /tmp/dist gw_linux bench_linux mock_linux prototest_linux \
  -C "$PWD" scripts README.md *.go go.mod mock bench prototest
```

**✅ 门禁**：`ls -lh /tmp/gw-bundle.tgz` 约 12M；`tar tzf /tmp/gw-bundle.tgz | wc -l` 是 **33 左右**，且**没有任何 tar 警告**。
（不带 `--no-mac-metadata` 时会翻倍成 66：多出来的 33 个是 macOS 的 `._` 伴生文件。）
（`tar --no-mac-metadata` 是 macOS 版 bsdtar 的选项，Linux 上的 GNU tar 没有它。）

## 5. 传 Go 包上去

【本机】

```bash
scp /tmp/gw-bundle.tgz ubuntu@175.24.191.199:~
ssh ubuntu@175.24.191.199 'tar tzf ~/gw-bundle.tgz | wc -l'
```

**✅ 门禁**：云机打印 33 左右、无 `unexpected EOF`、无 `Ignoring unknown extended header keyword`。
若出现一堆 `Ignoring unknown extended header keyword 'LIBARCHIVE...'`，说明第 4 步漏了 `--no-mac-metadata`：**不影响解包**，只是吵，可以继续。
**到这里本机的事全部做完了，可以登上云机，后面 6–18 步不用再回本机。**

---

# ② C++ 服务端（全部在【云机】上）

## 6. 登录并体检

【云机】——先在本机 `ssh ubuntu@175.24.191.199`，进去后敲：

```bash
hostname; pwd
uname -m                                  # 期望 x86_64
nproc                                     # 期望 2
free -m | head -2 | tail -1               # 期望 total ≈ 1962
df -h ~ | tail -1                         # 期望可用 ≥ 500M
sudo ss -ltnp | grep -E '8080|8802|9000|9100' || echo "端口都空闲"
```

**✅ 门禁**：`x86_64`、`nproc=2`、端口都空闲。
`sudo` 第一次会问 `[sudo] password for ubuntu:`（不回显），15 分钟内不再问。

> 这台机器 **2 核**：后面 worker 对比 2 之后必然走平，属正常；压测矩阵别开 8 连接档。

## 7. 装编译依赖

【云机】

```bash
sudo apt-get update
sudo apt-get install -y g++ python3 curl
g++ --version | head -1
python3 --version
```

**✅ 门禁**：`g++ (Ubuntu 15.2.0…) 15.2.0`、`Python 3.14.4`。
云机上**不需要也不应该装 Go**——Go 侧全是本机编好的 Linux 二进制。

## 8. 编译 C++

【云机】

```bash
cd ~/out
g++ -std=c++11 -O2 -Wall -Wextra -pedantic -I. rpc_server.cpp -o rpc_server -pthread
g++ -std=c++11 -O2 -Wall -Wextra -pedantic -I. rpc_client.cpp -o rpc_client
ls -l rpc_server rpc_client
```

**✅ 门禁**：编译零输出、两个可执行文件存在。
新版 g++ 偶尔多报几条 warning，**不影响**；只有 `error:` 才要处理。

| 报错 | 处理 |
|---|---|
| `nlohmann/json.hpp: No such file` | 第 3 步的 `scp -r nlohmann` 没做，回去补 |
| `undefined reference to pthread_create` | 漏了 `-pthread` |
| `sys/epoll.h: No such file` | 你在 macOS 上编，换回云机 |

## 9. 起服务端

【云机】

```bash
cd ~/out
nohup ./rpc_server 4 > /tmp/rpc.log 2>&1 &
echo $! > /tmp/rpc.pid
sleep 1
sudo ss -ltnp | grep 8080
```

**✅ 门禁**：看到 `LISTEN ... 0.0.0.0:8080`（或 `127.0.0.1:8080`），且 `cat /tmp/rpc.log` 没有 `No such file`。
失败常见：`Address already in use` → `kill $(cat /tmp/rpc.pid)`，或换端口 `./rpc_server 4 8081`。

> `echo $! > /tmp/rpc.pid` 必须紧跟在上一行后面，中间别插命令。**这条和服务端一直留着**，第 13 步起网关、第 17 步压测都要用它。

## 10. 协议边界测试（9 项，最关键的一步）

【云机】

```bash
cd ~/out
python3 wire_test.py | tee /tmp/wire.txt
echo "退出码=$?"
```

**✅ 门禁**：

```
PASS  basic math.add
PASS  JSON parse error -32700
PASS  unknown method -32601
PASS  invalid params count -32602
PASS  invalid params type -32602
PASS  partial packet
PASS  sticky packets
PASS  half close
PASS  oversize > 1 MiB
9/9 tests passed
退出码=0
```

哪一行 FAIL 就查对应代码：

| FAIL 项 | 常见根因 |
|---|---|
| `invalid params count/type` | `validate_request` 里结构错（-32600）与参数错（-32602）的分界写反 |
| `partial packet` | 只处理了「一次读到一个完整包」 |
| `sticky packets` | 切包用 `if` 找 `\n`，应该 `while` |
| `half close` | 对端半关闭时提前 `close` |
| `oversize` | 回 -32600 后没 `close` |

改完代码重编再测：

```bash
kill $(cat /tmp/rpc.pid) 2>/dev/null
cd ~/out
g++ -std=c++11 -O2 -Wall -Wextra -pedantic -I. rpc_server.cpp -o rpc_server -pthread
nohup ./rpc_server 4 > /tmp/rpc.log 2>&1 & echo $! > /tmp/rpc.pid
sleep 1 && python3 wire_test.py
```

## 11. 压测三模式 + worker 对比（可选）

【云机】

```bash
cd ~/out
python3 bench_client.py -c 32 -n 100            | tee /tmp/bench-keepalive.txt
python3 bench_client.py -c 32 -n 100 --pipeline | tee /tmp/bench-pipeline.txt
python3 bench_client.py -c 200 -n 1             | tee /tmp/bench-burst.txt
```

**✅ 门禁**：三份都 `completed == requested`、`errors=0`、最后一行 `PASS`。

```
mode=keep-alive connections=32 requests/conn=100 requested=3200
completed=3200 errors=0 wall=0.205s throughput=15638.3 req/s
latency p50=1.783ms p95=3.511ms max=5.879ms
PASS
```

- `pipeline` 的 throughput 应明显高于 `keep-alive`（差数倍）；差不多就说明没真正批处理。
- `errors>0` 会多打一行分类：`id=` 串线、`result=` 结果错、`json=` 回包非法、`read/write=` 断连。

worker 对比（2 核机器，1→2 会涨，4/8 走平即正常）：

```bash
cd ~/out
kill $(cat /tmp/rpc.pid) 2>/dev/null; sleep 0.5
for t in 1 2 4; do
  nohup ./rpc_server "$t" >"/tmp/rpc_$t.log" 2>&1 &
  pid=$!; sleep 1
  echo "--- workers=$t ---"
  python3 bench_client.py -c 32 -n 100 | tail -3
  kill "$pid" 2>/dev/null; wait "$pid" 2>/dev/null
done
nohup ./rpc_server 4 > /tmp/rpc.log 2>&1 & echo $! > /tmp/rpc.pid
sleep 1 && sudo ss -ltnp | grep 8080
```

**✅ 门禁**：循环结束后 8080 重新处于监听状态（下一阶段要用）。

---

# ③ Go 网关（全部在【云机】上，承接上面的服务端）

## 12. 解包部署

【云机】

```bash
cd ~
tar tzf ~/gw-bundle.tgz | wc -l          # 先把包校验一遍
mkdir -p ~/gw && tar xzf ~/gw-bundle.tgz -C ~/gw
mkdir -p ~/gw/bin && mv ~/gw/gw_linux ~/gw/bin/gw
chmod +x ~/gw/bin/gw ~/gw/bench_linux ~/gw/mock_linux ~/gw/prototest_linux
ls -l ~/gw/bin/gw ~/gw/prototest_linux
~/gw/bin/gw 2>&1 | head -2               # 期望：-backends 不能为空
```

**✅ 门禁**：两个二进制存在且可执行；最后一条打印 `-backends 不能为空`（说明二进制能跑）。
若 `~/gw` 里还有旧东西，先 `rm -rf ~/gw` 再解包。
解包时若刷出 `tar: Ignoring unknown extended header keyword 'LIBARCHIVE...'`：包里带了 macOS 扩展属性，**不影响解包**，忽略即可（第 4 步加 `--no-mac-metadata` 可以不再出现）。

## 13. 起网关并确认 /stats

【云机】

```bash
cd ~/gw
nohup ./bin/gw -listen 127.0.0.1:9000 -backends 127.0.0.1:8080 \
  -lb roundrobin -stats 127.0.0.1:9100 -health-interval 2s -grace 10s \
  > /tmp/gw.log 2>&1 &
echo $! > /tmp/gw.pid

sleep 2
curl -s 127.0.0.1:9100/stats | python3 -m json.tool
head -1 /tmp/gw.log
```

**✅ 门禁**：`/stats` 里 `"alive": true`，`backends` 只有一项 `127.0.0.1:8080`；日志首行形如
`网关监听 127.0.0.1:9000，后端 1 个，策略 roundrobin，空闲超时 1m0s，健康检查间隔 2s，宽限 10s`。

```json
{
    "uptime_seconds": 3,
    "listen": "127.0.0.1:9000",
    "lb": "roundrobin",
    "accepted_total": 0,
    "active_conns": 0,
    "rejected_no_backend_total": 0,
    "dial_fail_total": 0,
    "force_closed_total": 0,
    "backends": [
        {"addr": "127.0.0.1:8080", "alive": true, "active": 0, "total": 0, "fails": 0}
    ]
}
```

`alive` 一直是 `false` → 后端没起（回第 9 步），或 `-backends` 地址不对。

## 14. 协议套件 → 真后端（不经网关）

【云机】

```bash
cd ~/gw
RPC_ADDR=127.0.0.1:8080 ./prototest_linux -test.v | tee /tmp/prototest-backend.txt
echo "顶层 PASS：$(grep -c '^--- PASS' /tmp/prototest-backend.txt) 个（期望 13）"
echo "FAIL 行：$(grep -c '^--- FAIL' /tmp/prototest-backend.txt) 个（期望 0）"
```

**✅ 门禁**：`PASS 13`、`FAIL 0`。
这一步失败最有价值：说明**真实后端与 mock 替身协议不一致**，去对照 `prototest/CASES.md` 里 -32600 / -32602 的分界。

## 15. 协议套件 → 经网关

【云机】

```bash
cd ~/gw
RPC_ADDR=127.0.0.1:9000 ./prototest_linux -test.v | tee /tmp/prototest-gw.txt
echo "顶层 PASS：$(grep -c '^--- PASS' /tmp/prototest-gw.txt) 个（期望 13）"
echo "FAIL 行：$(grep -c '^--- FAIL' /tmp/prototest-gw.txt) 个（期望 0）"

diff <(grep -E '^[[:space:]]*--- (PASS|FAIL)' /tmp/prototest-backend.txt | sed 's/([0-9.]*s)//') \
     <(grep -E '^[[:space:]]*--- (PASS|FAIL)' /tmp/prototest-gw.txt      | sed 's/([0-9.]*s)//') \
  && echo "两份结果完全一致：网关对协议透明"
```

**✅ 门禁**：13 PASS / 0 FAIL，且最后打印「两份结果完全一致」。

| 14 的结果 | 15 的结果 | 说明 |
|---|---|---|
| 全过 | 全过 | mock 忠实 + 网关透明，可以出数据 |
| 有 FAIL | — | 真后端与 mock 不一致，核对 CASES.md 后修 mock 或记录真实行为 |
| 全过 | 有 FAIL | 网关破坏协议语义，查 `proxy.go` 的半关闭/错误传播 |

`TestOversize` 那条在网关日志里会出现 `connection reset by peer`，是超限后后端主动断连被如实转达，属预期。

---

## 16. 双后端端到端（真 C++ 两实例 + 真网关）

【云机】先停掉手工起的进程，再确认端口干净（脚本自己要占 8080 / 8802 / 9000 / 9100）。
先落一个清理脚本，后面第 17、25 步都直接调它（写成文件而不是函数：重连 SSH 后函数就没了）：

```bash
cat > ~/stop-all.sh <<'SH'
#!/bin/bash
# 按端口找 pid，不信任 /tmp/*.pid：pid 文件里记的可能只是子 shell 的号
sudo ss -ltnp | grep -E ':(8080|8802|9000|9100)\b' | grep -o 'pid=[0-9]*' | cut -d= -f2 |
  sort -u | while read -r p; do echo "kill $p"; kill "$p" 2>/dev/null; done
sleep 1
sudo ss -ltnp | grep -E ':(8080|8802|9000|9100)\b' || echo "端口全部释放"
SH
chmod +x ~/stop-all.sh
bash ~/stop-all.sh
```

**✅ 门禁**：打印 `端口全部释放`（前面可能跟几行 `kill <pid>`）。

```bash
cd ~/gw
set -o pipefail        # 否则 $? 是 tee 的退出码，脚本失败了也会显示 0
SKIP_BUILD=1 BACKEND_TPL="$HOME/out/rpc_server 4 {port}" \
  bash scripts/dual-backend-e2e.sh | tee /tmp/e2e-cpp.txt
echo "退出码=$?"
```

**✅ 门禁**：7 行 PASS + `全部检查通过` + 退出码 0：

```
  PASS  leastconn active：3 3（合计 6，两台偏差 0 ≤ 2）
  PASS  roundrobin active：4 4
  PASS  摘除前 active：2 2（合计 4，两台偏差 0 ≤ 2）
  （已停 后端 B pid=…，端口 8802 已释放）
  PASS  连续失败 3 次后摘除 B：true false
  PASS  新连接全落到 A：4 0
  PASS  恢复后重新存活：true true
  PASS  恢复后重新参与分配：1 1
```

`SKIP_BUILD=1` 是因为云机没装 Go；`{port}` 会被替换成 8080 / 8802。
只改了脚本（比如这次给后端启动加 `exec`）时不必重打整包，传这一个文件就够：

```bash
scp "$HOME/.cline/data/workspaces/chat/go-gateway/scripts/dual-backend-e2e.sh" \
  ubuntu@175.24.191.199:~/gw/scripts/
```

**leastconn 那两行为什么不是严格 3/3**：`active` 在拨号成功之后才 +1，而选择发生在拨号之前，一条连接正在拨号时别人看到的计数还是旧的。换成真 C++ 后端后拨号要几百微秒，6 条连接几乎同时到达，分配会在 `3 3` 与 `4 2` 之间摆动——`4 2` 也算 PASS（判据是「合计对 + 两台偏差 ≤ 2」）。roundrobin 是纯计数，仍严格 4/4。

| 实际输出 | 说明 |
|---|---|
| `端口 … 已被占用` 后直接退出 | 有残留进程，回去跑 `stop_ports` |
| `leastconn active：6 0` | 真坏了：平局打散失效，流量全压第一台 |
| `FAIL 后端 B（pid=…）5 秒内没退出` | `kill` 打到了壳上；脚本会再补 `kill -9` |
| `连续失败 3 次后摘除 B：true true` | B 没真的死（同上），健康检查无从判断 |
| `新连接全落到 A：4 0` 不通过 | 摘除后仍在往已死的后端上分配，查 `pick*` 的 alive 过滤 |

## 17. 压测矩阵：直连 vs 过网关

【云机】`cd` 和后台启动要**分成两条命令**：`cd X && nohup Y &` 里 `$!` 拿到的是那个子 shell 的 pid，不是 Y 的——后面 `kill $(cat /tmp/*.pid)` 会杀空，进程继续跑（这正是上次第 18 步「退出耗时 0s」和收尾杀不掉的原因）。

```bash
bash ~/stop-all.sh             # 第 16 步的清理脚本，脚本异常退出时留下的后端也要清
cd ~/out
nohup ./rpc_server 4 > /tmp/rpc.log 2>&1 &
echo $! > /tmp/rpc.pid
cd ~/gw
nohup ./bin/gw -listen 127.0.0.1:9000 -backends 127.0.0.1:8080 \
  -stats 127.0.0.1:9100 -health-interval 2s > /tmp/gw.log 2>&1 &
echo $! > /tmp/gw.pid

sleep 2
ps -o pid=,cmd= -p "$(cat /tmp/rpc.pid)" "$(cat /tmp/gw.pid)"
curl -s 127.0.0.1:9100/stats | grep -o '"alive":[a-z]*'
```

**✅ 门禁**：`ps` 打出来的两行分别是 `./rpc_server 4` 和 `./bin/gw -listen …`（**不是** `bash` / `sh` / `nohup`），再看到 `"alive":true`。

```
37412 ./rpc_server 4
37413 ./bin/gw -listen 127.0.0.1:9000 -backends 127.0.0.1:8080 …
"alive":true
```

`ps` 那两行是**关键校验**：只要看到 `bash` 或 `sh`，pid 文件就是错的，后面第 18 步必然失败。

```bash
cd ~/gw
CONNS_LIST="1 2 4" ROUNDS=3 REQS=2000 GWDIR=~/gw bash scripts/run-matrix.sh | tee /tmp/matrix-run.log
head -6 /tmp/matrix.txt; wc -l /tmp/matrix.txt
```

**✅ 门禁**：脚本无报错，`/tmp/matrix.txt` 有数据，每组 `err=0`。
**读法**：S1（过网关）QPS 约为 S0（直连）的一半，p50 多 0.04–0.10 ms；每组末尾的 `cpu_core` 行用来确认差距来自后端上限而不是网关太慢。
2 核机器不要用 8 连接档（压测端会和网关抢核）。

2 核云机上的参考值（1/2/4 连接、每连接 2000 请求、3 轮中位数，2026-11-22 实测）：

```
连接  S0 直连 QPS  S1 过网关 QPS   S1/S0   p50 增量    S1 时 CPU（rpc / gw / bench）
  1       14,525         8,640      59.5%   +0.04 ms    0.36 / 0.42 / 0.37
  2       27,074        14,626      54.0%   +0.07 ms    0.48 / 0.58 / 0.47
  4       41,498        20,498      49.4%   +0.09 ms    0.53 / 0.66 / 0.53
```

**`cpu_core` 那一列的正确形态**：S0 档 `gw` 必须是 `0.00`（没有流量经过网关），而 S1 档 `gw` 应该在 0.4–0.7 核、`rpc` 在 0.35–0.55 核。
如果 **S1 档的 `gw` 也是 `0.00`**，不是"网关不耗 CPU"，而是 `/tmp/gw.pid` 记的是子 shell（`/proc/<壳pid>/stat` 里是 bash 的 CPU）——回第 17 步开头，用 `ps -o pid=,cmd=` 重新确认。


## 18. 优雅关闭：宽限期到必须强关

【云机】

```bash
cat > /tmp/hold_conn.py <<'PY'
import socket, time
s = socket.create_connection(("127.0.0.1", 9000))
s.sendall(b'{"jsonrpc":"2.0","id":1,"method":"math.add","params":[1,2]}\n')
print("收到响应:", s.recv(200))
time.sleep(30)
PY
GWPID=$(cat /tmp/gw.pid)
ps -o pid=,cmd= -p "$GWPID"        # 关键：这一行必须显示 ./bin/gw …
python3 -u /tmp/hold_conn.py &
sleep 1

start=$(date +%s)
kill -TERM "$GWPID"
while kill -0 "$GWPID" 2>/dev/null; do sleep 0.1; done
echo "退出耗时 $(( $(date +%s) - start ))s（-grace 10s 时期望 ≈10s）"

grep -nE '收到信号|已停止|等待|宽限期到|网关退出' /tmp/gw.log
```

**✅ 门禁**：`ps` 显示 `./bin/gw …`（若显示 `bash`/`sh`，pid 文件记的是子 shell，回去重做第 17 步）；退出耗时 ≈ 10s（等于 `-grace`），日志按序六行：

```text
2026/11/22 16:46:57 收到信号 terminated，开始优雅关闭
2026/11/22 16:46:57 已停止接受新连接
2026/11/22 16:46:57 已停止健康检查
2026/11/22 16:46:57 等待 1 条在途连接（宽限 10s）
2026/11/22 16:47:07 宽限期到，强制关闭 1 条在途连接
2026/11/22 16:47:07 网关退出
```

首行与末行的时间戳差正好是 `-grace`（上面这次是 16:46:57 → 16:47:07 = 10s），这比秒表更可信。

用 `-grace 3s` 起网关可把验证压到 3–4 秒（本机复演过：3s 退出、六行严格按序）。
有「强制关闭」但耗时远小于 `-grace` → 连接表没记上在途连接；没有「强制关闭」却是 10s → 同样说明计数不对。
**退出耗时显示 0s、`grep` 一行都不打印** → `kill` 打到了壳上（pid 文件错），网关其实还活着，见附录 C。

**至此云机的事全部做完**，可以退出（`exit`）回本机。

---

# ④ 本机质量闸门（全部在【本机】上）

先回到本机（云机上 `exit`），并重新设好变量：

```bash
export LOCAL_GW="$HOME/.cline/data/workspaces/chat/go-gateway"
export PATH="$HOME/.local/go-1.23.4/bin:$PATH"
cd "$LOCAL_GW"
```

## 19. 单元测试（26 个）

【本机】

```bash
go test . -count=1 -v | tee /tmp/unit.txt
echo "顶层 PASS：$(grep -c '^--- PASS' /tmp/unit.txt) 个（期望 26）"
```

**✅ 门禁**：`ok go-gateway`、26 PASS、0 FAIL。
三条最容易静默退化的，单独再点一遍：

```bash
go test . -run 'TestPick|TestCheck' -v -count=1
go test . -run 'TestGraceful|TestServe' -v -count=1
go test . -run 'TestServeStatsDoesNotExposePprof' -v -count=1
```

## 20. 协议套件打 mock（13 例 / 32 组）

【本机】

```bash
go test ./prototest -count=1 -v | tee /tmp/proto-mock.txt
grep -c '^--- PASS' /tmp/proto-mock.txt      # 期望 13
```

**✅ 门禁**：13 PASS。不用手动起后端，`TestMain` 会自己编一个 mock 并起子进程。

## 21. 竞态检测

【本机】

```bash
go test ./... -race -count=1
```

**✅ 门禁**：两个包都 `ok`，无 `WARNING: DATA RACE`。
报 `-race requires cgo` → 本机缺 gcc，装 Xcode Command Line Tools 或先跳过。

## 22. 变异检查（约 40 秒）

【本机】

```bash
scripts/mutation-check.sh | tee /tmp/mutation.txt
echo "退出码=$?"
```

**✅ 门禁**：基线 PASS + `id` / `sticky` / `nonl` 三种变异全部被抓到，退出码 0。
只抽一种：`MUTATIONS="id" scripts/mutation-check.sh`。

## 23. 一把梭（提交前必跑）

【本机】

```bash
scripts/check-all.sh; echo "退出码=$?"
```

**✅ 门禁**：7 段全 OK，末行 `全部检查通过`，退出码 0。
比 19–22 多做了 `gofmt`、`go vet`、脚本语法检查、Linux 交叉编译，是 CI 的本地等价物。

---

# ⑤ 收尾（在【本机】上）

## 24. 取回所有证据

【本机】

```bash
mkdir -p ~/gw-results
scp 'ubuntu@175.24.191.199:/tmp/*.txt' ~/gw-results/ || true
scp ubuntu@175.24.191.199:/tmp/rpc.log ubuntu@175.24.191.199:/tmp/gw.log ~/gw-results/ || true
cp /tmp/unit.txt /tmp/proto-mock.txt /tmp/mutation.txt ~/gw-results/ 2>/dev/null || true
ls -lh ~/gw-results
```

**✅ 门禁**：能看到 `wire.txt`、`bench-*.txt`、`prototest-backend.txt`、`prototest-gw.txt`、`e2e-cpp.txt`、`matrix.txt`、`unit.txt`、`mutation.txt`。
`scp` 的远端通配符要加引号，由远端 shell 展开。

## 25. 清理云机进程

【本机】（一条命令远程做完，不需要再登上云机）

```bash
ssh ubuntu@175.24.191.199 'bash ~/stop-all.sh'
```

**✅ 门禁**：打印「端口全部释放」。
服务端/网关是 `nohup` 起的，不收尾会一直占着 8080 / 9000，下次测试会 `Address already in use`。
`stop-all.sh`（第 16 步落的）按**端口**找 pid，所以 pid 文件记错、进程换了 pid 都杀得掉；别用 `kill $(cat /tmp/*.pid)`。

---

# 附录 A：结果怎么读

| 第 14 步（真后端） | 第 15 步（经网关） | 结论 | 下一步 |
|---|---|---|---|
| 13 全过 | 13 全过 | mock 忠实、网关透明 | 出数据、写简历 |
| 有 FAIL | — | 真后端与 mock 协议不一致 | 核对 `CASES.md` 的 -32600/-32602，修 mock 或记录真实行为 |
| 13 全过 | 有 FAIL | 网关破坏协议语义 | 查 `proxy.go`：半关闭传播、后端断连是否转达 |
| 都超时 | 都超时 | 连接/端口问题，不是用例问题 | 回第 13 步查 `/stats` 与端口 |

# 附录 B：每句结论对应哪份证据

| 结论 | 证据文件 | 由哪步产生 |
|---|---|---|
| 服务端协议边界 9 项全过 | `/tmp/wire.txt` | 10 |
| 客户端校验 id/result 无错 | `/tmp/bench-*.txt` | 11 |
| mock 替身与真后端等价 | `/tmp/prototest-backend.txt` | 14 |
| 网关对协议透明 | `/tmp/prototest-gw.txt` + diff | 15 |
| LB / 摘除 / 恢复 7 项 | `/tmp/e2e-cpp.txt` | 16 |
| 一跳成本 0.06–0.12 ms | `/tmp/matrix.txt` | 17 |
| 宽限到期强关并计数 | `/tmp/gw.log` 五行 + 退出耗时 | 18 |
| 26 单元 + 13 协议全绿、无竞态 | `/tmp/unit.txt`、`/tmp/proto-mock.txt` | 19–21 |
| 3 种缺陷全部被抓到 | `/tmp/mutation.txt` | 22 |

---

# 附录 C：故障速查

| 症状 | 原因 | 怎么办 |
|---|---|---|
| `cd: /home/ubuntu/out: No such file` | 还没做第 3 步（传源码） | 回第 3 步 |
| `Exit 127` | 命令不存在：`./bin/gw` 没解包 / `./rpc_server` 没编译 | 回第 8 或 12 步 |
| `Permission denied (publickey)` | key 没传 | `ssh-copy-id ubuntu@175.24.191.199`（第 2 步） |
| `Connection timed out` | 安全组没放行 22 | 云控制台加规则 |
| `Address already in use` | 上次进程没清 | `bash ~/stop-all.sh`（第 16、25 步） |
| `/stats` 里 `alive: false` | 后端没起 / 地址错 | 回第 9 步；`tail /tmp/gw.log` |
| `kill` 之后进程还在、退出耗时 `0s`、日志一行不打印 | pid 文件里是**子 shell** 的号（`cd X && nohup Y &` 的 `$!` 是子 shell，不是 Y） | `ps -o pid=,cmd= -p $(cat /tmp/gw.pid)` 看到 `bash`/`sh` 即为此症；用 `bash ~/stop-all.sh` 收尾，起服务改成第 17 步的写法 |
| 压测矩阵里 S1 档 `gw=0.00` 核 | 同上：`/proc/<pid>/stat` 读的是子 shell 的（注意 S0 档 `gw=0.00` 是正常的，网关没流量） | 修好 pid 文件再跑第 17 步 |
| `tar: Ignoring unknown extended header keyword 'LIBARCHIVE...'` | macOS 打包时把扩展属性写进了包 | 不影响解包；第 4 步加 `--no-mac-metadata --no-xattrs` 可根治 |
| `tar tzf` 条目数翻倍（66 而不是 33） | 包里混进 macOS 的 `._` 伴生文件 | 同上；用 `COPYFILE_DISABLE=1` |
| E2E `leastconn active：4 2` | 正常抖动（`active` 在拨号后才 +1） | 判据是「合计对 + 偏差 ≤ 2」，`4 2` 算 PASS；`6 0` 才算坏 |
| E2E `连续失败 3 次后摘除 B：true true` | B 没真的死：`kill` 打到 `sh` 壳上，后端变孤儿 | 脚本已改 `sh -c "exec …"` 并校验端口释放；重传 `scripts/` 再跑 |
| E2E 一上来就 `端口 … 已被占用` | 上一轮残留进程还在 | `bash ~/stop-all.sh` |
| `cannot execute binary file` | 在 macOS 上跑了 Linux 二进制 | 回云机执行 |
| `nlohmann/json.hpp: No such file` | 漏传头文件目录 | 重做第 3 步的 `scp -r nlohmann` |
| `-race requires cgo` | 本机缺 gcc | 装 Command Line Tools 或跳过第 21 步 |
| `go: command not found` | PATH 没设 | `export PATH="$HOME/.local/go-1.23.4/bin:$PATH"` |
| 压测数字明显偏低 | 开了 `RPC_VERBOSE=1`，或云机在跑别的负载 | 关 verbose，`top` 看占用 |

# 附录 D：十分钟版（只验最关键的 4 个结论）

【云机】假设第 1–13 步已经做完（源码在、服务端和网关都在跑）：

```bash
cd ~/out && python3 wire_test.py                    # 9/9
cd ~/gw  && RPC_ADDR=127.0.0.1:8080 ./prototest_linux   # 13/13
RPC_ADDR=127.0.0.1:9000 ./prototest_linux               # 13/13
```

【本机】

```bash
export PATH="$HOME/.local/go-1.23.4/bin:$PATH"
cd "$HOME/.cline/data/workspaces/chat/go-gateway"
scripts/mutation-check.sh                            # 3 种缺陷全被抓到
```

这 4 条覆盖：服务端协议边界、mock 替身忠实度、网关协议透明性、测试本身的有效性。

# 附录 E：推到公开仓库前必做

这份手册里写着自己机器的真实 IP、用户名和本地路径。要发到公开仓库，先做一次替换（原文件留底，随时能换回来）：

```bash
cd "$HOME/.cline/data/workspaces/chat/go-gateway"
cp docs/test-runbook.md /tmp/runbook.local.md          # 留一份含真实 IP 的，别丢
perl -pi -e 's/175\.24\.191\.199/<ip>/g' docs/test-runbook.md
perl -pi -e 's/ubuntu@<ip>/<user>@<ip>/g' docs/test-runbook.md
rm -f docs/talk-track.md                               # 个人向材料，不进公开仓库
grep -rn '175\.24\.191\.199' docs/ README.md || echo "已无真实 IP"
```

真要按公开版跑回去：

```bash
cp /tmp/runbook.local.md docs/test-runbook.md          # 恢复自己的版本
```

README 里「在服务器上复跑」那一段已经是通用版（`<ip>` 占位符），指回本手册第 1–5 步。

