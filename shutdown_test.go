package main

import (
	"net"
	"sync/atomic"
	"testing"
	"time"
)

// newTestGateway 造一个可用优雅关闭的网关：真 listener + 连接表 + serve 循环，
// 但不起健康检查（测试自己驱动 checkOne）。
func newTestGateway(t *testing.T) (*Gateway, chan error) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("监听失败: %v", err)
	}
	g := &Gateway{
		ln:         ln,
		lb:         "roundrobin",
		listenAddr: ln.Addr().String(),
		start:      time.Now(),
		dial:       time.Second,
		conns:      make(map[uint64]net.Conn),
	}
	serveDone := make(chan error, 1)
	go func() { serveDone <- g.serve() }()
	return g, serveDone
}

func closedSignal() chan struct{} {
	ch := make(chan struct{})
	close(ch)
	return ch
}

// 宽限期内连接自然结束 → 不强制关闭，force_closed 计数必须保持 0。
func TestGracefulShutdownDrainsWithinGrace(t *testing.T) {
	g, serveDone := newTestGateway(t)

	c1, c1Peer := tcpPair(t)
	g.track(1, c1)
	g.wg.Add(1)
	go func() {
		<-time.After(80 * time.Millisecond)
		g.untrack(1)
		g.wg.Done()
	}()

	var healthCancelled atomic.Bool
	cancel := func() { healthCancelled.Store(true) }

	start := time.Now()
	g.gracefulShutdown(2*time.Second, cancel, closedSignal(), serveDone)
	el := time.Since(start)

	if !healthCancelled.Load() {
		t.Fatalf("优雅关闭必须取消健康检查")
	}
	if el >= 2*time.Second {
		t.Fatalf("连接在宽限期内结束，不该等满宽限期（耗时 %s）", el)
	}
	if n := g.forceClosed.Load(); n != 0 {
		t.Fatalf("宽限期内不该强关，force_closed=%d", n)
	}
	if n := g.activeCount(); n != 0 {
		t.Fatalf("退出时应无在途连接，实际 %d", n)
	}
	// 再连一次必须失败：监听已关闭，不再接受新连接。
	if c, err := net.DialTimeout("tcp", g.listenAddr, time.Second); err == nil {
		closeErr := c.Close()
		if closeErr != nil {
			t.Logf("关闭多余连接: %v", closeErr)
		}
		t.Fatalf("关闭监听后仍能建立新连接")
	}
	closeErr := c1Peer.Close()
	if closeErr != nil {
		t.Logf("关闭对端: %v", closeErr)
	}
}

// 长连接等不完（连接级代理可能存活数小时）→ 宽限期到必须强关并计数。
func TestGracefulShutdownForceClosesAfterGrace(t *testing.T) {
	g, serveDone := newTestGateway(t)

	c1, c1Peer := tcpPair(t)
	g.track(1, c1)
	g.wg.Add(1)
	go func() {
		// 模拟 handleConn：阻塞在读上，直到被强关。
		buf := make([]byte, 1)
		_, err := c1Peer.Read(buf)
		_ = err
		g.untrack(1)
		g.wg.Done()
	}()

	const grace = 150 * time.Millisecond
	start := time.Now()
	g.gracefulShutdown(grace, func() {}, closedSignal(), serveDone)
	el := time.Since(start)

	if el < grace {
		t.Fatalf("不该在宽限期内强关（耗时 %s < %s）", el, grace)
	}
	if el > grace+2*time.Second {
		t.Fatalf("强关后退出太慢：%s", el)
	}
	if n := g.forceClosed.Load(); n != 1 {
		t.Fatalf("应强关 1 条连接，实际 %d", n)
	}
	if n := g.activeCount(); n != 0 {
		t.Fatalf("强关后连接表应清空，实际 %d", n)
	}
}

func TestForceCloseAll(t *testing.T) {
	g := &Gateway{conns: make(map[uint64]net.Conn)}

	conns := make([]net.Conn, 0, 2)
	peers := make([]net.Conn, 0, 2)
	for i := 0; i < 2; i++ {
		c, p := tcpPair(t)
		g.track(uint64(i+1), c)
		conns = append(conns, c)
		peers = append(peers, p)
	}
	if n := g.activeCount(); n != 2 {
		t.Fatalf("activeCount 应为 2，实际 %d", n)
	}

	if n := g.forceCloseAll(); n != 2 {
		t.Fatalf("应关闭 2 条，实际 %d", n)
	}
	if got := g.forceClosed.Load(); got != 2 {
		t.Fatalf("force_closed 计数应为 2，实际 %d", got)
	}
	for i, c := range conns {
		if _, err := c.Write([]byte("x")); err == nil {
			t.Fatalf("第 %d 条连接写仍然成功，未被关闭", i+1)
		}
	}
	for _, p := range peers {
		if err := p.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
			t.Fatalf("设置读超时失败: %v", err)
		}
		if _, err := p.Read(make([]byte, 1)); err == nil {
			t.Fatalf("对端仍可读，说明连接未关闭")
		}
	}
}

// serve 在主动退出时应返回 nil（不能让 Accept 的 use-of-closed-network 错误
// 变成致命错误把退出码打成 1）。
func TestServeReturnsNilWhenQuitting(t *testing.T) {
	g, serveDone := newTestGateway(t)
	g.quitting.Store(true)
	if err := g.ln.Close(); err != nil {
		t.Fatalf("关闭监听失败: %v", err)
	}
	select {
	case err := <-serveDone:
		if err != nil {
			t.Fatalf("主动退出应返回 nil，实际 %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("serve 未退出")
	}
}

func TestTrackUntrack(t *testing.T) {
	g := &Gateway{conns: make(map[uint64]net.Conn)}
	c, _ := tcpPair(t)
	g.track(7, c)
	if n := g.activeCount(); n != 1 {
		t.Fatalf("track 后应为 1，实际 %d", n)
	}
	g.untrack(7)
	if n := g.activeCount(); n != 0 {
		t.Fatalf("untrack 后应为 0，实际 %d", n)
	}
	g.untrack(7) // 重复注销不能 panic
}
