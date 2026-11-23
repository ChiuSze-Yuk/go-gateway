package main

import (
	"context"
	"log"
	"net"
	"time"
)

// track 登记一条活跃连接（Accept 成功后、handleConn 开始前调用）。
func (g *Gateway) track(id uint64, c net.Conn) {
	g.connsMu.Lock()
	g.conns[id] = c
	g.connsMu.Unlock()
}

// untrack 注销连接（handleConn 的 defer 里调用）。
func (g *Gateway) untrack(id uint64) {
	g.connsMu.Lock()
	delete(g.conns, id)
	g.connsMu.Unlock()
}

// activeCount 返回当前活跃连接数。
func (g *Gateway) activeCount() int {
	g.connsMu.Lock()
	defer g.connsMu.Unlock()
	return len(g.conns)
}

// forceCloseAll 强制关闭活跃连接表里的全部连接，返回条数。
// 先复制一份再解锁：不持锁做 Close，避免 Close 阻塞期间卡住其它连接操作。
func (g *Gateway) forceCloseAll() int {
	g.connsMu.Lock()
	conns := make([]net.Conn, 0, len(g.conns))
	for _, c := range g.conns {
		conns = append(conns, c)
	}
	g.connsMu.Unlock()

	for _, c := range conns {
		if err := c.Close(); err != nil {
			log.Printf("强制关闭连接失败: %v", err)
		}
	}
	// 计数放在函数内部：优雅关闭超时、第二次信号都会调到这里，
	// 让两个调用方各自累加必然漏一处。
	g.forceClosed.Add(int64(len(conns)))
	return len(conns)
}

// gracefulShutdown 优雅关闭，顺序：关 listener → 停健康检查 → drain → 退出。
// drain 语义不是「等所有连接自然结束」——连接级代理是长连接、可能存活数小时，
// 等不完；而是给固定宽限窗口照常服务，窗口到期就强关剩余连接。
func (g *Gateway) gracefulShutdown(grace time.Duration, cancelHealth context.CancelFunc, healthDone <-chan struct{}, serveDone <-chan error) {
	// 先置 quitting，再关 listener：serve() 的 Accept 出错会走 return nil，不打错误日志刷屏。
	g.quitting.Store(true)
	if err := g.ln.Close(); err != nil {
		log.Printf("关闭监听失败: %v", err)
	}
	// 等 serve 循环真正退出，确保不再有新连接被 track / wg.Add；
	// 否则会形成「wg.Wait 之后又 wg.Add」的竞态，漏掉新连接。
	if err := <-serveDone; err != nil {
		log.Printf("serve 退出异常: %v", err)
	}
	log.Printf("已停止接受新连接")

	// 停健康检查，并等它的 goroutine 真正退出。
	cancelHealth()
	<-healthDone
	log.Printf("已停止健康检查")

	log.Printf("等待 %d 条在途连接（宽限 %s）", g.activeCount(), grace)
	done := make(chan struct{})
	go func() {
		g.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		log.Printf("在途连接已全部结束")
	case <-time.After(grace):
		// 绝不能裸 wg.Wait()：长连接可能存活数小时，等不完会让进程永久 hang；
		// 宽限期一到就强关剩余连接，逼它们立刻返回。
		n := g.forceCloseAll()
		log.Printf("宽限期到，强制关闭 %d 条在途连接", n)
		<-done // 强关后 handleConn 很快返回，等它们收尾再退出
	}
	log.Printf("网关退出")
}
