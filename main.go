// 自由播放器服务端。
//
// 一个二进制同时做三件事：托管前端静态文件、提供 WebSocket 房间、
// 给出健康检查端点。房间状态只在内存里，不落库。
//
// 部署方式：源站只监听 HTTP，TLS 由前面的 EdgeOne 边缘节点终止，
// 浏览器侧走 wss:// 到边缘，边缘用 ws:// 回源。本服务不处理证书。
package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/gorilla/websocket"

	"github.com/muziqiu2/zybfqWEB/internal/limit"
	"github.com/muziqiu2/zybfqWEB/internal/room"
)

//go:embed web
var webFS embed.FS

//go:embed VERSION
var versionFile string

// version 的唯一真相源是仓库根目录的 VERSION 文件：改版本号只动那一个文件，
// 二进制、/healthz、启动日志三处自动跟着走，不会出现「代码说 3.0、页面说 3.1」。
var version = strings.TrimSpace(versionFile)

const (
	writeWait  = 10 * time.Second
	pongWait   = 60 * time.Second
	pingPeriod = 25 * time.Second

	// legacyCSSToSite 是旧站样式表路径，收到就 301 到现用的 site.css。
	legacyCSSToSite = "/assets/css/main.css"
)

// CheckOrigin 一律放行：这个服务没有登录态，房间码本身就是凭证，
// 不存在「借用户 Cookie 发起跨站请求」的攻击面。
var upgrader = websocket.Upgrader{
	ReadBufferSize:  1024,
	WriteBufferSize: 1024,
	CheckOrigin:     func(*http.Request) bool { return true },
}

func main() {
	addr := flag.String("addr", envOr("ADDR", ":8080"), "HTTP 监听地址，源站只跑明文，TLS 在 CDN 边缘终止")
	hosts := flag.String("host", envOr("HOST", ""), "允许的 Host，逗号分隔；留空不校验。套 CDN 时填域名，挡住直接用 IP 扫进来的请求")
	trustProxy := flag.Bool("trust-proxy", envOr("TRUST_PROXY", "") == "1", "从 EO-Connecting-IP 取真实客户端 IP（需 CDN 回源携带该头）")
	originSecret := flag.String("origin-secret", envOr("ORIGIN_SECRET", ""), "回源密钥：要求请求带 X-Origin-Secret，挡住绕过 CDN 直连源站，留空不校验")
	maxConns := flag.Int("max-conns-per-ip", envInt("MAX_CONNS_PER_IP", 24), "单个 IP 并发连接上限，0 表示不限")
	maxBuilds := flag.Int("max-builds-per-ip", envInt("MAX_BUILDS_PER_IP", 6), "单个 IP 每分钟新建房间数上限，0 表示不限")
	showVersion := flag.Bool("version", false, "打印版本号后退出")
	flag.Parse()

	if *showVersion {
		fmt.Println(version)
		return
	}

	sub, err := fs.Sub(webFS, "web")
	if err != nil {
		log.Fatalf("静态资源嵌入失败: %v", err)
	}

	hub := room.NewHub()
	limiter := limit.New(*maxConns, *maxBuilds, time.Minute)

	go func() {
		ticker := time.NewTicker(room.SweepEvery)
		defer ticker.Stop()
		for range ticker.C {
			if n := hub.Sweep(); n > 0 {
				log.Printf("回收空房间 %d 个", n)
			}
			limiter.Sweep(time.Now())
		}
	}()

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", healthz(hub, limiter))
	mux.HandleFunc("/ws", handleWS(hub, limiter, *trustProxy))
	mux.Handle("/", withCache(http.FileServer(http.FS(sub)), buildETags(sub)))

	// 中间件顺序：安全头 → 回源密钥 → Host 校验 → 访问日志 → 业务。
	// 密钥在最外层，伪造来源的请求连 Host 都不用看。
	// 安全头再包一层，403 与 421 的响应也带得上。
	var handler http.Handler = mux
	handler = logRequests(handler, *trustProxy)
	handler = guardHost(handler, *hosts)
	handler = guardOrigin(handler, *originSecret)
	handler = securityHeaders(handler)

	srv := &http.Server{
		Addr:              *addr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		WriteTimeout:      0, // WebSocket 长连接需要，不能设
		IdleTimeout:       120 * time.Second,
	}

	go func() {
		log.Printf("自由播放器 v%s 已启动，监听 %s（明文 HTTP，TLS 由 CDN 边缘终止）", version, *addr)
		if *hosts != "" {
			log.Printf("只接受 Host: %s", *hosts)
		}
		if *originSecret != "" {
			log.Print("已启用回源密钥校验")
		}
		log.Printf("单 IP 限制：并发 %d 条，每分钟建房 %d 个", *maxConns, *maxBuilds)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("服务异常退出: %v", err)
		}
	}()

	// 等一个退出信号，给正在看的房间留几秒收尾。
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	<-stop

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(ctx)
	log.Print("已停止")
}

