package main

import (
	"bufio"
	"net"
	"strings"
	"testing"
	"time"
)

// startFakeBackend 起一个只按给定剧本应答的假后端，返回地址。
// 每个连接交给 handle 处理，handle 返回后连接关闭。
func startFakeBackend(t *testing.T, handle func(c net.Conn, req string)) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("监听失败: %v", err)
	}
	t.Cleanup(func() {
		if err := ln.Close(); err != nil {
			t.Logf("关闭监听: %v", err)
		}
	})
	go func() {
		for {
			c, aerr := ln.Accept()
			if aerr != nil {
				return
			}
			go func(c net.Conn) {
				defer func() {
					if cerr := c.Close(); cerr != nil {
						t.Logf("关闭假后端连接: %v", cerr)
					}
				}()
				// 探测请求一定带 \n；读不到就当作对端提前关闭。
				req, rerr := bufio.NewReader(c).ReadString('\n')
				if rerr != nil && req == "" {
					return
				}
				handle(c, req)
			}(c)
		}
	}()
	return ln.Addr().String()
}

func reply(body string) func(net.Conn, string) {
	return func(c net.Conn, _ string) {
		if _, err := c.Write([]byte(body)); err != nil {
			return
		}
	}
}

func TestProbeHappyPath(t *testing.T) {
	addr := startFakeBackend(t, reply(`{"jsonrpc":"2.0","id":1001,"result":3}`+"\n"))
	if err := probe(addr); err != nil {
		t.Fatalf("正常后端应探测通过，实际: %v", err)
	}
}

// 五项校验必须逐项生效：少校验任何一项，都会把「活着但答错」的后端当成健康，
// 后面所有流量都会转发到一个答非所问的进程上。
func TestProbeRejectsBadResponses(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{"result 不对", `{"jsonrpc":"2.0","id":1001,"result":5}` + "\n", "result"},
		{"id 不回显", `{"jsonrpc":"2.0","id":7,"result":3}` + "\n", "id"},
		{"jsonrpc 版本错", `{"jsonrpc":"1.0","id":1001,"result":3}` + "\n", "jsonrpc"},
		{"不是 JSON", "hello world\n", "JSON"},
		{"没有换行", `{"jsonrpc":"2.0","id":1001,"result":3}`, "读探测响应"},
		{"对端直接关闭", "", "读探测响应"},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			addr := startFakeBackend(t, reply(tc.body))
			err := probe(addr)
			if err == nil {
				t.Fatalf("应探测失败，实际通过")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("错误信息应包含 %q，实际: %v", tc.want, err)
			}
		})
	}
}

// 后端「假死」：端口可连但永不回包。没有读超时的话探测会永久阻塞，
// 健康检查自己就停摆了——这正是它要检测的故障。
func TestProbeTimesOutOnSilentBackend(t *testing.T) {
	addr := startFakeBackend(t, func(c net.Conn, _ string) {
		// 什么都不做：等 probe 的读超时把它自己唤醒。
		buf := make([]byte, 1)
		if _, err := c.Read(buf); err != nil {
			return
		}
	})
	start := time.Now()
	err := probe(addr)
	el := time.Since(start)
	if err == nil {
		t.Fatalf("假死后端应探测失败")
	}
	if !strings.Contains(err.Error(), "读探测响应") {
		t.Fatalf("应是读超时错误，实际: %v", err)
	}
	if el > 3*probeTimeout {
		t.Fatalf("探测耗时 %s，读超时未生效（应约 %s）", el, probeTimeout)
	}
}

func TestProbeDialFailure(t *testing.T) {
	// 127.0.0.1:1 基本不可能有人监听，且失败是即时的。
	if err := probe("127.0.0.1:1"); err == nil {
		t.Fatalf("不可达地址应探测失败")
	}
}

// 摘除/恢复的状态机：连续 3 次失败才摘、连续 2 次成功才恢复、中间一次成功要把失败计数清零。
func TestCheckOneDropAndRecover(t *testing.T) {
	badAddr := "127.0.0.1:1" // 稳定失败
	goodAddr := startFakeBackend(t, reply(`{"jsonrpc":"2.0","id":1001,"result":3}`+"\n"))

	g := &Gateway{}
	b := &Backend{addr: badAddr}
	b.alive.Store(true)

	for i := 1; i < failToDrop; i++ {
		g.checkOne(b)
		if !b.alive.Load() {
			t.Fatalf("连续失败 %d 次就摘除太激进（阈值 %d）", i, failToDrop)
		}
	}
	g.checkOne(b)
	if b.alive.Load() {
		t.Fatalf("连续失败 %d 次后应摘除", failToDrop)
	}
	if got := b.fails.Load(); got < failToDrop {
		t.Fatalf("失败计数应 >= %d，实际 %d", failToDrop, got)
	}

	// 恢复：成功 1 次不够（防抖动 flapping）。
	b.addr = goodAddr
	g.checkOne(b)
	if b.alive.Load() {
		t.Fatalf("连续成功 1 次就恢复会导致抖动 flapping（阈值 %d）", okToRecover)
	}
	g.checkOne(b)
	if !b.alive.Load() {
		t.Fatalf("连续成功 %d 次后应恢复", okToRecover)
	}
}

// 失败后夹一次成功：失败计数必须清零，否则「抖动着失败」会累积成摘除。
func TestCheckOneFailureCounterResetsOnSuccess(t *testing.T) {
	badAddr := "127.0.0.1:1"
	goodAddr := startFakeBackend(t, reply(`{"jsonrpc":"2.0","id":1001,"result":3}`+"\n"))

	g := &Gateway{}
	b := &Backend{addr: badAddr}
	b.alive.Store(true)

	for round := 0; round < 3; round++ {
		g.checkOne(b) // 失败
		b.addr = goodAddr
		g.checkOne(b) // 成功
		b.addr = badAddr
		if !b.alive.Load() {
			t.Fatalf("第 %d 轮：失败与成功交替时不应摘除（fails=%d）", round, b.fails.Load())
		}
	}
	if got := b.fails.Load(); got != 0 {
		t.Fatalf("成功一次后 fails 应清零，实际 %d", got)
	}
}

// probeAll 并发探测所有后端，各自独立判定，互不牵连。
func TestProbeAllJudgesEachBackendIndependently(t *testing.T) {
	good := startFakeBackend(t, reply(`{"jsonrpc":"2.0","id":1001,"result":3}`+"\n"))
	g := &Gateway{backends: []*Backend{{addr: good}, {addr: "127.0.0.1:1"}}}
	for _, b := range g.backends {
		b.alive.Store(true)
	}

	for i := 0; i < failToDrop; i++ {
		g.probeAll()
	}
	if !g.backends[0].alive.Load() {
		t.Fatalf("健康后端被错误摘除")
	}
	if g.backends[1].alive.Load() {
		t.Fatalf("不健康后端应被摘除")
	}
}
