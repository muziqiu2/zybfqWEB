package main

import (
	"bytes"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"testing/fstest"
)

func newTestSite() http.Handler {
	fsys := fstest.MapFS{
		"index.html":          {Data: []byte("<html>home</html>")},
		"app/index.html":      {Data: []byte("<html>app</html>")},
		"assets/css/site.css": {Data: []byte("body{margin:0}")},
	}
	return withCache(http.FileServer(http.FS(fsys)), buildETags(fsys))
}

// 旧站样式表要 301 到现用的样式表，且带一天缓存，避免外部页面反复回源。
func TestLegacyCSSRedirects(t *testing.T) {
	rec := httptest.NewRecorder()
	newTestSite().ServeHTTP(rec, httptest.NewRequest("GET", legacyCSSToSite, nil))

	if rec.Code != http.StatusMovedPermanently {
		t.Fatalf("main.css 想要 301，实际 %d", rec.Code)
	}
	if got := rec.Header().Get("Location"); got != "/assets/css/site.css" {
		t.Fatalf("Location 不对: %q", got)
	}
	if cc := rec.Header().Get("Cache-Control"); !strings.Contains(cc, "max-age=86400") {
		t.Fatalf("缺缓存策略: %q", cc)
	}
}

// 目录浏览仍然要关掉，别因为加了重定向把这条漏了。
func TestDirectoryListingBlocked(t *testing.T) {
	rec := httptest.NewRecorder()
	newTestSite().ServeHTTP(rec, httptest.NewRequest("GET", "/assets/", nil))

	if rec.Code != http.StatusNotFound {
		t.Fatalf("/assets/ 应 404，实际 %d", rec.Code)
	}
}

func TestNormalFilesStillServe(t *testing.T) {
	for path, want := range map[string]int{
		"/":                    http.StatusOK,
		"/app/":                http.StatusOK,
		"/assets/css/site.css": http.StatusOK,
	} {
		rec := httptest.NewRecorder()
		newTestSite().ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		if rec.Code != want {
			t.Fatalf("%s 想要 %d，实际 %d", path, want, rec.Code)
		}
	}
}

func TestStatusRecorder(t *testing.T) {
	rec := &statusRecorder{ResponseWriter: httptest.NewRecorder()}
	n, _ := rec.Write([]byte("hello"))
	if n != 5 || rec.size != 5 || rec.status != http.StatusOK {
		t.Fatalf("状态 %d / 字节 %d / 写入 %d", rec.status, rec.size, n)
	}

	rec = &statusRecorder{ResponseWriter: httptest.NewRecorder()}
	rec.WriteHeader(http.StatusNotFound)
	if rec.status != http.StatusNotFound {
		t.Fatalf("状态码没记下来: %d", rec.status)
	}
}

// 访问日志要能分辨 404 与 200，并带上来源页——这正是这次排查缺的两样东西。
func TestLogRequestsRecordsStatusAndReferer(t *testing.T) {
	var buf bytes.Buffer
	log.SetOutput(&buf)
	defer log.SetOutput(os.Stderr)

	h := logRequests(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "nope", http.StatusNotFound)
	}), false)

	req := httptest.NewRequest("GET", "/assets/css/main.css", nil)
	req.RemoteAddr = "203.0.113.9:5678"
	req.Header.Set("Referer", "https://example.com/old-page")
	h.ServeHTTP(httptest.NewRecorder(), req)

	out := buf.String()
	if !strings.Contains(out, " 404 ") {
		t.Fatalf("日志里没有状态码: %s", out)
	}
	if !strings.Contains(out, "ref=https://example.com/old-page") {
		t.Fatalf("日志里没有来源页: %s", out)
	}
	if !strings.Contains(out, "203.0.113.9") {
		t.Fatalf("日志里没有来源 IP: %s", out)
	}
}

// /ws 这条不能包 ResponseWriter，否则升级路径上要多一层转发。
func TestLogRequestsLeavesWebSocketAlone(t *testing.T) {
	var wrapped bool
	h := logRequests(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, wrapped = w.(*statusRecorder)
	}), false)

	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/ws", nil))
	if wrapped {
		t.Fatal("/ws 不该被包")
	}
}
