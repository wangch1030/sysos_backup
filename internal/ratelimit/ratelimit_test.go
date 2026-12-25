package ratelimit

import (
	"testing"
	"time"
)

// TestNilLimiter nil 接收者与零值都不阻塞——"不限速"是零成本路径。
func TestNilLimiter(t *testing.T) {
	var l *Limiter
	start := time.Now()
	l.Wait(1 << 30) // 1GiB：不限速应立即返回
	if elapsed := time.Since(start); elapsed > 50*time.Millisecond {
		t.Fatalf("nil 限速器不应等待: %v", elapsed)
	}
	if New(0) != nil || New(-1) != nil {
		t.Fatal("rate<=0 应返回 nil")
	}
	l.Wait(-5) // 负数同样立即返回
}

// TestBurstThenSteady 验证桶语义：初始满桶立即放行，
// 耗尽后按 rate 匀速（用宽松时间窗断言，避免 CI 抖动误报）。
func TestBurstThenSteady(t *testing.T) {
	rate := int64(2000) // 2KB/s
	l := NewWithBurst(rate, 2000)

	// 满桶：一次放行 2000 字节应立即完成
	start := time.Now()
	l.Wait(2000)
	if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
		t.Fatalf("满桶放行不应等待: %v", elapsed)
	}

	// 桶已空：再放行 3000 字节约需 1.5s（给 0.9s~4s 的宽松窗口）
	start = time.Now()
	l.Wait(3000)
	elapsed := time.Since(start)
	if elapsed < 900*time.Millisecond || elapsed > 4*time.Second {
		t.Fatalf("限速等待时间异常: %v（期望约 1.5s）", elapsed)
	}
}

// TestLargeThanBurst n 超过桶容量：按 rate 等待而非死锁。
func TestLargeThanBurst(t *testing.T) {
	l := NewWithBurst(10000, 1000) // 10KB/s，桶 1KB
	start := time.Now()
	l.Wait(5000) // 需约 0.5s（存量 1KB 抵扣后 ~0.4s）
	elapsed := time.Since(start)
	if elapsed < 200*time.Millisecond || elapsed > 3*time.Second {
		t.Fatalf("超桶容量等待时间异常: %v", elapsed)
	}
}

// TestConcurrent 并发 Wait 的总放行量受速率约束（粗粒度）。
func TestConcurrent(t *testing.T) {
	l := NewWithBurst(16000, 4000) // 16KB/s，桶 4KB
	done := make(chan struct{}, 8)
	start := time.Now()
	for i := 0; i < 8; i++ {
		go func() {
			l.Wait(4000)
			done <- struct{}{}
		}()
	}
	for i := 0; i < 8; i++ {
		select {
		case <-done:
		case <-time.After(20 * time.Second):
			t.Fatal("并发等待超时")
		}
	}
	// 32KB 总量、16KB/s：理论约 1.75s（首桶 4KB 立即）——下限从宽。
	if elapsed := time.Since(start); elapsed < 800*time.Millisecond {
		t.Fatalf("并发限速未生效: %v", elapsed)
	}
}
