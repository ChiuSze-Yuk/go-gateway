package main

import (
	"log"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

// Gateway 持有监听器、后端列表与运行期配置。
type Gateway struct {
	ln         net.Listener
	backends   []*Backend
	lb         string
	listenAddr string    // -listen 原始值，/stats 原样回显
	start      time.Time // 启动时间，用于 uptime_seconds

	rr       atomic.Uint64  // roundrobin 游标
	dial     time.Duration  // 拨后端超时
	idle     time.Duration  // 连接空闲超时（每方向连续 idle 无数据即关闭）
	connID   atomic.Uint64  // 连接自增 ID
	wg       sync.WaitGroup // 在途连接（优雅关闭时等待）
	quitting atomic.Bool    // 是否正在退出

	// 连接级统计（只读原子量，供 /stats 现场拼快照；一律是「连接」口径，不是请求口径）。
	accepted    atomic.Int64 // Accept 成功的连接数（含随后被拒/拨号失败的）
	rejected    atomic.Int64 // pick 返回 nil（无可用后端）被拒的连接数
	dialFail    atomic.Int64 // 拨后端失败次数（不含健康检查的拨号，那个记在 backends[].fails）
	forceClosed atomic.Int64 // 优雅关闭时强制关闭的连接数

	connsMu sync.Mutex          // 保护 conns
	conns   map[uint64]net.Conn // 活跃连接表：优雅关闭时据此强制关闭
}

// serve 循环 Accept，每条连接交给一个 goroutine 处理。
func (g *Gateway) serve() error {
	for {
		client, err := g.ln.Accept()
		if err != nil {
			if g.quitting.Load() {
				return nil // 主动关闭，正常退出
			}
			// Accept 出错通常可重试，打日志后继续，避免一条坏连接拖垮整个循环。
			// 但必须先小睡再 continue：fd 耗尽（EMFILE）时 Accept 会立即失败，
			// 裸 continue 会变成 100% CPU 忙等；睡 10ms 把它压成温和轮询。
			log.Printf("accept 失败: %v", err)
			time.Sleep(10 * time.Millisecond)
			continue
		}
		// accepted 统计的是 TCP 已建立的连接，所以放在 Accept 成功之后、
		// 任何「可能被拒绝」的判断之前：后面 pick 失败/拨号失败也照样计一次。
		g.accepted.Add(1)
		id := g.connID.Add(1)
		// 注册在 handleConn 开始前；shutdown 会先等 serve 退出再 wg.Wait，
		// 所以这里的 track/wg.Add 一定发生在 Wait 之前，不会漏掉新连接。
		g.track(id, client)
		g.wg.Add(1)
		go func() {
			defer g.wg.Done()
			g.handleConn(client, id)
		}()
	}
}

// handleConn 为一条客户端连接选后端、拨号、双向转发。
func (g *Gateway) handleConn(client net.Conn, id uint64) {
	// defer 是 LIFO：先关客户端连接，再 untrack，保证注销时连接已关闭。
	defer g.untrack(id)
	defer func() {
		// 可能已被优雅关闭流程强制关过，重复 Close 报错属正常，仅记录。
		if err := client.Close(); err != nil {
			log.Printf("[conn %d] 关闭客户端连接: %v", id, err)
		}
	}()

	// 说明：网关是连接级代理、声明协议无感，这里故意不伪造协议响应。
	// 若硬编一个 JSON-RPC -32603，客户端会误以为请求已被处理过；
	// 直接关连接、让客户端自己感知失败，比伪造响应更诚实。
	b := pick(g.backends, g.lb, &g.rr)
	if b == nil {
		g.rejected.Add(1)
		log.Printf("[conn %d] 没有可用后端，直接关闭", id)
		return
	}

	upstream, err := net.DialTimeout("tcp", b.addr, g.dial)
	if err != nil {
		g.dialFail.Add(1)
		log.Printf("[conn %d] 连接后端 %s 失败，直接关闭: %v", id, b.addr, err)
		return
	}
	defer func() {
		if err := upstream.Close(); err != nil {
			log.Printf("[conn %d] 关闭后端连接: %v", id, err)
		}
	}()

	b.total.Add(1)
	b.active.Add(1)
	defer b.active.Add(-1)
	log.Printf("[conn %d] -> 后端 %s", id, b.addr)

	g.proxy(client, upstream, id)
	log.Printf("[conn %d] 关闭", id)
}
