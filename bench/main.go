// bench：网关压测客户端。用 Go 而不是 Python 版，是因为 CPython 的 GIL 会让多线程
// 压测的客户端先于网关撞到瓶颈，S1-S0 就被客户端自己的排队稀释了；这里每条连接
// 一个 goroutine、连接内严格串行（不开 pipelining），客户端几乎不占 CPU。
// 不碰 TCP_NODELAY：Go 默认已开启，Nagle 会让小请求延迟虚高，默认值正合适。
package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net"
	"sort"
	"sync"
	"time"
)

const reqFmt = `{"jsonrpc":"2.0","id":%d,"method":"math.add","params":[12,30]}` + "\n"

type rpcResponse struct {
	ID     int     `json:"id"`
	Result float64 `json:"result"`
}
type workerResult struct {
	samples     []time.Duration // 容量 reqs，只有成功请求占位
	ok          int
	errs        map[string]int
	first, last time.Time // 首条计时请求发出 / 末条收完
}

func main() {
	addr := flag.String("addr", "127.0.0.1:9000", "目标 host:port")
	conns := flag.Int("conns", 8, "并发连接数")
	reqs := flag.Int("reqs", 2000, "每连接计时请求数")
	warmup := flag.Int("warmup", 200, "每连接预热请求数")
	flag.Parse()
	if *conns <= 0 || *reqs <= 0 || *warmup < 0 {
		log.Fatalf("参数非法: conns=%d reqs=%d warmup=%d", *conns, *reqs, *warmup)
	}

	// 连接先全部建好：拨号失败当场报错，不污染计时区间。
	cl := make([]net.Conn, *conns)
	for i := range cl {
		c, err := net.DialTimeout("tcp", *addr, 5*time.Second)
		if err != nil {
			log.Fatalf("第 %d 条连接拨号失败: %v", i, err)
		}
		defer c.Close()
		cl[i] = c
	}
	results := make([]workerResult, *conns)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i, c := range cl {
		wg.Add(1)
		go func(i int, c net.Conn) {
			defer wg.Done()
			<-start // 栅栏：所有连接同时进入预热，避免有人抢跑
			results[i] = runConn(c, *reqs, *warmup)
		}(i, c)
	}
	close(start)
	wg.Wait()
	report(*conns, *reqs, results)
}

// runConn：先预热（响应照常读完后丢弃），再逐条计时；失败按类型计数、不中断整轮。
func runConn(c net.Conn, reqs, warmup int) workerResult {
	br := bufio.NewReader(c)
	r := workerResult{samples: make([]time.Duration, reqs), errs: make(map[string]int, 5)}
	for i := 0; i < warmup; i++ {
		if _, kind := oneRequest(c, br, i+1, time.Now()); kind != "" {
			log.Fatalf("预热第 %d 条失败: %s", i+1, kind)
		}
	}
	for i := 0; i < reqs; i++ {
		_ = c.SetDeadline(time.Now().Add(30 * time.Second)) // 安全网；在 t0 之前，不计延迟
		t0 := time.Now()
		if i == 0 {
			r.first = t0
		}
		el, kind := oneRequest(c, br, warmup+i+1, t0)
		r.last = time.Now()
		if kind != "" {
			r.errs[kind]++
			continue
		}
		r.samples[r.ok] = el
		r.ok++
	}
	return r
}

// oneRequest：发一条请求并读出完整一行，返回耗时与错误分类（"" 表示成功）。
func oneRequest(c net.Conn, br *bufio.Reader, id int, t0 time.Time) (time.Duration, string) {
	var resp rpcResponse
	var kind string
	if _, err := fmt.Fprintf(c, reqFmt, id); err != nil {
		kind = "write"
	} else if line, err := br.ReadBytes('\n'); err != nil {
		kind = "read"
	} else if err := json.Unmarshal(line, &resp); err != nil {
		kind = "json"
	} else if resp.ID != id {
		kind = "id"
	} else if resp.Result != 42 {
		kind = "result"
	}
	return time.Since(t0), kind
}

func report(conns, reqs int, results []workerResult) {
	all := make([]time.Duration, 0, conns*reqs)
	byKind := make(map[string]int, 5)
	ok, first, last := 0, time.Time{}, time.Time{}
	for _, r := range results {
		all = append(all, r.samples[:r.ok]...)
		ok += r.ok
		for k, v := range r.errs {
			byKind[k] += v
		}
		if !r.first.IsZero() && (first.IsZero() || r.first.Before(first)) {
			first = r.first
		}
		if r.last.After(last) {
			last = r.last
		}
	}
	// 所有连接的样本合并后统一排序取最近秩；不能对各连接的百分位再求平均。
	sort.Slice(all, func(i, j int) bool { return all[i] < all[j] })
	wall := last.Sub(first)
	errN := conns*reqs - ok
	qps := float64(ok) / wall.Seconds()
	fmt.Printf("conns=%d reqs=%d ok=%d err=%d qps=%.1f p50=%s p95=%s p99=%s wall=%.3fs\n",
		conns, reqs, ok, errN, qps, ms(pct(all, 50)), ms(pct(all, 95)), ms(pct(all, 99)), wall.Seconds())
	if errN > 0 {
		fmt.Printf("err_detail write=%d read=%d json=%d id=%d result=%d\n", byKind["write"], byKind["read"], byKind["json"], byKind["id"], byKind["result"])
	}
}

// pct：最近秩 rank = ceil(p/100*n)。
func pct(s []time.Duration, p int) time.Duration {
	if len(s) == 0 {
		return 0
	}
	rank := (p*len(s) + 99) / 100
	return s[rank-1]
}
func ms(d time.Duration) string { return fmt.Sprintf("%.2fms", float64(d)/float64(time.Millisecond)) }
