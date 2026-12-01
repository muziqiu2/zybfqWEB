// 压测工具：建立大量房间与连接，观察服务端内存与 CPU。
// 每个房间先 create 拿到服务端分配的房间码，其余成员再 join 进去。
//
// 服务端按来源 IP 限流，所以默认所有连接共用 127.0.0.1，会被并发上限挡住。
// 想模拟大量不同用户，用 -xff-prefix 给每条连接编一个 EO-Connecting-IP
// （服务端需开 -trust-proxy；X-Forwarded-For 服务端已经不信了）。
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

type welcome struct {
	Type    string `json:"type"`
	Room    string `json:"room"`
	Message string `json:"message"`
}

func main() {
	base := flag.String("base", "ws://127.0.0.1:18999/ws", "WS 地址，不带查询串")
	rooms := flag.Int("rooms", 500, "房间数")
	per := flag.Int("per", 2, "每房间连接数")
	hold := flag.Duration("hold", 6*time.Second, "建立后保持多久")
	interval := flag.Duration("interval", 0, "每个连接的发消息间隔，0 表示不发")
	xffPrefix := flag.String("xff-prefix", "", "给每条连接伪造唯一 EO-Connecting-IP，如 10.1")
	flag.Parse()

	var mu sync.Mutex
	var conns []*websocket.Conn
	var wg sync.WaitGroup
	sem := make(chan struct{}, 32)

	var dialFail, limited atomic.Int64
	var seq atomic.Int64

	msg, _ := json.Marshal(map[string]any{
		"type": "sync", "action": "play", "time": 12.5, "rate": 1,
	})

	// nextIP 生成互不相同的地址：前缀 + 低两个八位段。
	nextIP := func() string {
		n := seq.Add(1)
		return fmt.Sprintf("%s.%d.%d", *xffPrefix, (n/256)%256, n%256)
	}

	dial := func(qs string) *websocket.Conn {
		h := http.Header{}
		if *xffPrefix != "" {
			h.Set("EO-Connecting-IP", nextIP())
		}
		c, _, err := websocket.DefaultDialer.Dial(*base+qs, h)
		if err != nil {
			dialFail.Add(1)
			return nil
		}
		return c
	}

	start := time.Now()
	for i := 0; i < *rooms; i++ {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()

			first := dial("?create=1")
			if first == nil {
				return
			}

			var w welcome
			if err := first.ReadJSON(&w); err != nil {
				_ = first.Close()
				return
			}
			if w.Type != "welcome" || w.Room == "" {
				// 被限流或其它拒绝：服务端会先发一条说明再断开
				if w.Type == "rate_limited" || w.Type == "busy" || w.Type == "full" {
					limited.Add(1)
				}
				_ = first.Close()
				return
			}

			mu.Lock()
			conns = append(conns, first)
			mu.Unlock()

			for j := 1; j < *per; j++ {
				c := dial("?room=" + w.Room)
				if c == nil {
					continue
				}
				mu.Lock()
				conns = append(conns, c)
				mu.Unlock()
			}
		}()
	}
	wg.Wait()

	fmt.Printf("目标 %d 房间 / %d 连接，实际建立 %d，被拒 %d，拨号失败 %d，用时 %v\n",
		*rooms, (*rooms)*(*per), len(conns), limited.Load(), dialFail.Load(),
		time.Since(start).Round(time.Millisecond))

	if *interval > 0 {
		stop := make(chan struct{})
		var wg2 sync.WaitGroup
		for _, c := range conns {
			wg2.Add(1)
			go func(c *websocket.Conn) {
				defer wg2.Done()
				t := time.NewTicker(*interval)
				defer t.Stop()
				for {
					select {
					case <-stop:
						return
					case <-t.C:
						if err := c.WriteMessage(websocket.TextMessage, msg); err != nil {
							return
						}
					}
				}
			}(c)
		}
		time.Sleep(*hold)
		close(stop)
		wg2.Wait()
	} else {
		time.Sleep(*hold)
	}

	mu.Lock()
	for _, c := range conns {
		_ = c.Close()
	}
	mu.Unlock()
	fmt.Println("已关闭全部连接")
}
