package cnb

import (
	"context"
	"net/http"
	"time"
)

// Hooks 是请求生命周期的可观测钩子, 全部可选.
//
// 钩子在请求 goroutine 中同步调用, 适合接入日志/指标/追踪 (如 oekit/logx、
// prometheus、OpenTelemetry), 但不要执行阻塞操作; 钩子内部 panic 会向上传播.
// Client 可并发使用, 钩子实现需自行保证线程安全.
type Hooks struct {
	// OnRequest 在每次 HTTP 尝试发出前调用 (含重试). attempt 从 1 开始.
	// 可在此注入追踪头或记录请求开始时间.
	OnRequest func(ctx context.Context, req *http.Request, attempt int)

	// OnResponse 在每次 HTTP 尝试返回后调用 (含重试), attempt 与 OnRequest 对应.
	// 流式响应 (resp.Streaming()) 在收到响应头后即回调, 此时 body 尚未读取;
	// 钩子内不要消费 resp.Body, 否则会抢走调用方的流式数据.
	OnResponse func(ctx context.Context, resp *Response, attempt int, err error)

	// OnRetry 在决定重试且退避等待完成后、下一次尝试发出前调用.
	OnRetry func(ctx context.Context, info RetryInfo)
}

// RetryInfo 描述一次即将发生的重试.
type RetryInfo struct {
	Method     string        // HTTP 方法
	URL        string        // 请求地址
	Attempt    int           // 即将进行的尝试序号 (2 表示第二次尝试)
	Delay      time.Duration // 实际等待时长
	StatusCode int           // 上一轮的 HTTP 状态码; 传输层错误时为 0
	Err        error         // 上一轮的错误 (可能为 nil)
}