// healthz 给 Uptime Kuma 用：免认证、不缓存。
// 默认只回一句 ok；业务量（房间数、在线数、限流表规模）只给本机自查，
// 免得任何人扫一下就能读出站点现在的负载。
func healthz(hub *room.Hub, limiter *limit.Limiter) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")

		// 只看 RemoteAddr，不看 ?detail=1 本身：参数谁都能加。
		// 这里也不能用 clientIP——开了 -trust-proxy 之后它返回的是 CDN 传来的头，
		// 伪造一个 127.0.0.1 就能把统计读走。
		if r.URL.Query().Get("detail") != "1" || !isLoopback(r.RemoteAddr) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok":      true,
				"version": version,
				"time":    time.Now().Format(time.RFC3339),
			})
			return
		}

		rooms, online := hub.Stats()
		ips, conns := limiter.Stats()
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":      true,
			"version": version,
			"rooms":   rooms,
			"online":  online,
			"ips":     ips,
			"limiter": conns,
			"time":    time.Now().Format(time.RFC3339),
		})
	}
}

func handleWS(hub *room.Hub, limiter *limit.Limiter, trustProxy bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		wantCreate := q.Get("create") == "1"
		code := normalizeCode(q.Get("room"))
		ip := clientIP(r, trustProxy)

		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return // Upgrade 自己已经写过响应
		}

		// 并发连接闸门放在 Upgrade 之后：浏览器拿不到 429 的正文，
		// 只有走 WS 消息它才知道自己是被限流了，而不是网络坏了。
		if !limiter.Acquire(ip) {
			closeWith(conn, "rate_limited", "同一网络同时开着的播放器太多了，关掉几个标签页再试")
			return
		}
		defer limiter.Release(ip)

		var rm *room.Room

		if wantCreate {
			// 建房额度单独算：加入别人已有的房间属于正常使用，不该被这条拦住。
			if !limiter.AllowBuild(ip) {
				closeWith(conn, "rate_limited", "建房太频繁了，等一分钟再开")
				return
			}

			// 创建房间：房间码由服务端分配，保证不与现有房间冲突。
			rm, err = hub.Create()
			if err != nil {
				closeWith(conn, "busy", err.Error())
				return
			}
			code = rm.Code
		} else {
			// 加入房间：必须已存在。以前这里是不存在就新建，
			// 结果对方把房间码打错一位，就会静悄悄进一个空房，两边互相以为被放鸽子。
			if !validCode(code) {
				closeWith(conn, "bad_room", "房间码是 8 位字母或数字")
				return
			}

			// 加入也要限流：房间码就是访问凭证，不限的话可以被拿来穷举。
			// 只统计「加入失败」——正常进别人已经开好的房间不该被这条拦住。
			// 位置放在格式校验之后：格式错的请求压根没查房间表，不算尝试。
			if limiter.JoinBlocked(ip) {
				closeWith(conn, "rate_limited", "尝试次数太多了，等一分钟再试")
				return
			}

			rm, err = hub.Acquire(code)
			if err != nil {
				limiter.MarkJoinFail(ip)
				closeWith(conn, "not_found", err.Error())
				return
			}
		}

		id := newID()
		if id == "" {
			// crypto/rand 拿不到熵时宁可拒绝这条连接，也不能退化成共用同一个 ID——
			// 那样成员表里会互相覆盖，一个人走掉就把别人的连接也删了。
			closeWith(conn, "busy", "服务暂时不可用，请稍后重试")
			return
		}

		client := &room.Client{ID: id, Send: make(chan []byte, 32)}

		state, count, ok := rm.Join(client)
		if !ok {
			closeWith(conn, "full", "房间人数已满（最多 8 人）")
			return
		}

		// 欢迎消息自带当前状态，客户端据此跳到正确进度，不用等别人操作。
		_ = conn.WriteJSON(room.Envelope{
			Type:  "welcome",
			Self:  client.ID,
			Room:  code,
			State: &state,
			Count: count,
		})

		// 新人靠 welcome 已经知道人数了，只通知房间里原有的人。
		rm.BroadcastExcept(room.Envelope{Type: "members", Count: count}, client.ID)
		log.Printf("房间 %s 加入 %s（%s），当前 %d 人", code, client.ID, ip, count)

		go writePump(conn, client)
		readPump(conn, rm, client)

		left := rm.Leave(client.ID)
		close(client.Send)
		rm.Broadcast(room.Envelope{Type: "members", Count: left})
		log.Printf("房间 %s 离开 %s，剩余 %d 人", code, client.ID, left)
	}
}

