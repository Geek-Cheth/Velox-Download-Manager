package engine

import (
	"context"
	"sync"
	"time"
)

// rateLimiter enforces a shared byte-per-second ceiling across all segments of a task.
// A limit of zero means unlimited.
type rateLimiter struct {
	mu       sync.Mutex
	kbps     int64
	nextFree time.Time
	wakeCh   chan struct{}
}

func newRateLimiter(kbps int64) *rateLimiter {
	if kbps < 0 {
		kbps = 0
	}
	return &rateLimiter{
		kbps:   kbps,
		wakeCh: make(chan struct{}),
	}
}

// SetLimitKBPS updates the shared rate limit (0 = unlimited) and wakes any waiting segments.
func (r *rateLimiter) SetLimitKBPS(kbps int64) {
	if kbps < 0 {
		kbps = 0
	}
	r.mu.Lock()
	r.kbps = kbps
	r.nextFree = time.Now()
	if r.wakeCh != nil {
		close(r.wakeCh)
	}
	r.wakeCh = make(chan struct{})
	r.mu.Unlock()
}

// LimitKBPS returns the currently configured limit in KB/s (0 = unlimited).
func (r *rateLimiter) LimitKBPS() int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.kbps
}

// Bound each in-flight read to about 100 ms of allowance. Low limits
// should still make visible progress rather than waiting for a full 16 KiB.
func (r *rateLimiter) readSize(maxBytes int) int {
	kbps := r.LimitKBPS()
	if kbps > 0 && kbps < int64(maxBytes) {
		return min(maxBytes, int(kbps*1024/10))
	}
	return maxBytes
}

// WaitN blocks until n bytes are permitted under the configured rate limit or ctx is canceled.
func (r *rateLimiter) WaitN(ctx context.Context, n int) error {
	if n <= 0 {
		return nil
	}

	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		r.mu.Lock()
		if r.kbps == 0 {
			r.mu.Unlock()
			return nil
		}

		now := time.Now()
		minNext := now.Add(-100 * time.Millisecond)
		if r.nextFree.Before(minNext) {
			r.nextFree = minNext
		}

		delta := time.Duration(float64(n) / (float64(r.kbps) * 1024) * float64(time.Second))
		r.nextFree = r.nextFree.Add(max(delta, time.Nanosecond))
		waitDur := r.nextFree.Sub(now)
		wake := r.wakeCh
		r.mu.Unlock()

		if waitDur <= 0 {
			return nil
		}
		timer := time.NewTimer(waitDur)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-wake:
			// Re-reserve under the new rate; a change isn't free bandwidth.
			timer.Stop()
		case <-timer.C:
			return ctx.Err()
		}
	}
}
