package main

import (
	"io"
	"net"
	"testing"
	"time"
)

// tcpPair 建一对已连通的 TCP 连接（必须真 TCP：net.Pipe 不支持 CloseWrite，
// 测不了半关闭语义）。返回 (本地端, 对端)。
func tcpPair(t *testing.T) (net.Conn, net.Conn) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("监听失败: %v", err)
	}
	acceptCh := make(chan net.Conn, 1)
	go func() {
		c, aerr := ln.Accept()
		if aerr != nil {
			acceptCh <- nil
			return
		}
		acceptCh <- c
	}()
	local, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("拨号失败: %v", err)
	}
	peer := <-acceptCh
	if peer == nil {
		t.Fatalf("accept 失败")
	}
	closeErr := ln.Close()
	if closeErr != nil {
		t.Fatalf("关监听失败: %v", closeErr)
	}
	t.Cleanup(func() {
		closeErr := local.Close()
		if closeErr != nil {
			t.Logf("清理 local: %v", closeErr)
		}
		closeErr = peer.Close()
		if closeErr != nil {
			t.Logf("清理 peer: %v", closeErr)
		}
	})
	return local, peer
}

func readAllWithDeadline(t *testing.T, c net.Conn, d time.Duration) []byte {
	t.Helper()
	if err := c.SetReadDeadline(time.Now().Add(d)); err != nil {
		t.Fatalf("设置读超时失败: %v", err)
	}
	b, err := io.ReadAll(c)
	if err != nil {
		t.Fatalf("读失败: %v", err)
	}
	return b
}

// 对端 EOF 时只能半关闭写方向：已写入的数据必须完整送达，
// 另一方向仍可继续（这里用「数据完整 + 收到 EOF」来断言）。
func TestPipeHalfCloseKeepsData(t *testing.T) {
	srcPeer, src := tcpPair(t) // src 是 pipe 的读端
	dst, dstPeer := tcpPair(t) // dst 是 pipe 的写端

	done := make(chan struct{})
	go func() {
		pipe(dst, src, 0, 1, "C->S")
		close(done)
	}()

	if _, err := srcPeer.Write([]byte("hello")); err != nil {
		t.Fatalf("写 src 失败: %v", err)
	}
	tcp, ok := srcPeer.(*net.TCPConn)
	if !ok {
		t.Fatalf("srcPeer 不是 *net.TCPConn")
	}
	if err := tcp.CloseWrite(); err != nil {
		t.Fatalf("CloseWrite 失败: %v", err)
	}

	if got := readAllWithDeadline(t, dstPeer, 2*time.Second); string(got) != "hello" {
		t.Fatalf("转发内容不对: %q", got)
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatalf("收到 EOF 后 pipe 未返回")
	}
}

// 空闲超时必须两端一起关：若只 return 不关对端，另一个方向要等自己的
// idle 超时才退出，实际释放时间翻倍（这是验收时踩过的坑）。
func TestPipeIdleTimeoutClosesBoth(t *testing.T) {
	srcPeer, src := tcpPair(t)
	dst, dstPeer := tcpPair(t)

	const idle = 80 * time.Millisecond
	start := time.Now()
	done := make(chan struct{})
	go func() {
		pipe(dst, src, idle, 2, "C->S")
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatalf("空闲超时后 pipe 未返回")
	}
	if el := time.Since(start); el < idle {
		t.Fatalf("过早返回：%s < idle %s", el, idle)
	}

	// 两端都应被关闭：对端读应立即得到 EOF，而不是等到超时。
	for name, c := range map[string]net.Conn{"src": srcPeer, "dst": dstPeer} {
		if err := c.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
			t.Fatalf("设置读超时失败: %v", err)
		}
		buf := make([]byte, 1)
		if _, err := c.Read(buf); err == nil {
			t.Fatalf("%s 端仍可读，说明未关闭", name)
		}
	}
}

// 写失败（这里直接用已关闭的 dst 造确定性失败）必须两端一起关，
// 否则另一方向的 goroutine 会一直挂着，连接永不释放。
func TestPipeWriteErrorClosesBoth(t *testing.T) {
	srcPeer, src := tcpPair(t)
	dst, _ := tcpPair(t)
	if err := dst.Close(); err != nil {
		t.Fatalf("预关闭 dst 失败: %v", err)
	}

	done := make(chan struct{})
	go func() {
		pipe(dst, src, 0, 3, "C->S")
		close(done)
	}()

	if _, err := srcPeer.Write([]byte("x")); err != nil {
		t.Fatalf("写 srcPeer 失败: %v", err)
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatalf("写失败后 pipe 未返回")
	}
	if err := srcPeer.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatalf("设置读超时失败: %v", err)
	}
	if _, err := srcPeer.Read(make([]byte, 1)); err == nil {
		t.Fatalf("src 端仍可读，说明未关闭")
	}
}

// proxy 的契约：双向都通；客户端关闭后，只把写方向传给后端（不主动断开），
// 等后端自己收尾退出后整个 proxy 才返回。这正是「协议无感」的代价与取舍：
// 网关不替后端判断「客户端走了我该不该关连接」。
func TestProxyPropagatesHalfCloseThenReturns(t *testing.T) {
	cPeer, client := tcpPair(t)
	upstream, uPeer := tcpPair(t)

	g := &Gateway{}
	done := make(chan struct{})
	go func() {
		g.proxy(client, upstream, 1)
		close(done)
	}()

	if _, err := cPeer.Write([]byte("ping")); err != nil {
		t.Fatalf("客户端写失败: %v", err)
	}
	if got := readLine(t, uPeer, 2*time.Second); got != "ping" {
		t.Fatalf("客户端->后端 转发错误: %q", got)
	}
	if _, err := uPeer.Write([]byte("pong")); err != nil {
		t.Fatalf("后端写失败: %v", err)
	}
	if got := readLine(t, cPeer, 2*time.Second); got != "pong" {
		t.Fatalf("后端->客户端 转发错误: %q", got)
	}

	// 客户端关闭 → 后端侧应先收到 EOF（半关闭被传递），而不是整条连接被掐断。
	if err := cPeer.Close(); err != nil {
		t.Fatalf("关闭客户端失败: %v", err)
	}
	if err := uPeer.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatalf("设置读超时失败: %v", err)
	}
	if n, err := uPeer.Read(make([]byte, 8)); err == nil {
		t.Fatalf("后端侧应收到 EOF，实际读到 %d 字节", n)
	}

	// 后端退出（真后端在客户端断开后自己收尾）→ proxy 两个方向都结束并返回。
	if err := uPeer.Close(); err != nil {
		t.Fatalf("关闭后端失败: %v", err)
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatalf("后端关闭后 proxy 未返回（可能有一个方向没退出）")
	}
}

func readLine(t *testing.T, c net.Conn, d time.Duration) string {
	t.Helper()
	if err := c.SetReadDeadline(time.Now().Add(d)); err != nil {
		t.Fatalf("设置读超时失败: %v", err)
	}
	buf := make([]byte, 16)
	n, err := c.Read(buf)
	if err != nil {
		t.Fatalf("读失败: %v", err)
	}
	return string(buf[:n])
}