func readPump(conn *websocket.Conn, rm *room.Room, client *room.Client) {
	defer conn.Close()

	conn.SetReadLimit(4096)
	_ = conn.SetReadDeadline(time.Now().Add(pongWait))
	conn.SetPongHandler(func(string) error {
		return conn.SetReadDeadline(time.Now().Add(pongWait))
	})

	for {
		var in room.Envelope
		if err := conn.ReadJSON(&in); err != nil {
			return
		}

		// 收到任何应用层消息都算活着。CDN 是 L7 代理，它自己会终止一侧连接，
		// 协议层的 Ping/Pong 未必原样回源，所以不能只靠 Pong 续命。
		_ = conn.SetReadDeadline(time.Now().Add(pongWait))

		switch in.Type {
		case "sync":
			if !validAction(in.Action) {
				continue
			}
			// 房间里任何人都能推 uri，不校验就等于允许把所有人切到 file:// 或内网地址。
			if in.Action == "uri" && !validVideoURL(in.URL) {
				continue
			}
			st := rm.Apply(in.Action, in.Time, in.Rate, in.URL)
			rm.BroadcastExcept(room.Envelope{
				Type:   "sync",
				Action: in.Action,
				Time:   st.Time,
				Rate:   st.Rate,
				URL:    st.URL,
				From:   client.ID,
			}, client.ID)
		case "resync":
			st := rm.State()
			push(client, room.Envelope{
				Type:  "welcome",
				Self:  client.ID,
				State: &st,
				Count: rm.Snapshot(),
			})
		case "ping":
			// 应用层心跳：只回一条 pong，不广播，免得每 20 秒给整个房间发一次人数。
			push(client, room.Envelope{Type: "pong"})
		}
	}
}

func writePump(conn *websocket.Conn, client *room.Client) {
	ticker := time.NewTicker(pingPeriod)
	defer func() {
		ticker.Stop()
		conn.Close()
	}()

	for {
		select {
		case msg, ok := <-client.Send:
			_ = conn.SetWriteDeadline(time.Now().Add(writeWait))
			if !ok {
				_ = conn.WriteMessage(websocket.CloseMessage, nil)
				return
			}
			if err := conn.WriteMessage(websocket.TextMessage, msg); err != nil {
				return
			}
		case <-ticker.C:
			_ = conn.SetWriteDeadline(time.Now().Add(writeWait))
			if err := conn.WriteMessage(websocket.PingMessage, nil); err != nil {
				return
			}
		}
	}
}

