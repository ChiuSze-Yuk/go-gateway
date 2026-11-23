// Package prototest 是协议一致性测试套件：直接对着 TCP 端口发原始字节，
// 一套用例既能打 Go mock（默认，测试自己起子进程），也能打真 C++ 后端：
//
//	go test ./prototest                          # 打本地 mock
//	RPC_ADDR=127.0.0.1:8080 go test ./prototest  # 打真后端（云机上的 rpc_server）
//
// 为什么要「一套用例打两个实现」：mock 是性能测试的替身，如果替身在协议上不忠实，
// 那么所有基于它的上层结论（性能、E2E）都不可信。让同一套断言同时约束替身与真身，
// 是对替身可信度的显式检查。
package prototest

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

// timeout 是等待单条响应的上限。2s 足够宽松，同时让「缺 \n 分帧」这类
// 故障能在合理时间内暴露出来（故障注入模式要跑整套用例）。
const timeout = 2 * time.Second

// endpoint 是本套件的被测地址，由 TestMain 决定。
var endpoint string

func TestMain(m *testing.M) {
	if addr := os.Getenv("RPC_ADDR"); addr != "" {
		endpoint = addr
		fmt.Fprintf(os.Stderr, "[prototest] 被测后端：%s（外部提供，视为真后端）\n", addr)
		os.Exit(m.Run())
	}

	addr, cleanup, err := startMock()
	if err != nil {
		fmt.Fprintf(os.Stderr, "[prototest] 启动 mock 失败: %v\n", err)
		os.Exit(1)
	}
	endpoint = addr
	fmt.Fprintf(os.Stderr, "[prototest] 被测后端：%s（本地 mock 子进程）\n", addr)
	code := m.Run()
	cleanup()
	os.Exit(code)
}

// startMock 编译并启动 mock 子进程，返回地址与清理函数。
// MOCK_MUTATE 透传给 mock 做故障注入（见 scripts/mutation-check.sh）。
func startMock() (string, func(), error) {
	dir, err := os.MkdirTemp("", "prototest-mock-")
	if err != nil {
		return "", nil, err
	}
	bin := filepath.Join(dir, "mock")
	build := exec.Command("go", "build", "-o", bin, ".")
	build.Dir = filepath.Join("..", "mock")
	if out, berr := build.CombinedOutput(); berr != nil {
		return "", nil, fmt.Errorf("构建 mock 失败: %v\n%s", berr, out)
	}

	// 先占一个空闲端口再释放：mock 自己监听，需要具体地址。
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", nil, err
	}
	addr := ln.Addr().String()
	if cerr := ln.Close(); cerr != nil {
		return "", nil, cerr
	}

	logPath := filepath.Join(dir, "mock.log")
	logFile, err := os.Create(logPath)
	if err != nil {
		return "", nil, err
	}
	cmd := exec.Command(bin, "-addr", addr, "-mutate", os.Getenv("MOCK_MUTATE"))
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	if serr := cmd.Start(); serr != nil {
		return "", nil, serr
	}

	cleanup := func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		_ = cmd.Wait()
		_ = logFile.Close()
		_ = os.RemoveAll(dir)
	}

	for i := 0; i < 200; i++ {
		c, derr := net.DialTimeout("tcp", addr, 200*time.Millisecond)
		if derr == nil {
			_ = c.Close()
			return addr, cleanup, nil
		}
		time.Sleep(25 * time.Millisecond)
	}
	logs, _ := os.ReadFile(logPath)
	cleanup()
	return "", nil, fmt.Errorf("mock 未在 5s 内就绪; 日志:\n%s", logs)
}

// conn 是原始字节层面的客户端：不做任何 JSON-RPC 封装，避免测到自己。
type conn struct {
	t   *testing.T
	raw net.Conn
	br  *bufio.Reader
}

func dial(t *testing.T) *conn {
	t.Helper()
	c, err := net.DialTimeout("tcp", endpoint, 2*time.Second)
	if err != nil {
		t.Fatalf("连接 %s 失败: %v", endpoint, err)
	}
	t.Cleanup(func() {
		if cerr := c.Close(); cerr != nil {
			t.Logf("关闭连接: %v", cerr)
		}
	})
	return &conn{t: t, raw: c, br: bufio.NewReader(c)}
}

func (c *conn) send(b []byte) {
	c.t.Helper()
	if err := c.raw.SetWriteDeadline(time.Now().Add(5 * time.Second)); err != nil {
		c.t.Fatalf("设置写超时失败: %v", err)
	}
	if _, err := c.raw.Write(b); err != nil {
		c.t.Fatalf("发送失败: %v", err)
	}
}

// sendLenient 允许写失败：超限用例里服务端会先回 -32600 再关连接，
// 大块数据写到端口可能撞上 EPIPE/ECONNRESET，这本身是预期行为。
func (c *conn) sendLenient(b []byte) {
	_ = c.raw.SetWriteDeadline(time.Now().Add(5 * time.Second))
	_, _ = c.raw.Write(b)
}

