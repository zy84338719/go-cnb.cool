// Client 核心逻辑 (NewClient / NewRequest / Do).
// 包文档见 doc.go.
package cnb

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	// DefaultBaseURL 是 CNB OpenAPI 的默认服务地址.
	DefaultBaseURL = "https://api.cnb.cool/"

	// defaultAccept 与官方文档示例保持一致.
	defaultAccept = "application/json"

	defaultUserAgent = "go-cnb"
)

// Client 结构体 (含全部 Service 字段) 由 client_gen.go 生成.

// NewClient 使用访问令牌创建客户端.
//
// 令牌的创建见 https://docs.cnb.cool/zh/develops/access-token.html .
// 可选项: WithHTTPClient / WithBaseURL / WithRetry / WithBackoff /
// WithMaxRetryAfter / WithRateLimit / WithHooks / WithMaxResponseBytes /
// WithETagCache.
func NewClient(token string, opts ...ClientOption) (*Client, error) {
	base, err := url.Parse(DefaultBaseURL)
	if err != nil {
		return nil, err
	}
	c := &Client{
		client:  http.DefaultClient,
		BaseURL: base,
		token:   token,
	}
	for _, opt := range opts {
		opt(c)
	}
	c.initServices()
	return c, nil
}

// NewClientOrDie 同 NewClient, 参数非法时 panic (便于包级初始化).
func NewClientOrDie(token string, opts ...ClientOption) *Client {
	c, err := NewClient(token, opts...)
	if err != nil {
		panic(err)
	}
	return c
}

// initServices 由 client_gen.go 生成.

// ClientOption 配置 Client.
type ClientOption func(*Client)

// WithHTTPClient 自定义底层 *http.Client (默认 http.DefaultClient).
func WithHTTPClient(hc *http.Client) ClientOption {
	return func(c *Client) {
		if hc != nil {
			c.client = hc
		}
	}
}

// WithBaseURL 自定义服务地址 (用于测试或私有化部署).
//
// 会去除首尾空白、补全 scheme (缺省 https://) 与末尾斜杠;
// 带路径前缀的网关地址 (如 https://gw.internal/api) 会被正确保留.
func WithBaseURL(raw string) ClientOption {
	return func(c *Client) {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			return
		}
		if !strings.Contains(raw, "://") {
			raw = "https://" + raw
		}
		if !strings.HasSuffix(raw, "/") {
			raw += "/"
		}
		if u, err := url.Parse(raw); err == nil && u.Host != "" {
			c.BaseURL = u
		}
	}
}

// WithRetry 启用自动重试 (默认关闭).
//
// 重试策略 (见 retry.go):
//   - 429/502/503/504: 所有方法重试 (429/503 优先遵守 Retry-After)
//   - 500/408: 仅幂等方法重试 (GET/HEAD/PUT/DELETE/OPTIONS/TRACE)
//   - 网络层错误 (连接失败/超时): 仅幂等方法重试
//   - 其余 (含 4xx 业务错误): 不重试
//
// 退避为指数级 (默认 200ms 起, 上限 3s) 加比例抖动; 服务端 Retry-After
// (秒或 HTTP-date) 优先, 默认上限 5 分钟. 可用 WithBackoff / WithMaxRetryAfter
// 调整. 请求体由 SDK 构造, 可自动重放; 通过 NewRequest 自带 body 的请求若不可
// 重放则跳过重试.
func WithRetry(maxRetries int) ClientOption {
	return func(c *Client) {
		if maxRetries < 0 {
			maxRetries = 0
		}
		c.retry.max = maxRetries
	}
}

// WithBackoff 调整重试退避参数.
//
// base 为首次退避基数, maxDelay 为单次退避上限; <=0 时使用默认值
// (200ms / 3s). jitterRatio 为比例抖动: >0 时实际退避落在
// [d, d*(1+ratio)) 区间, 0 使用默认 0.2, <0 关闭抖动.
func WithBackoff(base, maxDelay time.Duration, jitterRatio float64) ClientOption {
	return func(c *Client) {
		c.retry.base = base
		c.retry.maxDelay = maxDelay
		if math.IsNaN(jitterRatio) || math.IsInf(jitterRatio, 0) {
			jitterRatio = 0
		}
		c.retry.jitterRatio = jitterRatio
	}
}

// WithMaxRetryAfter 设置采信服务端 Retry-After 的上限 (默认 5 分钟).
// d <= 0 时恢复默认值.
func WithMaxRetryAfter(d time.Duration) ClientOption {
	return func(c *Client) {
		if d <= 0 {
			c.retry.maxRetryAfter = 0
			return
		}
		c.retry.maxRetryAfter = d
	}
}