// buildETags 给嵌入的静态文件算内容哈希。
//
// go:embed 的文件没有修改时间，http.FileServer 因此既不发 Last-Modified 也不发 ETag，
// 浏览器和 CDN 都没法用 304 重验证，每次过期只能整份重拉。
// 启动时算一遍（1 MB 出头，几毫秒），换成内容哈希即可。
func buildETags(fsys fs.FS) map[string]string {
	tags := make(map[string]string, 128)

	_ = fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		b, err := fs.ReadFile(fsys, p)
		if err != nil {
			return nil
		}
		sum := sha256.Sum256(b)
		tags["/"+p] = `"` + hex.EncodeToString(sum[:8]) + `"`
		return nil
	})

	return tags
}

// withCache 给静态资源加缓存策略，并处理 ETag 重验证。
//
// /vendor/ 里的播放器是固定版本，可以长缓存；/assets/ 下的 site.css 没有内容哈希，
// 改版后必须尽快失效，所以只给 5 分钟。HTML 一律 no-cache，每次带 ETag 问一次，
// 没变就 304，改动立刻生效。
func withCache(next http.Handler, tags map[string]string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path

		// 停运前的旧站引用的样式表叫 main.css，11-30 重构时改名成 site.css。
		// 但仍有外部页面按绝对地址引这份旧文件，而且那些来源从不加载本站页面：
		// 2026-12-13 盘点，十二天里 /assets/css/main.css 被请求两万五千次（占总请求七成），
		// 全部 404，广东移动段占了绝大多数。给一个带缓存的 301，把这份无谓回源收掉。
		if p == legacyCSSToSite {
			w.Header().Set("Cache-Control", "public, max-age=86400")
			http.Redirect(w, r, "/assets/css/site.css", http.StatusMovedPermanently)
			return
		}

		var tag string
		key := p
		if strings.HasSuffix(key, "/") {
			key += "index.html"
		}
		t, ok := tags[key]
		// 以 / 结尾却没有 index.html 的目录，FileServer 会把里面的文件列成一张清单。
		// /assets/、/vendor/ 就是这种目录，没必要把家底摊给访客看。
		if strings.HasSuffix(p, "/") && !ok {
			http.NotFound(w, r)
			return
		}
		if ok {
			tag = t
			w.Header().Set("ETag", t)
		}

		setCacheControl(w, p)

		if tag != "" && etagMatches(r.Header.Get("If-None-Match"), tag) {
			w.WriteHeader(http.StatusNotModified)
			return
		}

		next.ServeHTTP(w, r)
	})
}

func setCacheControl(w http.ResponseWriter, p string) {
	switch {
	case strings.HasPrefix(p, "/vendor/"):
		w.Header().Set("Cache-Control", "public, max-age=604800")
	case strings.HasPrefix(p, "/assets/"):
		w.Header().Set("Cache-Control", "public, max-age=300")
	case strings.HasSuffix(p, ".html"), strings.HasSuffix(p, "/"):
		w.Header().Set("Cache-Control", "no-cache")
	}
}

// etagMatches 处理 If-None-Match：支持 *、逗号分隔的多个值，以及 W/ 弱校验前缀。
func etagMatches(header, tag string) bool {
	if header == "" {
		return false
	}
	if strings.TrimSpace(header) == "*" {
		return true
	}
	for _, part := range strings.Split(header, ",") {
		part = strings.TrimSpace(part)
		part = strings.TrimPrefix(part, "W/")
		if part == tag {
			return true
		}
	}
	return false
}

