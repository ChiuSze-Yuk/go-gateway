# 协议一致性用例清单与筛选记录

这个目录（`prototest/`）只做一件事：**对着 TCP 端口发原始字节，校验 JSON-RPC 的线上行为**。
不做业务语义之外的封装（不用现成的 RPC 客户端库），避免「测到自己」。

```bash
go test ./prototest -v                        # 打本地 mock（测试自己起子进程）
RPC_ADDR=127.0.0.1:8080 go test ./prototest -v   # 打真后端（云机上的 rpc_server）
scripts/mutation-check.sh                     # 反向验证：注入缺陷看用例抓不抓得到
```

同一套用例打两个实现，是为了校验**替身的可信度**：mock 是性能测试的后端替身，
如果它在协议上不忠实，那么所有基于它的性能结论与 E2E 结论都不可信。

## 一、用例是怎么来的

1. 先让 AI 按「分帧 / 语义 / 错误码 / 安全边界」四个维度生成候选，一共 20 条；
2. 人工逐条筛，判据只有三条：

   | 判据 | 含义 | 反例 |
   |---|---|---|
   | 判定性 | 期望值来自规范条文或**被测实现可验证的行为**，不是我的猜测 | 「空行应该被忽略」——实现没说过，写死就是把猜测当契约 |
   | 稳定性 | 不依赖调度/时序，重复跑结果一致 | 「并发 100 条的响应顺序」——顺序本就允许乱 |
   | 归属性 | 失败时能定位到哪一层（分帧/校验/路由/参数） | 「返回码不是 200」——说不清是哪一层的问题 |

3. 采纳的用例再用**变异注入**反向验证：写坏 mock，看用例能不能变红（见第五节）；
4. **丢弃的用例不删除**，连同理由留在下面的表里——理由本身是资产，
   它记录了「为什么现在不该写这条」，也防止下次有人重复发明。

## 二、20 条候选与取舍

| # | 候选用例 | 维度 | 结论 | 理由 |
|---|---|---|---|---|
| 1 | 单条正常请求 math.add | 语义 | 采纳 | `TestBasicMathAdd`，最基础的烟雾用例 |
| 2 | 分片发送（7 字节一段） | 分帧 | 采纳 | `TestPartialPacket` |
| 3 | 逐字节发送 | 分帧 | 采纳 | `TestByteByByte`，对齐 wire_test.py 的极端半包 |
| 4 | 一次写 3 条（粘包） | 分帧 | 采纳 | `TestStickyPackets`，校验顺序与配对 |
| 5 | 发完请求就半关闭 | 分帧 | 采纳 | `TestHalfClose`，服务端必须写完响应再收尾 |
| 6 | 单连接连续 100 条 | 语义 | 采纳 | `TestManyRequestsOneConn`，就是 bench 的模型 |
| 7 | id 类型矩阵（int/0/负数/2^53-1/字符串/超精度整数） | 语义 | 采纳 | `TestIDRoundTrip`，指定回显是协议硬要求 |
| 8 | 未知方法 | 错误码 | 采纳 | `TestUnknownMethod`，还校验 `error.data.method` |
| 9 | 参数个数错（1/3/0 个） | 错误码 | 采纳 | `TestInvalidParamsCount` |
| 10 | 参数元素类型错（字符串/对象） | 错误码 | 采纳 | `TestInvalidParamsType` |
| 11 | 整体不是 JSON | 错误码 | 采纳 | `TestParseError`（-32700） |
| 12 | 结构非法（缺 jsonrpc/id/method/params，params 非数组） | 错误码 | 采纳 | `TestInvalidRequestShape`（8 个子例，统一 -32600） |
| 13 | 超过 1 MiB 且无换行 | 安全 | 采纳 | `TestOversize`，-32600 后必须关连接 |
| 14 | 空行（只发 `\n`） | 分帧 | 丢弃 | 实现没定义这个输入的行为，断言哪个都是把猜测当契约 |
| 15 | CRLF 结尾（`\r\n`） | 分帧 | 丢弃 | 同上：`\r` 会落在 JSON 尾部，属实现选择 |
| 16 | 恰好 1 MiB 的边界值 | 安全 | 丢弃 | 阈值是 `>` 还是 `>=` 两边未对齐，现在写死只会得到脆弱用例 |
| 17 | 500 并发连接 | 安全 | 丢弃 | 属于压测/E2E 的职责，混进协议套件会让失败原因无法归属 |
| 18 | 无 id 的通知请求不回包 | 语义 | **改写** | 标准要求通知不响应，但这个后端不支持通知（缺 id → -32600）；断言的是实现声明的行为，已在用例注释里写明这是偏离规范 |
| 19 | 未知字段（如 `"extra":1`）应被忽略 | 语义 | 丢弃 | 严格实现可能报 -32600，实现未表态；不确定就不写 |
| 20 | `meta` 字段类型校验 | 语义 | 丢弃 | 源码里有校验（必须是 object），但没跑过真机，先记为待验证项 |

> 一条真实的教训：第 12 条我最初写成了「params 不是数组 → -32602」，
> 读完 C++ 的 `validate_request` 才发现**结构问题一律 -32600**，-32602 只用于
> 「参数个数/元素类型」。如果不看实现就写期望值，这条用例会在真机上红，
> 然后我会误以为是服务端的 bug——这就是「猜期望值」的代价。

