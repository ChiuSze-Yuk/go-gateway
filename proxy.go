package main

import (
	"errors"
	"io"
	"log"
	"net"
	"os"
	"sync"
	"time"
)

// proxy 做双向转发：两个方向各一个 goroutine，必须等两个都结束再返回，
// 交给上层统一 Close 两端。这是「半关闭正确」的关键：不能一个方向结束就 Close。
func (g *Gateway) proxy(client, upstream net.Conn, id uint64) {
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		pipe(upstream, client, g.idle, id, "C->S") // 客户端 -> 后端
	}()
	go func() {
		defer wg.Done()
		pipe(client, upstream, g.idle, id, "S->C") // 后端 -> 客户端
	}()
	wg.Wait()
}

// pipe 把 src 的数据搬到 dst。
// idle>0 时是「空闲超时」语义：每轮 Read 前都重设 deadline。
// 若只在建立时设一次，连接会在建立后硬性 idle 秒被砍断，长连接根本活不过一分钟。
func pipe(dst, src net.Conn, idle time.Duration, id uint64, dir string) {
	buf := make([]byte, 32*1024)
	for {
		if idle > 0 {
			// 每次 Read 前重设：持续有数据就永不超时，只有连续 idle 无数据才触发。
			if err := src.SetReadDeadline(time.Now().Add(idle)); err != nil {
				log.Printf("[conn %d] %s 设置读超时失败: %v", id, dir, err)
				closeBoth(src, dst)
				return
			}
		}
		n, rerr := src.Read(buf)
		if n > 0 {
			if _, werr := dst.Write(buf[:n]); werr != nil {
				log.Printf("[conn %d] %s 写失败: %v", id, dir, werr)
				closeBoth(src, dst) // 写失败也要两端一起关，唤醒另一个方向
				return
			}
		}
		if rerr != nil {
			switch {
			case errors.Is(rerr, os.ErrDeadlineExceeded):
				// 空闲超时：必须两端一起关。若只 return 不关，另一个方向要等它自己的
				// idle 超时才退出，实际释放时间变成 2×idle，验收会失败。
				log.Printf("[conn %d] %s 空闲超时(%s)，关闭两端", id, dir, idle)
				closeBoth(src, dst)
				return
			case rerr == io.EOF:
				// 对端不再发送：只半关本方向写，另一方向继续把剩余数据送完
				if err := closeWrite(dst); err != nil {
					log.Printf("[conn %d] %s 半关闭失败: %v", id, dir, err)
				}
				return
			default:
				// 其他读错误：同样两端全关
				log.Printf("[conn %d] %s 读失败: %v", id, dir, rerr)
				closeBoth(src, dst)
				return
			}
		}
	}
}

// closeBoth 同时关闭两端，让两个方向的 goroutine 都能立刻退出。
// 关闭可能被两边并发调用，重复 Close 会返回 "use of closed"，属正常，只记日志。
func closeBoth(a, b net.Conn) {
	for _, c := range []net.Conn{a, b} {
		if err := c.Close(); err != nil {
			log.Printf("关闭连接时出错（可能已被另一端关闭，属正常）: %v", err)
		}
	}
}

// closeWrite 只关闭写方向。net.Conn 接口本身没有 CloseWrite，
// 需要断言成 *net.TCPConn；非 TCP（理论上不会发生）时什么也不做，由外层 Close 兜底。
func closeWrite(c net.Conn) error {
	if tc, ok := c.(*net.TCPConn); ok {
		return tc.CloseWrite()
	}
	return nil
}