func (c *conn) readLine() string {
	c.t.Helper()
	if err := c.raw.SetReadDeadline(time.Now().Add(timeout)); err != nil {
		c.t.Fatalf("设置读超时失败: %v", err)
	}
	line, err := c.br.ReadBytes('\n')
	if err != nil {
		c.t.Fatalf("读响应失败（是否缺少 '\\n' 分帧？）: %v，已读到 %q", err, line)
	}
	return string(line)
}

// resp 是响应里本套件关心的字段；id 保留原始字节，才能校验「原样回显」。
type resp struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result"`
	Error   *rpcError       `json:"error"`
}

type rpcError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data"`
}

func (c *conn) readResp() resp {
	c.t.Helper()
	line := c.readLine()
	var r resp
	if err := json.Unmarshal([]byte(line), &r); err != nil {
		c.t.Fatalf("响应不是合法 JSON: %v (raw=%q)", err, line)
	}
	return r
}

// mustResult 断言是成功响应，返回 result 的数值。
func (r resp) mustResult(t *testing.T) float64 {
	t.Helper()
	if r.Error != nil {
		t.Fatalf("期望成功，实际错误: code=%d message=%q", r.Error.Code, r.Error.Message)
	}
	if r.JSONRPC != "2.0" {
		t.Fatalf("jsonrpc 应为 \"2.0\"，实际 %q", r.JSONRPC)
	}
	var v float64
	if err := json.Unmarshal(r.Result, &v); err != nil {
		t.Fatalf("result 不是数字: %v (raw=%s)", err, r.Result)
	}
	return v
}

func (r resp) mustCode(t *testing.T) int {
	t.Helper()
	if r.Error == nil {
		t.Fatalf("期望错误响应，实际成功: result=%s", r.Result)
	}
	return r.Error.Code
}

// addReq 拼一条 math.add 请求（含换行，即可直接发送的完整帧）。
func addReq(id string, a, b float64) string {
	return fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"method":"math.add","params":[%g,%g]}`+"\n", id, a, b)
}

// sameJSON 比较两段 JSON 是否等价：用 json.Number 保精度，不用 float64，
// 否则超过 2^53 的整数会被抹平，测试就白写了。
func sameJSON(t *testing.T, want string, got []byte) bool {
	t.Helper()
	decode := func(b []byte) interface{} {
		d := json.NewDecoder(bytes.NewReader(b))
		d.UseNumber()
		var v interface{}
		if err := d.Decode(&v); err != nil {
			t.Fatalf("解析 JSON 失败: %v (raw=%q)", err, b)
		}
		return v
	}
	return reflect.DeepEqual(decode([]byte(want)), decode(got))
}

func TestBasicMathAdd(t *testing.T) {
	c := dial(t)
	c.send([]byte(`{"jsonrpc":"2.0","id":1,"method":"math.add","params":[12,30]}` + "\n"))
	r := c.readResp()

	if got := r.mustResult(t); got != 42 {
		t.Fatalf("result 应为 42，实际 %v", got)
	}
	if !sameJSON(t, "1", r.ID) {
		t.Fatalf("id 应原样回显 1，实际 %s", r.ID)
	}
}

// id 必须原样回显：包括字符串 id 与超过 2^53 的整数。
// 后端若把 id 当 double 解析，这里会立刻暴露精度丢失。
func TestIDRoundTrip(t *testing.T) {
	cases := []struct {
		name string
		id   string
	}{
		{"整数 1", "1"},
		{"整数 0", "0"},
		{"负整数", "-7"},
		{"2^53-1", "9007199254740991"},
		{"字符串", `"req-1"`},
		{"超出 double 精度的整数", "9007199254740993"},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			c := dial(t)
			c.send([]byte(addReq(tc.id, 1, 2)))
			r := c.readResp()
			if got := r.mustResult(t); got != 3 {
				t.Fatalf("result 应为 3，实际 %v", got)
			}
			if !sameJSON(t, tc.id, r.ID) {
				t.Fatalf("id 未原样回显: 期望 %s，实际 %s", tc.id, r.ID)
			}
		})
	}
}

// 半包：一条请求被拆成多次写，服务端必须等齐 '\n' 才处理，且只回一条。
func TestPartialPacket(t *testing.T) {
	c := dial(t)
	req := addReq("5", 12, 30)
	for i := 0; i < len(req); i += 7 {
		end := i + 7
		if end > len(req) {
			end = len(req)
		}
		c.send([]byte(req[i:end]))
		time.Sleep(2 * time.Millisecond)
	}
	r := c.readResp()
	if got := r.mustResult(t); got != 42 {
		t.Fatalf("result 应为 42，实际 %v", got)
	}
	if !sameJSON(t, "5", r.ID) {
		t.Fatalf("id 应为 5，实际 %s", r.ID)
	}
}

// 逐字节发送（对齐 wire_test.py 的 partial packet 用例）：最极端的半包形态。
func TestByteByByte(t *testing.T) {
	c := dial(t)
	req := addReq("6", 1, 1)
	for i := 0; i < len(req); i++ {
		c.send([]byte{req[i]})
		time.Sleep(time.Millisecond)
	}
	if got := c.readResp().mustResult(t); got != 2 {
		t.Fatalf("result 应为 2，实际 %v", got)
	}
}