## 三、当前覆盖矩阵（13 个用例 / 32 条断言组）

| 用例 | 维度 | 关键断言 | 哪个变异会让它红 |
|---|---|---|---|
| `TestBasicMathAdd` | 语义 | result=42、id 原样回显 | id / nonl |
| `TestIDRoundTrip` | 语义 | 6 种 id（含 2^53+1、字符串）逐字节等价回显 | id / nonl |
| `TestPartialPacket` | 分帧 | 7 字节切片发送只产生 1 条响应 | id / nonl |
| `TestByteByByte` | 分帧 | 逐字节发送（1ms/字节）仍能正确组帧 | nonl |
| `TestStickyPackets` | 分帧 | 一次写 3 条 → 3 条响应，顺序与 id 都对上 | id / sticky / nonl |
| `TestHalfClose` | 分帧 | `shutdown(WR)` 后仍收到完整响应 | nonl |
| `TestManyRequestsOneConn` | 语义 | 单连接 100 条，id 与 result 逐条对应 | id / sticky |
| `TestParseError` | 错误码 | 半截 JSON → -32700 | — |
| `TestUnknownMethod` | 错误码 | -32601 且 `error.data.method` 可读 | — |
| `TestInvalidParamsCount` | 错误码 | 1/3/0 个参数 → -32602 | — |
| `TestInvalidParamsType` | 错误码 | 元素是字符串/对象 → -32602 | — |
| `TestInvalidRequestShape` | 错误码 | 8 种子例（缺 jsonrpc/id/method/params、版本错、params 非数组）→ -32600 | — |
| `TestOversize` | 安全 | 1.1 MiB 无换行 → -32600 且连接被关 | — |

最后一列的「—」不是遗憾，是事实：错误码那几条用例，**当前三个变异都碰不到**，
因为变异只破坏成功路径。要提高它们的杀伤力，就得再加「错误码变异」
（比如把 -32602 写成 -32600），那是下一步要做的第 4 个变异。

## 四、和 C++ 侧 `wire_test.py` 的关系

那 9 项是这 9 条在 Python 里的先行版本，本目录是 Go 侧重写并做了扩展：

| wire_test.py（9 项） | 本套件对应 | 扩展 |
|---|---|---|
| basic math.add | `TestBasicMathAdd` | 增加 id 回显断言 |
| JSON parse error | `TestParseError` | — |
| unknown method | `TestUnknownMethod` | 断言 `error.data.method` |
| invalid params count | `TestInvalidParamsCount` | 增加 0 个参数（空数组）|
| invalid params type | `TestInvalidParamsType` | 增加对象元素 |
| partial packet | `TestPartialPacket` + `TestByteByByte` | 拆成两档 |
| sticky packets | `TestStickyPackets` | 从 2 条加到 3 条 |
| half close | `TestHalfClose` | — |
| oversize | `TestOversize` | — |
| （无） | `TestInvalidRequestShape` | 新增 8 个子例，锁住 -32600 / -32602 的分界 |
| （无） | `TestIDRoundTrip` | 新增 6 种 id 类型 |
| （无） | `TestManyRequestsOneConn` | 新增连接内串行语义 |

**为什么值得两个语言各留一份**：Python 那份是 C++ 仓库的快速自检（改完服务端跑一下），
Go 这份是跨实现的契约层（同一套断言同时约束 mock 与真身后端）。职责不同，不是重复劳动。

## 五、真机验证结果（2026-11-22，2 核 Ubuntu 26.04 + g++ 15.2）

同一份 `prototest_linux` 打了三个目标：本地 mock、真后端 `127.0.0.1:8080`、网关 `127.0.0.1:9000`，
**三次都是 13 个顶层用例（32 条断言组）全过**，且 14/15 两份 `--- PASS/FAIL` 行文本 diff 为空。

| 项 | 结论 | 证据 |
|---|---|---|
| 超精度整数 id（`9007199254740993`）原样回显 | **已证实**：`TestIDRoundTrip/超出_double_精度的整数` PASS，未被 double 截断 | `/tmp/prototest-backend.txt` |
| 结构非法 8 种子例（缺 jsonrpc/id/method/params、版本错、params 非数组、通知型请求、id 是浮点数） | **已证实**：一律 -32600，与 mock 完全一致 | 同上 |
| 错误码分界（-32700 / -32601 / -32602 / -32600） | **已证实**：四个码的归属与 `validate_request` 一致 | 同上 |
| 网关是否破坏上述任何语义 | **已证实**：经网关的 13/13 与直连逐行相同 | `/tmp/prototest-gw.txt` |

仍缺真机证据的三项（都因为**实现没有明确表态**，写死就是把猜测当契约）：

| 项 | 现状 | 怎么定论 |
|---|---|---|
| `meta` 字段非 object 时的行为 | 源码有校验（-32600），未写用例 | 先用 `nc`/python 手工发一条观察，再决定是否补进 `TestInvalidRequestShape` |
| 空行（只发 `\n`） | 未断言（见候选 #14） | 同上：观察是 -32700 还是直接忽略 |
| 恰好 1 MiB 的边界（`>` 还是 `>=`） | 已证实 `> 1 MiB` → -32600 且关连接（`TestOversize`、`wire_test.py` 第 9 项） | 边界值需要两边先统一语义；用 `head -c 1048576` 造一帧试探 |

