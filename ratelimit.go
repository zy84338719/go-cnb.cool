package cnb

import (
	"context"
	"math"
	"sync"
	"time"
)

// rateLimiter 是客户端侧令牌桶限流器, 用于主动控制请求速率、减少 429.
//
// 采用虚拟预约: 令牌不足时先把令牌扣成负数并计算需要等待的时长,
// 等待结束后直接放行 —— 并发调用下按到达顺序排队, 不会出现所有
// goroutine 同时醒来抢同一个令牌的惊群.
type rateLimiter struct {
	mu     sync.Mutex
	qps    float64
	burst  float64
	tokens float64
	last   time.Time
}

func newRateLimiter(qps float64, burst int) *rateLimiter {
	if qps <= 0 || math.IsNaN(qps) || math.IsInf(qps, 0) {
		return nil
	}
	if burst < 1 {
		burst = int(qps) // 未显式指定时给约 1 秒的突发额度
		if burst < 1 {
			burst = 1
		}
	}
	return &rateLimiter{
		qps:    qps,
		burst:  float64(burst),
		tokens: float64(burst),
		last:   time.Now(),
	}
}

// wait 预约一个令牌; 需要等待时阻塞到令牌可用或 ctx 结束.
func (l *rateLimiter) wait(ctx context.Context) error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	now := time.Now()
	l.tokens += now.Sub(l.last).Seconds() * l.qps
	if l.tokens > l.burst {
		l.tokens = l.burst
	}
	l.last = now
	l.tokens--
	wait := time.Duration(0)
	if l.tokens < 0 {
		wait = time.Duration(-l.tokens / l.qps * float64(time.Second))
	}
	l.mu.Unlock()

	if err := sleepCtx(ctx, wait); err != nil {
		// 等待被取消: 归还本次预约, 避免限流器被取消的调用持续饿死.
		l.mu.Lock()
		l.tokens++
		if l.tokens > l.burst {
			l.tokens = l.burst
		}
		l.mu.Unlock()
		return err
	}
	return nil
}
