package cnb

import (
	"context"
	"errors"
	"math/rand"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// 默认重试参数, 与 oekit/concurrency/retry 的退避口径对齐:
// 指数退避 + 比例抖动, 服务端 Retry-After 优先级更高.
const (
	DefaultRetryBaseDelay   = 200 * time.Millisecond
	DefaultRetryMaxDelay    = 3 * time.Second
	DefaultRetryJitterRatio = 0.2
	// MaxServerRetryAfter 是采信服务端 Retry-After 的默认上限.
	// 超过该值的建议不原地等待 (长时间限流应交由调用方切换/降级),
	// 可用 WithMaxRetryAfter 收紧.
	MaxServerRetryAfter = 5 * time.Minute

	// maxSafeRetryAfterSecs 是 delay-seconds 折算 time.Duration 的可表示上界:
	// int64 纳秒上界 ÷ 1e9 向下取整, 更大的秒数裸乘会溢出.
	maxSafeRetryAfterSecs int64 = 9223372036
)

// retryPolicy 是 Client 的重试配置 (见 WithRetry/WithBackoff/WithMaxRetryAfter).
type retryPolicy struct {
	max           int           // 最大重试次数 (不含首次)
	base          time.Duration // 首次退避基数
	maxDelay      time.Duration // 单次退避上限
	jitterRatio   float64       // 比例抖动; <0 关闭, 0 用默认值
	maxRetryAfter time.Duration // 采信 Retry-After 的上限; 0 用 MaxServerRetryAfter
}

func (p retryPolicy) baseDelay() time.Duration {
	if p.base > 0 {
		return p.base
	}
	return DefaultRetryBaseDelay
}

func (p retryPolicy) delayCap() time.Duration {
	if p.maxDelay > 0 {
		return p.maxDelay
	}
	return DefaultRetryMaxDelay
}

func (p retryPolicy) jitter() float64 {
	if p.jitterRatio < 0 {
		return 0
	}
	if p.jitterRatio == 0 {
		return DefaultRetryJitterRatio
	}
	return p.jitterRatio
}

func (p retryPolicy) retryAfterLimit() time.Duration {
	if p.maxRetryAfter > 0 {
		return p.maxRetryAfter
	}
	return MaxServerRetryAfter
}

// delay 计算第 attempt 次失败后的本地退避:
// base * 2^(attempt-1), 封顶 maxDelay, 再叠加 [0, ratio) 比例抖动.
func (p retryPolicy) delay(attempt int) time.Duration {
	base, maxDelay := p.baseDelay(), p.delayCap()
	if base > maxDelay {
		base = maxDelay
	}
	if attempt < 1 {
		attempt = 1
	}
	d := base
	for i := 1; i < attempt; i++ {
		if d >= maxDelay/2 {
			d = maxDelay
			break
		}
		d *= 2
	}
	if d > maxDelay {
		d = maxDelay
	}
	if ratio := p.jitter(); ratio > 0 {
		d = time.Duration(float64(d) * (1 + rand.Float64()*ratio)) //nolint:gosec // 抖动无需密码学安全
	}
	return d
}

// retryableStatus 是无论方法都安全重试的状态码:
// 429 被限流 (请求未执行), 502/503/504 网关错误 (上游大概率未执行).
var retryableStatus = map[int]bool{
	http.StatusTooManyRequests:    true,
	http.StatusBadGateway:         true,
	http.StatusServiceUnavailable: true,
	http.StatusGatewayTimeout:     true,
}

// isIdempotentMethod 判断方法是否幂等 (RFC 9110 §9.2.2 + 实务补充).
// 网络错误、500、408 仅对幂等方法重试, 避免重复执行写操作.
func isIdempotentMethod(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodPut,
		http.MethodDelete, http.MethodOptions, http.MethodTrace:
		return true
	}
	return false
}

// shouldRetry 判定一次请求是否应重试:
//   - 网络层错误 (resp == nil): 仅幂等方法 (context 取消/超时除外)
//   - 429/502/503/504: 所有方法
//   - 500/408: 仅幂等方法
//   - 其余 (含 4xx 业务错误、2xx 成功、解码错误): 不重试
func (c *Client) shouldRetry(req *http.Request, resp *Response, err error) bool {
	if resp == nil {
		if err == nil {
			return false
		}
		// 调用方主动终止或超时: 不重试
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return false
		}
		return isIdempotentMethod(req.Method)
	}
	if retryableStatus[resp.StatusCode] {
		return true
	}
	switch resp.StatusCode {
	case http.StatusInternalServerError, http.StatusRequestTimeout:
		return isIdempotentMethod(req.Method)
	}
	return false
}

// retryDelay 计算本次重试的等待时长: 本地指数退避, 服务端 Retry-After
// 可覆盖 (仍受 WithMaxRetryAfter 上限约束); 服务端建议不叠加抖动.
func (c *Client) retryDelay(resp *Response, attempt int) time.Duration {
	local := c.retry.delay(attempt)
	if resp == nil {
		return local
	}
	hint, ok := ParseRetryAfter(resp.Header.Get("Retry-After"), time.Now())
	if !ok || hint <= 0 {
		return local
	}
	return selectRetryDelay(local, hint, c.retry.retryAfterLimit())
}

// ParseRetryAfter 解析 Retry-After 头值 (RFC 9110 §10.2.3):
//   - delay-seconds: 非负整数, 含 "0"; 负数/超长秒数视为非法 (防溢出)
//   - HTTP-date: 接受 IMF-fixdate / RFC 850 / asctime; 过去时刻返回 0
//
// 返回的 bool 表示头是否携带了可解析建议 (0 也是建议).
// 解析结果不做上限钳制, 由 SelectRetryDelay/调用方按需取舍.
func ParseRetryAfter(v string, now time.Time) (time.Duration, bool) {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0, false
	}
	if secs, err := strconv.ParseInt(v, 10, 64); err == nil {
		if secs < 0 || secs > maxSafeRetryAfterSecs {
			return 0, false
		}
		return time.Duration(secs) * time.Second, true
	}
	if at, err := http.ParseTime(v); err == nil {
		d := at.Sub(now)
		if d < 0 {
			d = 0
		}
		return d, true
	}
	return 0, false
}

// SelectRetryDelay 在本地退避与 Retry-After 建议之间取舍:
// 建议 >0 且 (不超过 MaxServerRetryAfter 或小于本地退避) 时采信建议,
// 否则走本地退避. 自定义重试环可直接复用本函数.
func SelectRetryDelay(local, hint time.Duration) time.Duration {
	return selectRetryDelay(local, hint, MaxServerRetryAfter)
}

func selectRetryDelay(local, hint, limit time.Duration) time.Duration {
	if hint <= 0 {
		return local
	}
	if limit <= 0 {
		limit = MaxServerRetryAfter
	}
	if hint <= limit || hint < local {
		return hint
	}
	return local
}

// sleepCtx 等待 d, 期间 ctx 取消/超时则提前返回其错误.
func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