// securityHeaders 补几个基础安全头。HSTS 只能在 CDN 边缘配，源站是明文 HTTP，设了也不生效。
func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("X-Frame-Options", "SAMEORIGIN")
		next.ServeHTTP(w, r)
	})
}

// statusRecorder 记下状态码与响应字节数，仅供访问日志用。
// 它持有原 writer，所以 WebSocket 需要的 Hijack 必须照原样转发下去。
type statusRecorder struct {
	http.ResponseWriter
	status int
	size   int64
}

func (s *statusRecorder) WriteHeader(code int) {
	if s.status == 0 {
		s.status = code
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusRecorder) Write(b []byte) (int, error) {
	if s.status == 0 {
		s.status = http.StatusOK
	}
	n, err := s.ResponseWriter.Write(b)
	s.size += int64(n)
	return n, err
}

func (s *statusRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	h, ok := s.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, errors.New("底层写入器不支持 Hijack")
	}
	return h.Hijack()
}

func (s *statusRecorder) Flush() {
	if f, ok := s.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (s *statusRecorder) Unwrap() http.ResponseWriter { return s.ResponseWriter }

// logRequests 记一行访问日志：来源、方法、路径、状态码、字节数、耗时、Host 与来源页。
//
// 原来只有「谁在什么时候要了什么」，没有状态码也没有来源页。2026-12-13 盘点时，
// 两万五千次 main.css 请求分不清是 404 还是 200，只能靠「该 IP 有没有请求过 /」去反推；
// 想找引用方也无从下手。补上这两个字段，下次同样的现象一眼能定位。
func logRequests(next http.Handler, trustProxy bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// WebSocket 升级后不必再记，省得日志被长连接刷屏；健康检查也一样。
		// 这两条不包 ResponseWriter，免得给升级路径增加一层转发风险。
		if r.URL.Path == "/ws" || r.URL.Path == "/healthz" {
			next.ServeHTTP(w, r)
			return
		}

		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w}
		next.ServeHTTP(rec, r)

		status := rec.status
		if status == 0 {
			status = http.StatusOK
		}
		log.Printf("%s %s %s %d %dB %dms host=%s ref=%s",
			clientIP(r, trustProxy), r.Method, r.URL.Path,
			status, rec.size, time.Since(start).Milliseconds(),
			r.Host, shortReferer(r.Referer()))
	})
}

// shortReferer 把来源页压到一行能装下的长度：只在排查「谁引用了本站资源」时有用，
// 完整 URL 可能几百字符，一条日志撑成三行反而不好读。
func shortReferer(ref string) string {
	if ref == "" {
		return "-"
	}
	if len(ref) > 120 {
		return ref[:120]
	}
	return ref
}

