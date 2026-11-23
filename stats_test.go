package main

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestHandleStatsSnapshot(t *testing.T) {
	c, _ := tcpPair(t)
	bs := newTestBackends("A", "B")
	bs[1].alive.Store(false)
	bs[0].active.Store(2)
	bs[0].total.Store(11)
	bs[1].fails.Store(4)

	g := &Gateway{
		backends:   bs,
		lb:         "leastconn",
		listenAddr: ":9000",
		start:      time.Now().Add(-3 * time.Second),
		conns:      make(map[uint64]net.Conn),
	}
	g.accepted.Store(7)
	g.rejected.Store(1)
	g.dialFail.Store(2)
	g.forceClosed.Store(5)
	g.track(1, c)

	rec := httptest.NewRecorder()
	g.handleStats(rec, httptest.NewRequest(http.MethodGet, "/stats", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("状态码应为 200，实际 %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("Content-Type 应为 application/json，实际 %q", ct)
	}

	var got statsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("响应不是合法 JSON: %v (body=%s)", err, rec.Body.String())
	}

	if got.AcceptedTotal != 7 {
		t.Fatalf("accepted_total 应为 7，实际 %d", got.AcceptedTotal)
	}
	if got.ActiveConns != 1 {
		t.Fatalf("active_conns 应为 1，实际 %d", got.ActiveConns)
	}
	if got.RejectedNoBackendTotal != 1 || got.DialFailTotal != 2 || got.ForceClosedTotal != 5 {
		t.Fatalf("计数快照不对: %+v", got)
	}
	if got.Listen != ":9000" || got.LB != "leastconn" {
		t.Fatalf("配置回显不对: listen=%q lb=%q", got.Listen, got.LB)
	}
	if got.UptimeSeconds < 2 {
		t.Fatalf("uptime_seconds 应 >= 2，实际 %d", got.UptimeSeconds)
	}
	if len(got.Backends) != 2 {
		t.Fatalf("backends 应有 2 项，实际 %d", len(got.Backends))
	}
	// 顺序必须是启动参数顺序：运维要按顺序比对，不能排序。
	if got.Backends[0].Addr != "A" || got.Backends[1].Addr != "B" {
		t.Fatalf("backends 顺序被改动: %+v", got.Backends)
	}
	if got.Backends[1].Alive {
		t.Fatalf("B 应为摘除状态")
	}
	if got.Backends[0].Active != 2 || got.Backends[0].Total != 11 || got.Backends[1].Fails != 4 {
		t.Fatalf("后端计数不对: %+v", got.Backends)
	}
}

// 安全回归：stats 端口只能用独立 mux，绝不能顺带暴露 pprof
// （main 里 blank import 了 net/http/pprof，它注册在 DefaultServeMux 上）。
func TestServeStatsDoesNotExposePprof(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("取空闲端口失败: %v", err)
	}
	addr := ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatalf("释放端口失败: %v", err)
	}

	g := &Gateway{
		backends:   newTestBackends("A"),
		lb:         "roundrobin",
		listenAddr: ":9000",
		start:      time.Now(),
		conns:      make(map[uint64]net.Conn),
	}
	go serveStats(addr, g)

	client := &http.Client{Timeout: 2 * time.Second}
	base := "http://" + addr

	var statsResp *http.Response
	for i := 0; i < 100; i++ {
		statsResp, err = client.Get(base + "/stats")
		if err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("stats 端口未就绪: %v", err)
	}
	closeErr := statsResp.Body.Close()
	if closeErr != nil {
		t.Logf("关闭响应体: %v", closeErr)
	}
	if statsResp.StatusCode != http.StatusOK {
		t.Fatalf("/stats 应为 200，实际 %d", statsResp.StatusCode)
	}

	for _, path := range []string{"/debug/pprof/", "/debug/pprof/goroutine?debug=1", "/"} {
		resp, gerr := client.Get(base + path)
		if gerr != nil {
			t.Fatalf("GET %s 失败: %v", path, gerr)
		}
		if cerr := resp.Body.Close(); cerr != nil {
			t.Logf("关闭响应体: %v", cerr)
		}
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("%s 应为 404（不能暴露），实际 %d", path, resp.StatusCode)
		}
	}
}
