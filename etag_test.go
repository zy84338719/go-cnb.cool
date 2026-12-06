package cnb

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
)

// ETag 条件请求: 200 存缓存 -> 304 重放 -> 304 刷新 ETag.
func TestETagCacheRevalidation(t *testing.T) {
	var current atomic.Value
	current.Store(`"v1"`)

	var hits, notModified int32
	var mu sync.Mutex
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		inm := r.Header.Get("If-None-Match")
		mu.Lock()
		seen = append(seen, inm)
		mu.Unlock()

		etag := current.Load().(string)
		w.Header().Set("Content-Type", "application/json")
		if inm == etag {
			atomic.AddInt32(&notModified, 1)
			if etag == `"v1"` {
				etag = `"v2"` // 304 刷新校验码
				current.Store(etag)
			}
			w.Header().Set("ETag", etag)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		atomic.AddInt32(&hits, 1)
		w.Header().Set("ETag", etag)
		_, _ = w.Write([]byte(`{"username":"ok"}`))
	}))
	defer srv.Close()

	c, _ := NewClient("tok", WithBaseURL(srv.URL), WithETagCache(8))
	ctx := context.Background()

	u1, resp1, err := c.Users.GetUserInfo(ctx)
	if err != nil || u1.Username != "ok" {
		t.Fatalf("first: user=%v err=%v", u1, err)
	}
	if resp1.CacheHit() {
		t.Error("首次请求不应是缓存命中")
	}

	u2, resp2, err := c.Users.GetUserInfo(ctx)
	if err != nil || u2.Username != "ok" {
		t.Fatalf("second: user=%v err=%v", u2, err)
	}
	if !resp2.CacheHit() {
		t.Error("第二次请求应为缓存命中")
	}
	if resp2.StatusCode != http.StatusOK {
		t.Errorf("304 应重放为 200, got %d", resp2.StatusCode)
	}
	if got := resp2.Header.Get("ETag"); got != `"v2"` {
		t.Errorf("304 刷新后的 ETag = %q", got)
	}

	_, resp3, err := c.Users.GetUserInfo(ctx)
	if err != nil {
		t.Fatalf("third: %v", err)
	}
	if !resp3.CacheHit() {
		t.Error("第三次请求应为缓存命中")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 3 || seen[0] != "" || seen[1] != `"v1"` || seen[2] != `"v2"` {
		t.Errorf("If-None-Match 序列 = %q", seen)
	}
	if atomic.LoadInt32(&hits) != 1 || atomic.LoadInt32(&notModified) != 2 {
		t.Errorf("hits=%d notModified=%d", hits, notModified)
	}
}

// 条件 GET 遇到可重试错误后再收到 304: 重试仍应能重放缓存 body.
func TestETagCacheRetryThen304(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&calls, 1)
		w.Header().Set("Content-Type", "application/json")
		switch n {
		case 1:
			w.Header().Set("ETag", `"v1"`)
			_, _ = w.Write([]byte(`{"username":"ok"}`))
		case 2:
			w.WriteHeader(http.StatusServiceUnavailable) // 第一次条件请求失败, 触发重试
			_, _ = w.Write([]byte(`{"errcode":503,"errmsg":"upstream"}`))
		default:
			if r.Header.Get("If-None-Match") != `"v1"` {
				t.Errorf("重试请求应继续携带 If-None-Match, got %q", r.Header.Get("If-None-Match"))
			}
			w.Header().Set("ETag", `"v1"`)
			w.WriteHeader(http.StatusNotModified)
		}
	}))
	defer srv.Close()

	c, _ := NewClient("tok", WithBaseURL(srv.URL), WithRetry(2), WithETagCache(8))
	ctx := context.Background()
	if _, _, err := c.Users.GetUserInfo(ctx); err != nil {
		t.Fatalf("首次请求: %v", err)
	}
	u, resp, err := c.Users.GetUserInfo(ctx)
	if err != nil {
		t.Fatalf("重试后应成功: %v", err)
	}
	if u.Username != "ok" {
		t.Errorf("重试 304 应重放缓存, username = %q", u.Username)
	}
	if !resp.CacheHit() {
		t.Error("重试 304 应标记 CacheHit")
	}
	if calls != 3 {
		t.Errorf("calls = %d, want 3", calls)
	}
}

