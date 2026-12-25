// Package ratelimit 提供令牌桶字节限速器（纯标准库）。
//
// 用途：agent 与服务端之间的备份数据传输（块上传/下载）按带宽限速，
// 避免生产网/广域网备份打爆链路。语义：
//
//   - rate：每秒允许的字节数；burst：桶容量（缺省 1 秒的量）。
//   - Wait(n) 阻塞直到放行 n 字节；n 超过桶容量时按 rate 直接等待。
//   - nil *Limiter 上的 Wait 立即返回——"不限速"零成本表达为 nil。
package ratelimit

import (
	"math"
	"sync"
	"time"
)

// Limiter 是令牌桶限速器，并发安全。
type Limiter struct {
	mu     sync.Mutex
	rate   float64 // 字节/秒
	burst  float64 // 桶容量（字节）
	tokens float64
	last   time.Time
}

// New 创建限速器：rate 字节/秒，桶容量为 1 秒的量（至少 64KiB，
// 允许小幅突发而不拖慢大块传输）。rate <= 0 返回 nil（不限速）。
func New(rate int64) *Limiter {
	if rate <= 0 {
		return nil
	}
	burst := math.Max(float64(rate), 64<<10)
	return &Limiter{rate: float64(rate), burst: burst, tokens: burst, last: time.Now()}
}

// NewWithBurst 显式指定桶容量（字节）。
func NewWithBurst(rate, burst int64) *Limiter {
	if rate <= 0 {
		return nil
	}
	return &Limiter{rate: float64(rate), burst: math.Max(float64(burst), 1), tokens: float64(burst), last: time.Now()}
}

// Wait 阻塞直到放行 n 字节。nil 接收者或 n<=0 立即返回。
func (l *Limiter) Wait(n int64) {
	if l == nil || n <= 0 {
		return
	}
	if float64(n) > l.burst {
		// 超过桶容量：令牌最多攒到 burst，永远等不满 n——
		// 改为按速率摊开等待，等效对大块匀速流式放行。
		time.Sleep(time.Duration(float64(n) / l.rate * float64(time.Second)))
		return
	}
	for {
		l.mu.Lock()
		now := time.Now()
		l.tokens = math.Min(l.burst, l.tokens+now.Sub(l.last).Seconds()*l.rate)
		l.last = now
		if l.tokens >= float64(n) {
			l.tokens -= float64(n)
			l.mu.Unlock()
			return
		}
		need := float64(n) - l.tokens
		wait := time.Duration(need/l.rate*float64(time.Second)) + time.Millisecond
		l.mu.Unlock()
		time.Sleep(wait)
	}
}
