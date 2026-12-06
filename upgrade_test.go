package cnb

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"
)

func TestWithBaseURLNormalization(t *testing.T) {
	c, err := NewClient("tok", WithBaseURL(" api.example.com/gw "))
	if err != nil {
		t.Fatal(err)
	}
	if got := c.BaseURL.String(); got != "https://api.example.com/gw/" {
		t.Errorf("BaseURL = %q", got)
	}
	u, err := c.resolveURL("/user")
	if err != nil {
		t.Fatal(err)
	}
	if got := u.String(); got != "https://api.example.com/gw/user" {
		t.Errorf("resolved = %q", got)
	}
}

func TestParseRetryAfter(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	cases := []struct {
		name string
		in   string
		want time.Duration
		ok   bool
	}{
		{"empty", "", 0, false},
		{"blank", "  ", 0, false},
		{"invalid", "abc", 0, false},
		{"negative", "-1", 0, false},
		{"zero", "0", 0, true},
		{"seconds", "120", 120 * time.Second, true},
		{"plus", "+30", 30 * time.Second, true},
		{"overflow", "9223372037", 0, false},
		{"date-future", now.Add(90 * time.Second).Format(http.TimeFormat), 90 * time.Second, true},
		{"date-past", now.Add(-time.Minute).Format(http.TimeFormat), 0, true},
		{"date-rfc850", now.Add(2 * time.Minute).Format(time.RFC850), 2 * time.Minute, true},
		{"date-asctime", now.Add(3 * time.Minute).Format(time.ANSIC), 3 * time.Minute, true},
		{"date-invalid", "not-a-date", 0, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := ParseRetryAfter(tc.in, now)
			if got != tc.want || ok != tc.ok {
				t.Errorf("ParseRetryAfter(%q) = (%v, %v), want (%v, %v)", tc.in, got, ok, tc.want, tc.ok)
			}
		})
	}
}

func TestSelectRetryDelay(t *testing.T) {
	local := time.Second
	cases := []struct {
		name  string
		local time.Duration
		hint  time.Duration
		want  time.Duration
	}{
		{"hint-within-limit", local, 2 * time.Second, 2 * time.Second},
		{"hint-over-limit", local, 10 * time.Minute, local},
		{"hint-shorter-than-local", 20 * time.Minute, 10 * time.Minute, 10 * time.Minute},
		{"no-hint", local, 0, local},
		{"negative-hint", local, -time.Second, local},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := SelectRetryDelay(tc.local, tc.hint); got != tc.want {
				t.Errorf("SelectRetryDelay(%v, %v) = %v, want %v", tc.local, tc.hint, got, tc.want)
			}
		})
	}
}

func TestErrorPreviewUTF8(t *testing.T) {
	msg := strings.Repeat("中文错误", 200)
	e := &ErrorResponse{Response: &http.Response{StatusCode: 500}, ErrMsg: msg}
	s := e.Error()
	if !utf8.ValidString(s) {
		t.Fatalf("错误文案不是合法 UTF-8: %q", s)
	}
	if !strings.HasSuffix(s, "...") {
		t.Errorf("超长错误文案应带省略号: %q", s)
	}
	if n := utf8.RuneCountInString(s); n > errorPreviewRunes+64 {
		t.Errorf("错误文案过长: %d runes", n)
	}

	e2 := &ErrorResponse{
		Response:  &http.Response{StatusCode: 502},
		RawBody:   strings.Repeat("坏", 500),
		Truncated: true,
	}
	s2 := e2.Error()
	if !utf8.ValidString(s2) {
		t.Fatalf("RawBody 文案不是合法 UTF-8: %q", s2)
	}
	if !strings.Contains(s2, "(body truncated)") {
		t.Errorf("截断标记缺失: %q", s2)
	}

	var nilErr *ErrorResponse
	if nilErr.Error() == "" {
		t.Error("nil ErrorResponse.Error() 不应返回空串")
	}
	if nilErr.IsNotFound() {
		t.Error("nil ErrorResponse.IsNotFound() 应为 false")
	}
	if nilErr.StatusCode() != 0 {
		t.Error("nil ErrorResponse.StatusCode() 应为 0")
	}
}

