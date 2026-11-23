package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"sync"
	"time"
)

const (
	// 探测请求：README/源码确认 params 必须是数组（服务端 validate_request 强制 is_array()）。
	probeRequest = `{"jsonrpc":"2.0","id":1001,"method":"math.add","params":[1,2]}` + "\n"
	probeID      = 1001
	probeWant    = 3.0
	probeTimeout = time.Second // 拨号、读取各 1s
	failToDrop   = 3           // 连续失败 3 次 → 摘除
	okToRecover  = 2           // 连续成功 2 次 → 恢复（不要 1 次就恢复，抖动会 flapping）
)

// probeResp 只取校验需要的字段。
type probeResp struct {
	JSONRPC string  `json:"jsonrpc"`
	ID      int     `json:"id"`
	Result  float64 `json:"result"`
}

// healthLoop 每隔 interval 并发探测所有后端；ctx 用于 3c 优雅关闭时打断。
func (g *Gateway) healthLoop(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	g.probeAll() // 启动先探一次，避免空窗期把死后端当成活的
	for {
		select {
		case <-ctx.Done():
			log.Printf("健康检查结束")
			return
		case <-ticker.C:
			g.probeAll()
		}
	}
}

// probeAll 并发探测所有后端。
// 硬约束：backends 切片启动后只读，绝不增删元素；健康状态只体现在 alive 上，
// 否则会和 roundrobin「按索引取模」的语义冲突，而且增删切片本身就是 data race。
func (g *Gateway) probeAll() {
	var wg sync.WaitGroup
	for _, b := range g.backends {
		wg.Add(1)
		go func(b *Backend) {
			defer wg.Done()
			g.checkOne(b)
		}(b)
	}
	wg.Wait()
}

// checkOne 探测一个后端，按连续成败决定摘除/恢复（只在状态翻转时打日志）。
func (g *Gateway) checkOne(b *Backend) {
	if err := probe(b.addr); err != nil {
		b.oks.Store(0)
		if n := b.fails.Add(1); n >= failToDrop && b.alive.Load() {
			b.alive.Store(false)
			log.Printf("[health] 后端 %s 摘除（连续失败 %d 次，最后一次: %v）", b.addr, n, err)
		}
		return
	}
	b.fails.Store(0)
	if n := b.oks.Add(1); n >= okToRecover && !b.alive.Load() {
		b.alive.Store(true)
		log.Printf("[health] 后端 %s 恢复（连续成功 %d 次）", b.addr, n)
	}
}

// probe 对单个后端发一次真实 math.add，五项校验全过才返回 nil：
// 1s 内读到以 \n 结尾的一行 → 可 JSON 解析 → jsonrpc=="2.0" → id==1001 → result==3。
func probe(addr string) error {
	conn, err := net.DialTimeout("tcp", addr, probeTimeout)
	if err != nil {
		return fmt.Errorf("拨号失败: %w", err)
	}
	// 后端假死时端口可能仍可连却不回数据；没有读超时，探测会永久阻塞，
	// 把健康检查本身弄停摆——而这恰恰是它要检测的故障。
	if err := conn.SetReadDeadline(time.Now().Add(probeTimeout)); err != nil {
		if cerr := conn.Close(); cerr != nil {
			log.Printf("[health] 关闭探测连接 %s 失败: %v", addr, cerr)
		}
		return fmt.Errorf("设置读超时失败: %w", err)
	}
	defer func() {
		if cerr := conn.Close(); cerr != nil {
			log.Printf("[health] 关闭探测连接 %s 失败: %v", addr, cerr)
		}
	}()

	if _, err := conn.Write([]byte(probeRequest)); err != nil {
		return fmt.Errorf("写探测请求失败: %w", err)
	}

	// 按 \n 分帧读：不能假设一次 Read 就能拿到完整响应。
	line, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		return fmt.Errorf("读探测响应失败: %w", err)
	}
	var resp probeResp
	if err := json.Unmarshal([]byte(line), &resp); err != nil {
		return fmt.Errorf("响应不是合法 JSON: %w", err)
	}
	if resp.JSONRPC != "2.0" {
		return fmt.Errorf("jsonrpc=%q，期望 \"2.0\"", resp.JSONRPC)
	}
	if resp.ID != probeID {
		return fmt.Errorf("id=%d，期望 %d", resp.ID, probeID)
	}
	if resp.Result != probeWant {
		return fmt.Errorf("result=%v，期望 %v", resp.Result, probeWant)
	}
	return nil
}
