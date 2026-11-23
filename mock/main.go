// mock：本地压测用的最小 JSON-RPC 后端，协议与配套 C++ 服务端一致
// （一行一个请求、'\n' 分帧、连接内可连续发多条）。
//
// 为什么另写一个：C++ 服务端依赖 sys/epoll.h，macOS 根本编不出来；早先用的 Python mock
// 受 GIL 限制，客户端压起来后端先饱和，会出现"过网关比直连还快"的假象。用 Go 写，
// 后端/网关/客户端三者同语言同量级，谁都不占便宜。
//
// 它同时是「协议忠实替身」：错误码、1 MiB 输入上限、超限后关连接都与 C++ 侧
// （见 ../README.md 与 wire_test.py 的 9 项 wire 用例）对齐，这样 prototest/
// 里的同一套协议用例可以同时打 mock 和真 C++ 后端。
// -mutate 用于故障注入，反向验证测试用例是否真的能抓到缺陷（见 scripts/mutation-check.sh）。
package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"log"
	"net"
	"strconv"
)

// maxLine 与 C++ 服务端一致：单行（含换行）超过 1 MiB 回 -32600 并关闭连接。
const maxLine = 1 << 20

// request 只取 mock 需要的字段；id 保留原始字节以便原样回显（整数、字符串都不改类型）。
type request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  []float64       `json:"params"`
}

// rawRequest 只在「解析失败」的慢路径上用：保留 params 原始 JSON，
// 才能区分「整体不是 JSON」（-32700）和「params 类型/元素非法」（-32602）。
type rawRequest struct {
	ID     json.RawMessage `json:"id"`
	Params json.RawMessage `json:"params"`
}

var errTooLong = errors.New("line too long")

// 故障注入模式：用于反向验证测试用例的有效性，正常运行必须为空。
const (
	mutateNone   = ""
	mutateID     = "id"     // 不回显 id（固定回 0）
	mutateSticky = "sticky" // 一条连接只回第一条请求（粘包只处理一条）
	mutateNonl   = "nonl"   // 响应不带 '\n'（分帧缺失）
)

func main() {
	addr := flag.String("addr", "127.0.0.1:8080", "mock 后端监听地址")
	mutate := flag.String("mutate", mutateNone, "故障注入（验证测试有效性）：id|sticky|nonl，空字符串表示正常")
	flag.Parse()

	switch *mutate {
	case mutateNone, mutateID, mutateSticky, mutateNonl:
	default:
		log.Fatalf("-mutate 仅支持 id|sticky|nonl，收到 %q", *mutate)
	}

	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		log.Fatalf("监听 %s 失败: %v", *addr, err)
	}
	if *mutate == mutateNone {
		log.Printf("mock 后端监听 %s（math.add 回 params 之和）", *addr)
	} else {
		log.Printf("mock 后端监听 %s【已注入缺陷 mutate=%s】", *addr, *mutate)
	}

	for {
		c, err := ln.Accept()
		if err != nil {
			log.Fatalf("accept 失败: %v", err)
		}
		go serve(c, *mutate)
	}
}

// serve 处理一条连接：按 '\n' 分帧读、逐条回包，保持与请求相同的顺序。
// 单连接严格串行，正好对上 bench 的"发一条读一条"。
func serve(c net.Conn, mutate string) {
	defer func() { _ = c.Close() }()
	br := bufio.NewReader(c)
	bw := bufio.NewWriter(c)
	buf := make([]byte, 0, 128) // 复用响应缓冲，避免每请求分配
	replied := false            // 仅 mutate=sticky 使用
	for {
		line, err := readLine(br)
		if err == errTooLong {
			// 与 C++ 一致：回 -32600 后直接关闭连接。
			writeError(bw, nil, -32600, "request too large", "")
			_ = bw.Flush()
			return
		}
		if err != nil {
			return // EOF 或对端关闭
		}

		var req request
		if uerr := json.Unmarshal(line, &req); uerr != nil {
			writeInvalid(bw, line)
			if ferr := bw.Flush(); ferr != nil {
				return
			}
			continue
		}
		// 与 C++ 的 validate_request 一致：结构不合法一律 -32600，
		// 只有「参数个数/元素类型」错才是 -32602。
		if !validRequest(req, line) {
			writeError(bw, idForError(req.ID), -32600, "Invalid Request", "")
			if ferr := bw.Flush(); ferr != nil {
				return
			}
			continue
		}
		if req.Method != "math.add" {
			writeError(bw, req.ID, -32601, "method not found", req.Method)
			if ferr := bw.Flush(); ferr != nil {
				return
			}
			continue
		}
		if len(req.Params) != 2 {
			writeError(bw, req.ID, -32602, "invalid params", "")
			if ferr := bw.Flush(); ferr != nil {
				return
			}
			continue
		}

		if mutate == mutateSticky {
			if replied {
				continue // 注入缺陷：后续请求一律不处理（粘包只回第一条）
			}
			replied = true
		}

		sum := req.Params[0] + req.Params[1]
		id := req.ID
		if mutate == mutateID {
			id = json.RawMessage("0") // 注入缺陷：不回显请求 id
		}
		buf = append(buf[:0], `{"jsonrpc":"2.0","id":`...)
		buf = append(buf, id...)
		buf = append(buf, `,"result":`...)
		buf = strconv.AppendFloat(buf, sum, 'f', -1, 64)
		buf = append(buf, '}')
		if mutate != mutateNonl {
			buf = append(buf, '\n') // 注入缺陷：省掉换行，客户端按 \n 分帧就会卡住
		}
		if _, err := bw.Write(buf); err != nil {
			return
		}
		// 必须逐条 Flush：bufio.Writer 会攒包，bench 是"发一条读一条"，
		// 攒着不发就变成互相等待。
		if err := bw.Flush(); err != nil {
			return
		}
	}
}