func TestErrorSentinels(t *testing.T) {
	cases := []struct {
		code   int
		target error
	}{
		{http.StatusNotFound, ErrNotFound},
		{http.StatusUnauthorized, ErrUnauthorized},
		{http.StatusForbidden, ErrForbidden},
		{http.StatusTooManyRequests, ErrRateLimited},
		{http.StatusInternalServerError, nil},
	}
	for _, tc := range cases {
		e := &ErrorResponse{Response: &http.Response{StatusCode: tc.code}}
		if tc.target != nil {
			if !errors.Is(e, tc.target) {
				t.Errorf("status %d: errors.Is 未命中 %v", tc.code, tc.target)
			}
			if !errors.Is(fmt.Errorf("wrap: %w", e), tc.target) {
				t.Errorf("status %d: 包装后 errors.Is 未命中 %v", tc.code, tc.target)
			}
		} else if errors.Is(e, ErrNotFound) {
			t.Errorf("status %d: 不应命中 ErrNotFound", tc.code)
		}
	}

	truncated := &ErrorResponse{Response: &http.Response{StatusCode: 500}, Truncated: true}
	if !errors.Is(truncated, ErrResponseTooLarge) {
		t.Error("Truncated 错误应命中 ErrResponseTooLarge")
	}
	normal := &ErrorResponse{Response: &http.Response{StatusCode: 500}}
	if errors.Is(normal, ErrResponseTooLarge) {
		t.Error("未截断错误不应命中 ErrResponseTooLarge")
	}
}

func TestRetry500IdempotentOnly(t *testing.T) {
	var getHits, postHits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/user":
			if atomic.AddInt32(&getHits, 1) == 1 {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"errcode":500,"errmsg":"boom"}`))
				return
			}
			_, _ = w.Write([]byte(`{"username":"ok"}`))
		case "/a/b/-/issues":
			atomic.AddInt32(&postHits, 1)
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"errcode":500,"errmsg":"boom"}`))
		default:
			_, _ = w.Write([]byte("null"))
		}
	}))
	defer srv.Close()

	c, _ := NewClient("tok", WithBaseURL(srv.URL), WithRetry(2))
	ctx := context.Background()

	u, _, err := c.Users.GetUserInfo(ctx)
	if err != nil {
		t.Fatalf("GET 500 重试后应成功: %v", err)
	}
	if u.Username != "ok" || atomic.LoadInt32(&getHits) != 2 {
		t.Errorf("GET hits=%d user=%q", getHits, u.Username)
	}

	_, _, _ = c.Issues.CreateIssue(ctx, "a/b", PostIssueForm{Title: Ptr("x")})
	if hits := atomic.LoadInt32(&postHits); hits != 1 {
		t.Errorf("POST 500 不应重试, hits = %d", hits)
	}
}

func TestRetryAfterHTTPDate(t *testing.T) {
	c := &Client{}
	resp := &Response{Response: &http.Response{StatusCode: http.StatusServiceUnavailable, Header: http.Header{}}}
	resp.Header.Set("Retry-After", time.Now().UTC().Add(2*time.Second).Format(http.TimeFormat))
	if d := c.retryDelay(resp, 1); d < time.Second || d > 2*time.Second {
		t.Errorf("HTTP-date Retry-After 解析错误: %v", d)
	}

	resp.Header.Set("Retry-After", "3")
	if d := c.retryDelay(resp, 1); d != 3*time.Second {
		t.Errorf("秒数 Retry-After = %v, want 3s", d)
	}

	// 超过客户端上限且不小于本地退避: 回落到本地退避
	c.retry.maxRetryAfter = 500 * time.Millisecond
	if d := c.retryDelay(resp, 1); d >= 3*time.Second {
		t.Errorf("超过 WithMaxRetryAfter 的建议不应被采信: %v", d)
	}
}

func TestWithBackoffNoJitter(t *testing.T) {
	c, _ := NewClient("tok", WithBackoff(100*time.Millisecond, time.Second, -1))
	cases := []struct {
		attempt int
		want    time.Duration
	}{
		{1, 100 * time.Millisecond},
		{2, 200 * time.Millisecond},
		{3, 400 * time.Millisecond},
		{10, time.Second},
	}
	for _, tc := range cases {
		if got := c.retry.delay(tc.attempt); got != tc.want {
			t.Errorf("attempt=%d: delay = %v, want %v", tc.attempt, got, tc.want)
		}
	}
}

