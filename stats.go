package main

import (
	"encoding/json"
	"log"
	"net/http"
	"time"
)

// statsResponse 是 /stats 的固定输出结构（字段名不要改）。
//
// 注意这里没有 qps / rps / latency / p99：网关是连接级代理，它不解析 JSON-RPC，
// 根本看不到「一条连接里跑了几个请求」「一个请求从何时到何时」。
// 要报 QPS 和延迟就得解析请求边界，那会破坏「协议无感」这个最重要的取舍。
// QPS 与延迟只能由压测客户端给出——那才是唯一诚实的来源。
type statsResponse struct {
	UptimeSeconds          int64          `json:"uptime_seconds"`
	Listen                 string         `json:"listen"`
	LB                     string         `json:"lb"`
	AcceptedTotal          int64          `json:"accepted_total"`
	ActiveConns            int            `json:"active_conns"`
	RejectedNoBackendTotal int64          `json:"rejected_no_backend_total"`
	DialFailTotal          int64          `json:"dial_fail_total"`
	ForceClosedTotal       int64          `json:"force_closed_total"`
	Backends               []backendStats `json:"backends"`
}

// backendStats 是单个后端的连接级快照。
type backendStats struct {
	Addr   string `json:"addr"`
	Alive  bool   `json:"alive"`
	Active int64  `json:"active"`
	Total  int64  `json:"total"`
	Fails  int64  `json:"fails"`
}

// handleStats 每次请求现场读原子量拼快照：不加锁、不缓存，
// 所以「刚建的连接立刻在 stats 里可见」，也不用担心缓存过期。
func (g *Gateway) handleStats(w http.ResponseWriter, r *http.Request) {
	resp := statsResponse{
		UptimeSeconds:          int64(time.Since(g.start).Seconds()),
		Listen:                 g.listenAddr,
		LB:                     g.lb,
		AcceptedTotal:          g.accepted.Load(),
		ActiveConns:            g.activeCount(), // 复用优雅关闭那张连接表，不另建计数器
		RejectedNoBackendTotal: g.rejected.Load(),
		DialFailTotal:          g.dialFail.Load(),
		ForceClosedTotal:       g.forceClosed.Load(),
	}
	// backends 切片启动后只读、不排序，直接遍历就是启动参数的顺序。
	resp.Backends = make([]backendStats, 0, len(g.backends))
	for _, b := range g.backends {
		resp.Backends = append(resp.Backends, backendStats{
			Addr:   b.addr,
			Alive:  b.alive.Load(),
			Active: b.active.Load(),
			Total:  b.total.Load(),
			Fails:  b.fails.Load(),
		})
	}

	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		log.Printf("[stats] 写响应失败: %v", err)
	}
}

// serveStats 在独立端口提供 GET /stats。
//
// 必须显式 new 一个 mux 传给 http.Server，绝不能用 ListenAndServe(addr, nil)：
// nil 就是 http.DefaultServeMux，而 import _ "net/http/pprof" 正把
// /debug/pprof/ 注册在它上面。那样 -stats :9100 会连带暴露 pprof，
// 等于在统计端口开了个能 dump 全部 goroutine 栈的后门。
func serveStats(addr string, g *Gateway) {
	mux := http.NewServeMux()
	mux.HandleFunc("/stats", g.handleStats)
	srv := &http.Server{Addr: addr, Handler: mux}
	log.Printf("stats 监听 %s（GET /stats）", addr)
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Printf("stats 服务退出: %v", err)
	}
}
