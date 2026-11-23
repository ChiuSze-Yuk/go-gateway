package main

import (
	"context"
	"flag"
	"log"
	"net"
	"net/http"
	_ "net/http/pprof" // 注册 /debug/pprof/ 到 http.DefaultServeMux
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

func main() {
	listen := flag.String("listen", ":9000", "网关监听地址")
	backendsStr := flag.String("backends", "", "逗号分隔的后端地址，如 127.0.0.1:8801,127.0.0.1:8802")
	lb := flag.String("lb", "roundrobin", "负载均衡策略：roundrobin 或 leastconn")
	dialTimeout := flag.Duration("dial-timeout", 2*time.Second, "拨后端超时")
	idleTimeout := flag.Duration("idle-timeout", 60*time.Second, "连接空闲超时（两个方向均 idle 该时长即关闭）")
	pprofAddr := flag.String("pprof", "", "pprof HTTP 监听地址，如 :6060；空字符串表示关闭")
	statsAddr := flag.String("stats", "", "stats HTTP 监听地址，如 :9100；空字符串表示关闭")
	healthInterval := flag.Duration("health-interval", 2*time.Second, "健康检查间隔")
	grace := flag.Duration("grace", 10*time.Second, "优雅关闭宽限期（到期强制断开剩余连接）")
	flag.Parse()

	if *backendsStr == "" {
		log.Fatal("-backends 不能为空")
	}
	if *lb != "roundrobin" && *lb != "leastconn" {
		log.Fatalf("-lb 仅支持 roundrobin 或 leastconn，收到 %q", *lb)
	}
	// 两个 HTTP 端口填成同一个必然有一个起不来；显式报错，别让后启动的那个静默失败。
	if *statsAddr != "" && *statsAddr == *pprofAddr {
		log.Fatalf("-stats 与 -pprof 地址相同（%s），端口冲突", *statsAddr)
	}

	var backends []*Backend
	for _, addr := range strings.Split(*backendsStr, ",") {
		addr = strings.TrimSpace(addr)
		if addr == "" {
			continue
		}
		b := &Backend{addr: addr}
		b.alive.Store(true) // 启动先默认存活，首轮健康检查会纠正
		backends = append(backends, b)
	}
	if len(backends) == 0 {
		log.Fatal("没有有效的后端地址")
	}

	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		log.Fatalf("监听 %s 失败: %v", *listen, err)
	}

	g := &Gateway{
		ln:         ln,
		backends:   backends,
		lb:         *lb,
		listenAddr: *listen,
		start:      time.Now(),
		dial:       *dialTimeout,
		idle:       *idleTimeout,
		conns:      make(map[uint64]net.Conn),
	}

	// pprof 必须用独立端口：-listen 是裸 TCP 代理监听，不是 HTTP 服务，
	// 不能把 /debug/pprof 挂到它上面。空字符串表示关闭。
	if *pprofAddr != "" {
		go func() {
			log.Printf("pprof 监听 %s（访问 /debug/pprof/）", *pprofAddr)
			if err := http.ListenAndServe(*pprofAddr, nil); err != nil {
				log.Printf("pprof 服务退出: %v", err)
			}
		}()
	}

	// /stats：独立端口 + 独立 mux（原因见 stats.go 的注释，简单说就是不能复用
	// DefaultServeMux，否则会把 pprof 一起暴露出去）。空字符串表示关闭。
	if *statsAddr != "" {
		go serveStats(*statsAddr, g)
	}

	// 健康检查：ctx 可被优雅关闭取消；healthDone 用来确认它的 goroutine 已退出。
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	healthDone := make(chan struct{})
	go func() {
		defer close(healthDone)
		g.healthLoop(ctx, *healthInterval)
	}()

	log.Printf("网关监听 %s，后端 %d 个，策略 %s，空闲超时 %s，健康检查间隔 %s，宽限 %s",
		*listen, len(backends), *lb, *idleTimeout, *healthInterval, *grace)

	// serve 放到独立 goroutine，主 goroutine 负责信号与优雅关闭编排。
	serveDone := make(chan error, 1)
	go func() { serveDone <- g.serve() }()

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	select {
	case err := <-serveDone:
		// serve 自己退出了（正常只会在主动关闭时），收尾健康检查后按结果退出。
		cancel()
		<-healthDone
		if err != nil {
			log.Fatalf("serve 退出: %v", err)
		}
		return
	case sig := <-sigCh:
		log.Printf("收到信号 %v，开始优雅关闭", sig)
	}

	// 第二次信号 → 立即强关全部并退出（用户连按 Ctrl+C 时别再等宽限期）。
	go func() {
		sig := <-sigCh
		log.Printf("再次收到信号 %v，立即强制关闭", sig)
		n := g.forceCloseAll()
		log.Printf("强制关闭 %d 条在途连接，退出", n)
		os.Exit(1)
	}()

	g.gracefulShutdown(*grace, cancel, healthDone, serveDone)
}