func TestHooks(t *testing.T) {
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		if hits == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"errcode":503,"errmsg":"upstream"}`))
			return
		}
		_, _ = w.Write([]byte(`{"username":"ok"}`))
	}))
	defer srv.Close()

	var mu sync.Mutex
	var onReq, onResp, onRetry int
	var lastRetry RetryInfo
	c, _ := NewClient("tok", WithBaseURL(srv.URL), WithRetry(2), WithHooks(Hooks{
		OnRequest: func(context.Context, *http.Request, int) {
			mu.Lock()
			onReq++
			mu.Unlock()
		},
		OnResponse: func(context.Context, *Response, int, error) {
			mu.Lock()
			onResp++
			mu.Unlock()
		},
		OnRetry: func(_ context.Context, info RetryInfo) {
			mu.Lock()
			onRetry++
			lastRetry = info
			mu.Unlock()
		},
	}))

	if _, _, err := c.Users.GetUserInfo(context.Background()); err != nil {
		t.Fatalf("重试后应成功: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if onReq != 2 || onResp != 2 || onRetry != 1 {
		t.Errorf("hooks = request:%d response:%d retry:%d, want 2/2/1", onReq, onResp, onRetry)
	}
	if lastRetry.Attempt != 2 || lastRetry.StatusCode != http.StatusServiceUnavailable ||
		lastRetry.Method != http.MethodGet || lastRetry.Delay <= 0 || lastRetry.URL == "" {
		t.Errorf("RetryInfo = %+v", lastRetry)
	}
}

func TestMaxResponseBytes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/err" {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, "0123456789")
			return
		}
		_, _ = io.WriteString(w, "0123456789")
	}))
	defer srv.Close()

	c, _ := NewClient("tok", WithBaseURL(srv.URL), WithMaxResponseBytes(5))
	resp, err := c.Get(context.Background(), "/ok", nil)
	if !errors.Is(err, ErrResponseTooLarge) {
		t.Fatalf("want ErrResponseTooLarge, got %v", err)
	}
	if !resp.Truncated() {
		t.Error("resp.Truncated() = false")
	}
	if b, _ := resp.BodyBytes(); string(b) != "01234" {
		t.Errorf("截断后的 body = %q", b)
	}

	// 错误响应体同样受限, 但仍可按状态码分类
	_, err = c.Get(context.Background(), "/err", nil)
	var errResp *ErrorResponse
	if !errors.As(err, &errResp) {
		t.Fatalf("want *ErrorResponse, got %v", err)
	}
	if !errResp.Truncated || errResp.RawBody != "01234" {
		t.Errorf("ErrorResponse.Truncated=%v RawBody=%q", errResp.Truncated, errResp.RawBody)
	}

	// 未设置上限时完整读取
	c2, _ := NewClient("tok", WithBaseURL(srv.URL))
	resp2, err := c2.Get(context.Background(), "/ok", nil)
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := resp2.BodyBytes(); string(b) != "0123456789" {
		t.Errorf("未限容 body = %q", b)
	}
}

func TestRateLimiterWait(t *testing.T) {
	l := newRateLimiter(100, 1)
	ctx := context.Background()
	if err := l.wait(ctx); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if err := l.wait(ctx); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed < 5*time.Millisecond {
		t.Errorf("第二次请求应等待约 10ms, 实际 %v", elapsed)
	}

	// ctx 取消应立即返回并归还预约
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := l.wait(canceled); !errors.Is(err, context.Canceled) {
		t.Errorf("want context.Canceled, got %v", err)
	}

	if newRateLimiter(0, 1) != nil {
		t.Error("qps<=0 应关闭限流")
	}
}

func TestSSEStreaming(t *testing.T) {
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseFn := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseFn()

	started := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fl, _ := w.(http.Flusher)
		_, _ = io.WriteString(w, "data: one\n\n")
		fl.Flush()
		close(started)
		<-release
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
		fl.Flush()
	}))
	defer srv.Close()

	c, _ := NewClient("tok", WithBaseURL(srv.URL))
	type result struct {
		resp *Response
		err  error
	}
	done := make(chan result, 1)
	go func() {
		resp, err := c.AI.AiChatCompletionsStream(context.Background(), "a/b", AiChatCompletionsReq{Stream: Ptr(true)})
		done <- result{resp, err}
	}()

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("服务端未开始写 SSE")
	}

	var res result
	select {
	case res = <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("SSE 响应被整体缓冲: Do 未在响应头后返回")
	}
	if res.err != nil {
		t.Fatalf("AiChatCompletionsStream: %v", res.err)
	}
	if !res.resp.Streaming() {
		t.Error("resp.Streaming() = false")
	}
	defer func() { _ = res.resp.Body.Close() }()

	var (
		events []SSEEvent
		mu     sync.Mutex
	)
	scanDone := make(chan error, 1)
	go func() {
		err := ScanSSE(res.resp.Body, func(ev SSEEvent) error {
			mu.Lock()
			events = append(events, ev)
			mu.Unlock()
			return nil
		})
		scanDone <- err
	}()
	releaseFn()
	if err := <-scanDone; err != nil {
		t.Fatalf("ScanSSE: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(events) != 2 || events[0].Data != "one" || events[1].Data != "[DONE]" {
		t.Errorf("events = %+v", events)
	}
}

func TestStreamingBodyBytesEmpty(t *testing.T) {
	r := &Response{streaming: true}
	if b, err := r.BodyBytes(); err != nil || b != nil {
		t.Errorf("流式响应 BodyBytes() = (%v, %v), want (nil, nil)", b, err)
	}
	if !r.Streaming() || r.Truncated() {
		t.Errorf("Streaming=%v Truncated=%v", r.Streaming(), r.Truncated())
	}
}