// readLine 读一行（含 '\n'）。短行零拷贝（直接引用 bufio 内部缓冲，
// 调用方解析完即可丢弃）；超过 maxLine 立刻返回 errTooLong，不再继续缓冲——
// 否则「永不发换行」的恶意客户端能把内存吃干净。
func readLine(br *bufio.Reader) ([]byte, error) {
	frag, err := br.ReadSlice('\n')
	if err == nil {
		if len(frag) > maxLine {
			return frag, errTooLong
		}
		return frag, nil
	}
	if err != bufio.ErrBufferFull {
		return nil, err
	}
	// 长行：跨多次 ReadSlice 累积，边积边判上限。
	out := make([]byte, 0, maxLine)
	out = append(out, frag...)
	for {
		frag, err = br.ReadSlice('\n')
		out = append(out, frag...)
		if len(out) > maxLine {
			return out, errTooLong
		}
		if err == nil {
			return out, nil
		}
		if err != bufio.ErrBufferFull {
			return nil, err
		}
	}
}

// writeInvalid 处理「请求无法反序列化到 request」的情况，并按 C++ 的口径分类：
// params 不是数组属结构非法（-32600），params 是数组但元素非数字属参数非法（-32602）。
func writeInvalid(bw *bufio.Writer, line []byte) {
	var raw rawRequest
	if json.Unmarshal(line, &raw) != nil {
		writeError(bw, nil, -32700, "parse error", "")
		return
	}
	var items []json.RawMessage
	if len(raw.Params) == 0 || json.Unmarshal(raw.Params, &items) != nil {
		writeError(bw, idForError(raw.ID), -32600, "Invalid Request", "")
		return
	}
	writeError(bw, idForError(raw.ID), -32602, "invalid params", "")
}

// validRequest 复刻 C++ validate_request 的四条硬校验（jsonrpc/id/method/params）。
// 注意：这意味着 mock 也不支持 JSON-RPC 通知（无 id 的请求会得到 -32600）——
// 与真后端保持一致，比「mock 更宽容」有用得多。
func validRequest(req request, line []byte) bool {
	if req.JSONRPC != "2.0" {
		return false
	}
	if !validID(req.ID) {
		return false
	}
	if req.Method == "" {
		return false
	}
	if len(req.Params) == 0 && !bytes.Contains(line, []byte(`"params"`)) {
		// 只有 0 个参数时才需要区分「params 字段缺失」(-32600) 与「空数组」(-32602)。
		// 这条分支不在压测热路径上，一次字节查找换准确性是划算的。
		return false
	}
	return true
}

// validID 只接受字符串或整数（与 C++ extract_id 一致）：id=null/浮点/对象都算非法。
// 纯字节判断，不在热路径上引入额外反序列化。
func validID(id json.RawMessage) bool {
	if len(id) == 0 {
		return false
	}
	if id[0] == '"' {
		return true
	}
	i := 0
	if id[0] == '-' {
		i = 1
	}
	if i >= len(id) {
		return false
	}
	for ; i < len(id); i++ {
		if id[i] < '0' || id[i] > '9' {
			return false
		}
	}
	return true
}

// idForError 与 C++ 的 extract_id 一致：id 不合法时用 null，别把非法值回显出去。
func idForError(id json.RawMessage) json.RawMessage {
	if validID(id) {
		return id
	}
	return nil
}

// writeError 写一条 JSON-RPC 错误响应，字段顺序与 C++ 侧一致（jsonrpc/id/error）。
// method 非空时附带 error.data.method，与 C++ 的 -32601 响应保持一致。
func writeError(bw *bufio.Writer, id json.RawMessage, code int, msg, method string) {
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	buf := make([]byte, 0, 160)
	buf = append(buf, `{"jsonrpc":"2.0","id":`...)
	buf = append(buf, id...)
	buf = append(buf, `,"error":{"code":`...)
	buf = strconv.AppendInt(buf, int64(code), 10)
	buf = append(buf, `,"message":`...)
	buf = strconv.AppendQuote(buf, msg)
	if method != "" {
		buf = append(buf, `,"data":{"method":`...)
		buf = strconv.AppendQuote(buf, method)
		buf = append(buf, '}')
	}
	buf = append(buf, '}', '}', '\n')
	_, _ = bw.Write(buf)
}