// WithMaxResponseBytes 限制单次响应体的缓冲上限 (默认 0 = 不限制).
//
// 对普通 JSON 响应和文件下载都生效: 超过 n 字节时, resp.Body 只保留前 n 字节,
// resp.Truncated() 为 true, 并返回包装了 ErrResponseTooLarge 的错误.
// 错误响应体同样受限, 此时 *ErrorResponse.Truncated 为 true, 仍可按状态码分类.
// SSE 流式响应不缓冲, 不受此限制.
func WithMaxResponseBytes(n int64) ClientOption {
	return func(c *Client) {
		if n < 0 {
			n = 0
		}
		c.maxResponseBytes = n
	}
}

// WithRateLimit 启用客户端侧令牌桶限流 (默认关闭).
//
// qps 为每秒允许的请求数 (含重试的每次尝试), burst 为突发额度;
// burst < 1 时自动取约 1 秒的额度. qps <= 0 表示关闭限流.
func WithRateLimit(qps float64, burst int) ClientOption {
	return func(c *Client) {
		if qps <= 0 {
			c.limiter = nil
			return
		}
		c.limiter = newRateLimiter(qps, burst)
	}
}

// WithHooks 注册请求生命周期钩子, 用于日志/指标/追踪.
// 钩子在请求 goroutine 中同步调用, 不要执行阻塞操作.
func WithHooks(h Hooks) ClientOption {
	return func(c *Client) {
		hh := h
		c.hooks = &hh
	}
}

// WithETagCache 启用 GET 条件请求缓存 (默认关闭).
//
// 仅缓存 200 + ETag 的 GET 响应 (单条 body 上限 1MiB); 带 Vary、Set-Cookie、
// Cache-Control: no-store 或 Content-Encoding 的响应不缓存. 后续请求自动带上
// If-None-Match, 服务端返回 304 时透明重放为 200 形响应, 并置
// resp.CacheHit() 为 true. 缓存按 URL + 凭据 + Accept 分区, 最多保存
// maxEntries 条 (LRU); maxEntries <= 0 表示关闭.
func WithETagCache(maxEntries int) ClientOption {
	return func(c *Client) {
		c.etagCache = newETagCache(maxEntries)
	}
}

// Response 包装 HTTP 响应.
//
// 对于没有 JSON schema 的接口 (文件/归档/图片/日志下载等, 生成的方法只返回
// *Response), Do 已把响应体完整读入内存:
//
//	resp, err := client.Git.GetArchive(ctx, "org/repo", "main")
//	data, _ := io.ReadAll(resp.Body)      // 顺序读一次
//	data2, _ := resp.BodyBytes()          // 随时再取缓冲副本
//
// SSE 流式响应不会整体缓冲: resp.Streaming() 为 true, 请直接读取 resp.Body
// (如 cnb.ScanSSE), 读完后自行 Close.
type Response struct {
	*http.Response

	raw       []byte // 已缓冲的响应体
	truncated bool   // 是否因 WithMaxResponseBytes 截断
	streaming bool   // 是否为未缓冲的 SSE 流
	fromCache bool   // 是否为 304 条件请求的本地重放
}

// BodyBytes 返回已缓冲的响应体副本, 可多次调用.
// 流式响应 (Streaming() == true) 没有缓冲, 返回 nil, nil.
func (r *Response) BodyBytes() ([]byte, error) {
	if r == nil || r.raw == nil {
		return nil, nil
	}
	out := make([]byte, len(r.raw))
	copy(out, r.raw)
	return out, nil
}

// Truncated 报告响应体是否因 WithMaxResponseBytes 上限被截断.
func (r *Response) Truncated() bool {
	return r != nil && r.truncated
}

// Streaming 报告响应体是否为未缓冲的 SSE 流.
func (r *Response) Streaming() bool {
	return r != nil && r.streaming
}

// CacheHit 报告响应是否由 ETag 条件缓存重放 (服务端返回 304).
// 启用 WithETagCache 后才有意义.
func (r *Response) CacheHit() bool {
	return r != nil && r.fromCache
}

// NewRequest 构造请求. urlStr 为相对路径 (如 /user/groups) 时基于 BaseURL 解析;
// body 非 nil 时以 JSON 编码作为请求体.
func (c *Client) NewRequest(method, urlStr string, body any) (*http.Request, error) {
	u, err := c.resolveURL(urlStr)
	if err != nil {
		return nil, err
	}

	var buf io.ReadWriter
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("cnb: marshal request body: %w", err)
		}
		buf = bytes.NewBuffer(b)
	}

	req, err := http.NewRequest(method, u.String(), buf)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	accept := c.Accept
	if accept == "" {
		accept = defaultAccept
	}
	req.Header.Set("Accept", accept)
	ua := c.UserAgent
	if ua == "" {
		ua = defaultUserAgent
	}
	req.Header.Set("User-Agent", ua)
	return req, nil
}