// Cache-Control: no-store 的响应不进缓存.
func TestETagCacheNoStore(t *testing.T) {
	var hits int32
	var mu sync.Mutex
	var ifNoneMatch []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		ifNoneMatch = append(ifNoneMatch, r.Header.Get("If-None-Match"))
		mu.Unlock()
		atomic.AddInt32(&hits, 1)
		w.Header().Set("ETag", `"v1"`)
		w.Header().Set("Cache-Control", "no-store, max-age=0")
		_, _ = w.Write([]byte(`{"username":"ok"}`))
	}))
	defer srv.Close()

	c, _ := NewClient("tok", WithBaseURL(srv.URL), WithETagCache(8))
	for i := 0; i < 2; i++ {
		if _, _, err := c.Users.GetUserInfo(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if hits != 2 {
		t.Errorf("hits = %d, want 2", hits)
	}
	for i, v := range ifNoneMatch {
		if v != "" {
			t.Errorf("no-store 响应不应触发条件请求, 第 %d 次 INM=%q", i+1, v)
		}
	}
}

// 带 Vary 的响应不缓存.
func TestETagCacheVary(t *testing.T) {
	var hits int32
	var sawConditional int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("If-None-Match") != "" {
			atomic.AddInt32(&sawConditional, 1)
		}
		atomic.AddInt32(&hits, 1)
		w.Header().Set("ETag", `"v1"`)
		w.Header().Set("Vary", "Accept")
		_, _ = w.Write([]byte(`{"username":"ok"}`))
	}))
	defer srv.Close()

	c, _ := NewClient("tok", WithBaseURL(srv.URL), WithETagCache(8))
	for i := 0; i < 2; i++ {
		if _, _, err := c.Users.GetUserInfo(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if hits != 2 || sawConditional != 0 {
		t.Errorf("hits=%d conditional=%d", hits, sawConditional)
	}
}

// LRU 条目数上限: 超过 maxEntries 后最久未用条目被淘汰.
func TestETagCacheLRU(t *testing.T) {
	var mu sync.Mutex
	requests := map[string][]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests[r.URL.Path] = append(requests[r.URL.Path], r.Header.Get("If-None-Match"))
		mu.Unlock()
		w.Header().Set("ETag", fmt.Sprintf("%q", r.URL.Path))
		_, _ = w.Write([]byte(`ok`))
	}))
	defer srv.Close()

	c, _ := NewClient("tok", WithBaseURL(srv.URL), WithETagCache(1))
	ctx := context.Background()
	var out string
	for _, path := range []string{"/a", "/b", "/a"} {
		if _, err := c.Get(ctx, path, &out); err != nil {
			t.Fatal(err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if got := requests["/a"]; len(got) != 2 || got[0] != "" || got[1] != "" {
		t.Errorf("/a If-None-Match = %q, want 两次空 (被 /b 淘汰)", got)
	}
	if got := requests["/b"]; len(got) != 1 || got[0] != "" {
		t.Errorf("/b If-None-Match = %q", got)
	}
}

// 未启用缓存时行为不变.
func TestETagCacheDisabled(t *testing.T) {
	var conditional int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("If-None-Match") != "" {
			atomic.AddInt32(&conditional, 1)
		}
		w.Header().Set("ETag", `"v1"`)
		_, _ = w.Write([]byte(`{"username":"ok"}`))
	}))
	defer srv.Close()

	c, _ := NewClient("tok", WithBaseURL(srv.URL))
	for i := 0; i < 2; i++ {
		if _, _, err := c.Users.GetUserInfo(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if conditional != 0 {
		t.Errorf("未启用缓存却发出了 %d 次条件请求", conditional)
	}
}
