package main

import "sync/atomic"

// Backend 表示一个后端实例。
// 地址在启动后不再变化，所以 addr 只读、无需加锁。
type Backend struct {
	addr   string       // 形如 127.0.0.1:8801
	alive  atomic.Bool  // 是否存活；Phase 2 无健康检查，创建时置 true
	active atomic.Int64 // 当前连接数（Phase 4 的 leastconn 用）
	total  atomic.Int64 // 累计分配到的连接数
	fails  atomic.Int64 // 健康检查连续失败次数
	oks    atomic.Int64 // 健康检查连续成功次数（连续 2 次才恢复，避免 flapping）
}

// pick 按策略挑一个存活后端；返回 nil 表示当前没有可用后端。
// 策略只有两种：roundrobin（默认）与 leastconn（Phase 4a）。
func pick(backends []*Backend, lb string, rr *atomic.Uint64) *Backend {
	if len(backends) == 0 {
		return nil
	}
	if lb == "leastconn" {
		return pickLeastConn(backends, rr)
	}

	n := uint64(len(backends))
	// roundrobin：原子自增当游标，天然并发安全，不用加锁。
	start := rr.Add(1) - 1
	for i := uint64(0); i < n; i++ {
		b := backends[(start+i)%n]
		if b.alive.Load() {
			return b
		}
	}
	return nil
}

// pickLeastConn 在存活后端里挑 active 最小的；平局用轮询打散。
//
// 为什么平局要轮询：冷启动时所有后端 active 都是 0，若直接取最小值，
// 就会永远返回第一个（8801），流量全压一台，leastconn 反而变成单点。
// 候选按 backends 的原始切片顺序收集，所以同样的输入每次结果都一样，可复现。
//
// 已知限制：active 的 Add(1) 在拨号成功之后，而这里在拨号之前选，
// 所以「正在拨号中」的连接不计入 active。瞬时并发建连时大家可能都看到
// active=0，靠下面的轮询打散仍然均匀；只有各后端 Dial 耗时差异很大时
// 才会短暂不均。不把 Add(1) 提前，是因为那样拨号失败就必须记得 Add(-1)，
// 漏一处就是永久泄漏的计数——比短暂不均危险得多。
func pickLeastConn(backends []*Backend, rr *atomic.Uint64) *Backend {
	var cands []*Backend // 当前 active 最小的所有存活后端，按切片顺序
	var min int64
	found := false
	for _, b := range backends {
		if !b.alive.Load() {
			continue
		}
		n := b.active.Load()
		if !found || n < min {
			found = true
			min = n
			cands = []*Backend{b} // 发现更小的，候选重置为它
			continue
		}
		if n == min {
			cands = append(cands, b) // 平局，加入候选
		}
	}
	if len(cands) == 0 {
		return nil // 全部不存活
	}
	// 平局打散：复用 roundrobin 的游标。冷启动时所有后端 active=0，靠它把流量均匀撒开。
	// 注意"均匀"不等于"严格均分"：用真后端时拨号耗时不同，若干个请求会在同一窗口内
	// 都看到相同的计数（见上面的已知限制），6 条连接实测多为 3/3，偶尔 4/2。
	return cands[(rr.Add(1)-1)%uint64(len(cands))]
}
