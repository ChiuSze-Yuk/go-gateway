package prototest

import (
	"fmt"
	"net"
	"testing"
)

// 粘包：一次写里塞三条请求，必须按顺序回三条，不能漏、不能乱序。
func TestStickyPackets(t *testing.T) {
	c := dial(t)
	payload := addReq("7", 1, 2) + addReq("8", 3, 4) + addReq("9", 10, 20)
	c.send([]byte(payload))

	want := []struct {
		id     string
		result float64
	}{{"7", 3}, {"8", 7}, {"9", 30}}
	for i, w := range want {
		r := c.readResp()
		if got := r.mustResult(t); got != w.result {
			t.Fatalf("第 %d 条 result 应为 %v，实际 %v", i+1, w.result, got)
		}
		if !sameJSON(t, w.id, r.ID) {
			t.Fatalf("第 %d 条 id 应为 %s，实际 %s", i+1, w.id, r.ID)
		}
	}
}

// 半关闭：发完请求就 shutdown(WR)，服务端仍应把响应写完再收尾。
func TestHalfClose(t *testing.T) {
	c := dial(t)
	c.send([]byte(addReq("10", 12, 30)))

	tcp, ok := c.raw.(*net.TCPConn)
	if !ok {
		t.Fatalf("底层连接不是 *net.TCPConn，无法半关闭")
	}
	if err := tcp.CloseWrite(); err != nil {
		t.Fatalf("CloseWrite 失败: %v", err)
	}
	if got := c.readResp().mustResult(t); got != 42 {
		t.Fatalf("result 应为 42，实际 %v", got)
	}
}

// 单连接连续 100 条：验证「连接内串行」的语义（bench 用的正是这个模型）。
func TestManyRequestsOneConn(t *testing.T) {
	const n = 100
	c := dial(t)
	for i := 0; i < n; i++ {
		c.send([]byte(addReq(fmt.Sprintf("%d", i+1000), float64(i), 1)))
		r := c.readResp()
		if got := r.mustResult(t); got != float64(i)+1 {
			t.Fatalf("第 %d 条 result 应为 %v，实际 %v", i, float64(i)+1, got)
		}
		if !sameJSON(t, fmt.Sprintf("%d", i+1000), r.ID) {
			t.Fatalf("第 %d 条 id 不对: %s", i, r.ID)
		}
	}
}