func (c *Client) resolveURL(urlStr string) (*url.URL, error) {
	rel, err := url.Parse(urlStr)
	if err != nil {
		return nil, fmt.Errorf("cnb: parse url %q: %w", urlStr, err)
	}
	if rel.IsAbs() {
		return rel, nil
	}
	base := c.BaseURL
	if base == nil {
		base, _ = url.Parse(DefaultBaseURL)
	}
	u := *base.ResolveReference(rel)
	// net/url 语义: 以 "/" 开头的相对路径会丢弃 base 的 path 前缀;
	// 对带路径前缀的网关 (如 https://host/api/) 需要手动补回.
	if strings.HasPrefix(rel.Path, "/") && base.Path != "" && base.Path != "/" {
		u.Path = strings.TrimSuffix(base.Path, "/") + rel.Path
		u.RawPath = "" // 防止 String() 复用 ResolveReference 留下的旧编码路径
	}
	return &u, nil
}

// Do 执行请求, 按 WithRetry 配置自动重试.
//
// v 非 nil 时把响应体 JSON 解码到 v; v 为 nil 时响应体被完整缓冲,
// 通过 resp.Body 暴露. 非 2xx/3xx 状态码返回 *ErrorResponse.
//
// 若 v 为 nil 且响应是 SSE (Content-Type: text/event-stream), 响应体不缓冲,
// resp.Streaming() 为 true, 调用方应直接读取 resp.Body 并负责 Close.
func (c *Client) Do(ctx context.Context, req *http.Request, v any) (*Response, error) {
	resp, err := c.doOnce(ctx, req, v, 1)
	for attempt := 1; c.retry.max > 0 && attempt <= c.retry.max; attempt++ {
		if !c.shouldRetry(req, resp, err) {
			break
		}
		// 先确认请求体可重放, 再进入退避等待
		var body io.ReadCloser
		if req.Body != nil {
			if req.GetBody == nil {
				break // 请求体不可重放
			}
			b, gbErr := req.GetBody()
			if gbErr != nil {
				break
			}
			body = b
		}
		delay := c.retryDelay(resp, attempt)
		if waitErr := sleepCtx(ctx, delay); waitErr != nil {
			// ctx 被取消/超时: 返回 ctx 错误 (而非上一轮的响应/错误)
			return nil, waitErr
		}
		if c.hooks != nil && c.hooks.OnRetry != nil {
			status := 0
			if resp != nil {
				status = resp.StatusCode
			}
			c.hooks.OnRetry(ctx, RetryInfo{
				Method:     req.Method,
				URL:        requestURL(req),
				Attempt:    attempt + 1,
				Delay:      delay,
				StatusCode: status,
				Err:        err,
			})
		}
		if body != nil {
			req.Body = body
		}
		resp, err = c.doOnce(ctx, req, v, attempt+1)
	}
	return resp, err
}

