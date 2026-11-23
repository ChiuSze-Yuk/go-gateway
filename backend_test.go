package main

import (
	"sync/atomic"
	"testing"
)

// newTestBackends 造 n 个后端，地址只用名字占位（pick 不拨号，只看 alive/active）。
func newTestBackends(names ...string) []*Backend {
	bs := make([]*Backend, 0, len(names))
	for _, n := range names {
		b := &Backend{addr: n}
		b.alive.Store(true)
		bs = append(bs, b)
	}
	return bs
}

// addrs 把选中结果转成地址串，便于整体比较序列。
func addrs(picked []*Backend) []string {
	out := make([]string, 0, len(picked))
	for _, b := range picked {
		if b == nil {
			out = append(out, "<nil>")
			continue
		}
		out = append(out, b.addr)
	}
	return out
}

func pickN(bs []*Backend, lb string, rr *atomic.Uint64, n int) []*Backend {
	out := make([]*Backend, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, pick(bs, lb, rr))
	}
	return out
}

func TestPickRoundRobinAllAlive(t *testing.T) {
	bs := newTestBackends("A", "B", "C")
	var rr atomic.Uint64
	got := addrs(pickN(bs, "roundrobin", &rr, 6))
	want := []string{"A", "B", "C", "A", "B", "C"}
	if !equal(got, want) {
		t.Fatalf("顺序不对: got %v want %v", got, want)
	}
}

// 死掉的 B 必须被跳过，且游标继续前进（不能原地打转）。
// 期望序列是按实现推出来的：A, C, C, A, C, C。
func TestPickRoundRobinSkipsDead(t *testing.T) {
	bs := newTestBackends("A", "B", "C")
	bs[1].alive.Store(false)
	var rr atomic.Uint64
	got := addrs(pickN(bs, "roundrobin", &rr, 6))
	want := []string{"A", "C", "C", "A", "C", "C"}
	if !equal(got, want) {
		t.Fatalf("跳过死后端的结果不对: got %v want %v", got, want)
	}
}

func TestPickRoundRobinAllDead(t *testing.T) {
	bs := newTestBackends("A", "B")
	for _, b := range bs {
		b.alive.Store(false)
	}
	var rr atomic.Uint64
	if b := pick(bs, "roundrobin", &rr); b != nil {
		t.Fatalf("全部不存活时应返回 nil，实际 %s", b.addr)
	}
}

// 冷启动时 active 全为 0：若直接取最小值就会永远压第一个后端，
// 所以平局必须用轮询打散。这条用例守住的正是那个 bug。
func TestPickLeastConnTieBreaksEvenly(t *testing.T) {
	bs := newTestBackends("A", "B", "C")
	var rr atomic.Uint64
	got := addrs(pickN(bs, "leastconn", &rr, 6))

	count := map[string]int{}
	for _, a := range got {
		count[a]++
	}
	for _, name := range []string{"A", "B", "C"} {
		if count[name] != 2 {
			t.Fatalf("平局应均分 2/2/2，实际 %v（序列 %v）", count, got)
		}
	}
}

func TestPickLeastConnPrefersIdle(t *testing.T) {
	bs := newTestBackends("busy", "idle1", "idle2")
	bs[0].active.Store(3)
	bs[1].active.Store(1)
	bs[2].active.Store(1)
	var rr atomic.Uint64
	got := addrs(pickN(bs, "leastconn", &rr, 4))
	for _, a := range got {
		if a == "busy" {
			t.Fatalf("active=3 的后端不该被选中，实际序列 %v", got)
		}
	}
	count := map[string]int{}
	for _, a := range got {
		count[a]++
	}
	if count["idle1"] != 2 || count["idle2"] != 2 {
		t.Fatalf("两个 idle 后端应各分 2 次，实际 %v", count)
	}
}

// active 最小但已摘除的后端不能被选中——leastconn 不能绕过健康状态。
func TestPickLeastConnSkipsDeadEvenIfIdlest(t *testing.T) {
	bs := newTestBackends("dead", "live")
	bs[0].alive.Store(false)
	bs[1].active.Store(9)
	var rr atomic.Uint64
	for i := 0; i < 3; i++ {
		if b := pick(bs, "leastconn", &rr); b == nil || b.addr != "live" {
			t.Fatalf("应选中 live，实际 %v", b)
		}
	}
}

func TestPickEmptyAndAllDeadLeastConn(t *testing.T) {
	var rr atomic.Uint64
	if b := pick(nil, "leastconn", &rr); b != nil {
		t.Fatalf("空列表应返回 nil，实际 %s", b.addr)
	}
	bs := newTestBackends("A")
	bs[0].alive.Store(false)
	if b := pick(bs, "leastconn", &rr); b != nil {
		t.Fatalf("全部不存活时应返回 nil，实际 %s", b.addr)
	}
}

// 未识别的策略走 roundrobin 分支（main 里已校验入参，这里锁住默认行为）。
func TestPickUnknownLBDefaultsToRoundRobin(t *testing.T) {
	bs := newTestBackends("A", "B")
	var rr atomic.Uint64
	got := addrs(pickN(bs, "whatever", &rr, 4))
	want := []string{"A", "B", "A", "B"}
	if !equal(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}
}

func equal(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