// guardOrigin 校验回源密钥。
//
// 只有这一层挡得住「直接打源站 IP 并伪造 X-Forwarded-For」：
// Host 头是客户端能随便写的，密钥不是。在 CDN 控制台给回源请求加一个
// X-Origin-Secret 头即可，不用在 Go 里维护任何 CDN 网段。
func guardOrigin(next http.Handler, secret string) http.Handler {
	if secret == "" {
		return next
	}

	want := []byte(secret)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 健康检查豁免：Kuma 直连源站，拿不到 CDN 加的头。
		if r.URL.Path == "/healthz" {
			next.ServeHTTP(w, r)
			return
		}

		got := []byte(r.Header.Get("X-Origin-Secret"))
		if subtle.ConstantTimeCompare(got, want) != 1 {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// guardHost 只放行指定 Host。套 CDN 后源站仍监听公网端口，
// 没有这道校验，别人扫到 IP 就能绕过 CDN 直接用你的服务。
func guardHost(next http.Handler, hosts string) http.Handler {
	if strings.TrimSpace(hosts) == "" {
		return next
	}

	allow := make(map[string]bool)
	for _, h := range strings.Split(hosts, ",") {
		if h = strings.ToLower(strings.TrimSpace(h)); h != "" {
			allow[h] = true
		}
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 健康检查豁免：Kuma 是拿源站 IP 直连的，Host 头不会是你的域名。
		if r.URL.Path == "/healthz" {
			next.ServeHTTP(w, r)
			return
		}

		host := r.Host
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		if !allow[strings.ToLower(host)] {
			http.Error(w, "unknown host", http.StatusMisdirectedRequest)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// clientIP 取真实来源地址。
//
// CDN 回源时 RemoteAddr 全是边缘节点，日志会失去意义。trustProxy 打开后
// 只读 EO-Connecting-IP：那是边缘在回源请求上写的、与边缘建连的客户端地址，
// 客户端改不了。X-Forwarded-For 不能信——按 EdgeOne 的文档，它会把客户端
// 自带的同名头部原样保留在最前面、再把边缘前的代理地址追加在后，
// 于是首段完全由攻击者控制，拿它当来源等于没有来源。
//
// 注意：这个开关只能在「源站只允许 CDN 回源」的前提下打开，且取到的 IP
// 仅用于日志与统计，不能拿来做限流——CDN 的出口 IP 是共享的，
// 按它限流会误伤整片用户。
func clientIP(r *http.Request, trustProxy bool) string {
	// 只信 EdgeOne 自己写的 EO-Connecting-IP。X-Forwarded-For 的首段是客户端
	// 自带值、可以随便伪造，拿来当限流键等于没限流。
	if trustProxy {
		if v := strings.TrimSpace(r.Header.Get("EO-Connecting-IP")); v != "" {
			return v
		}
	}

	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}

// isLoopback 判断请求是否来自本机。运维自查走 ssh 隧道，源站看到的就是回环地址。
func isLoopback(remote string) bool {
	host, _, err := net.SplitHostPort(remote)
	if err != nil {
		host = remote
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// closeWith 在 WS 层告诉客户端「为什么进不来」，然后断开。
// 走消息而不是 HTTP 状态码，前端才能统一处理。
func closeWith(conn *websocket.Conn, kind, msg string) {
	_ = conn.WriteJSON(room.Envelope{Type: kind, Message: msg})
	_ = conn.Close()
}

// push 往一条连接的发送队列里塞消息。队列满了就丢掉，不让慢连接拖住别人。
func push(c *room.Client, env room.Envelope) {
	b, err := json.Marshal(env)
	if err != nil {
		return
	}
	select {
	case c.Send <- b:
	default:
	}
}

func validAction(a string) bool {
	switch a {
	case "play", "pause", "seek", "rate", "uri":
		return true
	}
	return false
}

// validVideoURL 只放行 http(s) 直链。房间里任何人都能推 uri，
// 不校验就等于允许把所有人切到 file:// 或内网地址。
func validVideoURL(u string) bool {
	if u == "" || len(u) > 2048 {
		return false
	}
	return strings.HasPrefix(u, "http://") || strings.HasPrefix(u, "https://")
}

func normalizeCode(s string) string {
	return strings.ToUpper(strings.TrimSpace(s))
}

// validCode 校验房间码形态：恰好 8 位，且只含字母数字。
// 长度必须是精确的 8——房间码是唯一凭证，放宽长度等于把短码的弱空间并进来。
// 字符集这里仍按 A-Z0-9 收，比随机码用的 32 字符表宽，
// 是为了让「大小写混着发过来」的旧链接也能走到查表那一步，由 not_found 给出明确提示。
func validCode(s string) bool {
	if len(s) != 8 {
		return false
	}
	for _, c := range s {
		if (c < 'A' || c > 'Z') && (c < '0' || c > '9') {
			return false
		}
	}
	return true
}

// newID 生成连接 ID。拿不到随机数时返回空串，由调用方拒绝这条连接——
// 退化成固定字符串会让所有连接同 ID，成员表互相覆盖。
func newID() string {
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		return ""
	}
	return hex.EncodeToString(b)
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func envInt(key string, fallback int) int {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return fallback
}