// doOnce 执行单次请求 (无重试).
func (c *Client) doOnce(ctx context.Context, req *http.Request, v any, attempt int) (resp *Response, err error) {
	req = req.WithContext(ctx)

	if c.token != "" && req.Header.Get("Authorization") == "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	if err := c.limiter.wait(ctx); err != nil {
		return nil, err
	}
	if c.hooks != nil && c.hooks.OnRequest != nil {
		c.hooks.OnRequest(ctx, req, attempt)
	}

	// ETag 条件请求: 命中缓存时带上 If-None-Match. 调用方自己设置了
	// If-None-Match 时不使用缓存重放, 避免版本错配.
	var cached *etagEntry
	if c.etagCache != nil && req.Method == http.MethodGet {
		key := etagKeyFor(req)
		if e := c.etagCache.get(key); e != nil {
			switch inm := req.Header.Get("If-None-Match"); inm {
			case "":
				cached = e
				req.Header.Set("If-None-Match", e.etag)
			case e.etag:
				// 上一次尝试已由本缓存注入 (重试场景), 继续复用同一份 body.
				cached = e
			}
		}
	}

	defer func() {
		if c.hooks != nil && c.hooks.OnResponse != nil {
			c.hooks.OnResponse(ctx, resp, attempt, err)
		}
	}()

	httpClient := c.client
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	httpResp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	// 先保存原始 body: 非流式路径会把 httpResp.Body 换成内存副本,
	// defer 必须关闭原始连接体.
	origBody := httpResp.Body
	defer func() {
		// 流式响应的 body 交给调用方读取并关闭, 这里不能提前关.
		if !resp.streaming {
			_ = origBody.Close()
		}
	}()

	resp = &Response{Response: httpResp}
	if httpResp.StatusCode == http.StatusNotModified && cached != nil {
		// 304 透明重放为 200 形响应, 后续解码路径与普通 200 完全一致.
		replayCachedResponse(httpResp, cached)
		resp.fromCache = true
	}

	// 非 2xx/3xx: 限容读取错误体, 返回 *ErrorResponse.
	if code := httpResp.StatusCode; code < 200 || code > 399 {
		body, truncated, readErr := readBodyLimited(httpResp.Body, c.maxResponseBytes)
		if readErr != nil {
			return resp, fmt.Errorf("cnb: read response body: %w", readErr)
		}
		resp.raw = body
		httpResp.Body = io.NopCloser(bytes.NewReader(body))
		errResp := newErrorResponse(resp, body)
		errResp.Truncated = truncated
		return resp, errResp
	}

	// SSE 流式响应: 不整体缓冲, body 留给 ScanSSE 增量读取.
	if isEventStream(httpResp.Header.Get("Content-Type")) {
		if v == nil {
			resp.streaming = true
			return resp, nil
		}
		// 目标需要 JSON 解码: 不能把事件流当 JSON, 也不要先把整条流读进内存.
		return resp, fmt.Errorf("cnb: 流式 (text/event-stream) 响应, 请使用流式方法读取 resp.Body")
	}

	body, truncated, readErr := readBodyLimited(httpResp.Body, c.maxResponseBytes)
	if readErr != nil {
		return resp, fmt.Errorf("cnb: read response body: %w", readErr)
	}
	resp.raw = body
	httpResp.Body = io.NopCloser(bytes.NewReader(body))

	if c.etagCache != nil && req.Method == http.MethodGet && httpResp.StatusCode == http.StatusOK {
		key := etagKeyFor(req)
		if resp.fromCache {
			// 304 可能带回新 ETag 或 no-store; 更新/删除既有条目.
			if cached != nil {
				if etag := httpResp.Header.Get("ETag"); etag != "" {
					c.etagCache.updateETag(cached.key, etag)
				}
				if cacheControlNoStore(httpResp.Header.Get("Cache-Control")) {
					c.etagCache.remove(cached.key)
				}
			}
		} else if truncated || !cacheableResponse(httpResp) {
			// 截断/不可缓存 (no-store、无 ETag、Vary 等): 清掉旧条目.
			c.etagCache.remove(key)
		} else {
			c.etagCache.put(key, httpResp, body)
		}
	}

	if truncated {
		resp.truncated = true
		return resp, fmt.Errorf("%w: limit %d bytes", ErrResponseTooLarge, c.maxResponseBytes)
	}

	if v != nil && len(bytes.TrimSpace(body)) > 0 {
		if err := json.Unmarshal(body, v); err != nil {
			// 裸文本兜底: 目标为 string 且响应体不是 JSON 时 (如 GetRaw 按需返回纯文本),
			// 直接采用原文
			if ps, ok := v.(*string); ok && !json.Valid(body) {
				*ps = string(body)
				return resp, nil
			}
			return resp, fmt.Errorf("cnb: decode response (status %d): %w", httpResp.StatusCode, err)
		}
	}
	return resp, nil
}

// readBodyLimited 读取响应体; limit > 0 时最多保留 limit 字节,
// 多读 1 字节用于判断是否超限.
func readBodyLimited(r io.Reader, limit int64) (body []byte, truncated bool, err error) {
	if limit <= 0 || limit >= math.MaxInt64-1 {
		body, err = io.ReadAll(r)
		return body, false, err
	}
	body, err = io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return body, false, err
	}
	if int64(len(body)) > limit {
		return body[:limit], true, nil
	}
	return body, false, nil
}

func isEventStream(contentType string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(contentType)), "text/event-stream")
}

func requestURL(req *http.Request) string {
	if req == nil || req.URL == nil {
		return ""
	}
	return req.URL.String()
}

// Get 构造并执行一个简单 GET (给脚本/调试用; 常规场景请用各 Service 方法).
func (c *Client) Get(ctx context.Context, urlStr string, v any) (*Response, error) {
	req, err := c.NewRequest(http.MethodGet, urlStr, nil)
	if err != nil {
		return nil, err
	}
	return c.Do(ctx, req, v)
}
