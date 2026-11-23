package prototest

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestParseError(t *testing.T) {
	c := dial(t)
	// 换行结束了一个故意不完整的 JSON 对象。
	c.send([]byte(`{"jsonrpc":"2.0",` + "\n"))
	if code := c.readResp().mustCode(t); code != -32700 {
		t.Fatalf("解析错误应为 -32700，实际 %d", code)
	}
}

// 错误码不能「回包了但没说是哪个方法」：error.data.method 是线上排查的关键线索。
func TestUnknownMethod(t *testing.T) {
	c := dial(t)
	c.send([]byte(`{"jsonrpc":"2.0","id":2,"method":"math.div","params":[1,2]}` + "\n"))
	r := c.readResp()
	if code := r.mustCode(t); code != -32601 {
		t.Fatalf("未知方法应为 -32601，实际 %d", code)
	}
	if r.Error.Data == nil || !strings.Contains(string(r.Error.Data), `"math.div"`) {
		t.Fatalf("error.data 应带 method=math.div，实际 %s", r.Error.Data)
	}
}

func TestInvalidParamsCount(t *testing.T) {
	cases := []struct{ name, params string }{
		{"只有 1 个参数", "[1]"},
		{"3 个参数", "[1,2,3]"},
		{"空数组", "[]"},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			c := dial(t)
			c.send([]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":3,"method":"math.add","params":%s}`, tc.params) + "\n"))
			if code := c.readResp().mustCode(t); code != -32602 {
				t.Fatalf("参数个数错应为 -32602，实际 %d", code)
			}
		})
	}
}

// 结构非法一律 -32600（对齐 C++ 的 validate_request 四条硬校验）。
// 注意「缺 id」在标准 JSON-RPC 里是通知（不该回包），但这个后端明确不支持通知，
// 这里断言的是「实现声明的行为」，而不是「规范的推荐」——差异必须写清楚，
// 否则测试会变成对某次实现的追认。
func TestInvalidRequestShape(t *testing.T) {
	cases := []struct{ name, body string }{
		{"缺 jsonrpc", `{"id":1,"method":"math.add","params":[1,2]}`},
		{"jsonrpc 版本错", `{"jsonrpc":"1.0","id":1,"method":"math.add","params":[1,2]}`},
		{"缺 id（通知型请求）", `{"jsonrpc":"2.0","method":"math.add","params":[1,2]}`},
		{"id 是浮点数", `{"jsonrpc":"2.0","id":1.5,"method":"math.add","params":[1,2]}`},
		{"缺 method", `{"jsonrpc":"2.0","id":1,"params":[1,2]}`},
		{"method 为空串", `{"jsonrpc":"2.0","id":1,"method":"","params":[1,2]}`},
		{"缺 params", `{"jsonrpc":"2.0","id":1,"method":"math.add"}`},
		{"params 不是数组", `{"jsonrpc":"2.0","id":1,"method":"math.add","params":{"a":1}}`},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			c := dial(t)
			c.send([]byte(tc.body + "\n"))
			if code := c.readResp().mustCode(t); code != -32600 {
				t.Fatalf("结构非法应为 -32600，实际 %d", code)
			}
		})
	}
}

func TestInvalidParamsType(t *testing.T) {
	cases := []struct{ name, params string }{
		{"元素是字符串", `[1,"x"]`},
		{"元素是对象", `[{"a":1},2]`},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			c := dial(t)
			c.send([]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":4,"method":"math.add","params":%s}`, tc.params) + "\n"))
			if code := c.readResp().mustCode(t); code != -32602 {
				t.Fatalf("参数类型错应为 -32602，实际 %d", code)
			}
		})
	}
}

// 超限：超过 1 MiB 且没有换行时，必须回 -32600 并关闭连接。
// 这是「一直发、从不发换行」这种最省力的内存耗尽攻击的防线。
func TestOversize(t *testing.T) {
	c := dial(t)
	payload := bytes.Repeat([]byte("x"), (11*1024*1024)/10) // 1.1 MiB
	c.sendLenient(payload)

	if code := c.readResp().mustCode(t); code != -32600 {
		t.Fatalf("超限应为 -32600，实际 %d", code)
	}

	// 回完 -32600 必须关闭连接：否则攻击者能在同一连接上一直刷数据。
	if err := c.raw.SetReadDeadline(time.Now().Add(timeout)); err != nil {
		t.Fatalf("设置读超时失败: %v", err)
	}
	if b, err := c.br.ReadByte(); err == nil {
		t.Fatalf("超限后连接应关闭，实际还能读到 %q", b)
	}
}
