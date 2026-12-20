package transfer

import (
	"context"
	"io"
	"sync"
	"time"
)

const (
	minLimiterBurst = 256 * 1024
	copyChunkBytes  = 32 * 1024
)

// RateLimiter implements a dynamically reconfigurable token-bucket limiter shared
// across concurrent transfer workers. A rate <= 0 means unlimited.
type RateLimiter struct {
	mu     sync.Mutex
	bps    int64
	burst  float64
	tokens float64
	last   time.Time
	notify chan struct{}
}

// NewRateLimiter creates a RateLimiter capped at bytesPerSec (<= 0 disables limiting).
func NewRateLimiter(bytesPerSec int64) *RateLimiter {
	l := &RateLimiter{
		notify: make(chan struct{}),
		last:   time.Now(),
	}
	l.SetRateBytesPerSec(bytesPerSec)
	return l
}

// SetRateMB updates the limit in MiB/s (clamped to [0, 500]) and wakes any waiters.
func (l *RateLimiter) SetRateMB(mb int) {
	if mb <= 0 {
		l.SetRateBytesPerSec(0)
		return
	}
	if mb > 500 {
		mb = 500
	}
	l.SetRateBytesPerSec(int64(mb) << 20)
}

// SetRateBytesPerSec updates the limit in bytes/sec (<= 0 disables limiting)
// and wakes any sleeping WaitN callers immediately so changes apply in real time.
func (l *RateLimiter) SetRateBytesPerSec(bps int64) {
	if bps < 0 {
		bps = 0
	}
	l.mu.Lock()
	l.bps = bps
	if bps > 0 {
		burst := float64(bps) / 4.0
		if burst < minLimiterBurst {
			burst = minLimiterBurst
		}
		l.burst = burst
		if l.tokens > burst {
			l.tokens = burst
		} else if l.tokens <= 0 {
			l.tokens = burst / 2
		}
		l.last = time.Now()
	} else {
		l.burst = 0
		l.tokens = 0
	}
	close(l.notify)
	l.notify = make(chan struct{})
	l.mu.Unlock()
}

// RateBytesPerSec returns the current limit in bytes/sec (0 if unlimited).
func (l *RateLimiter) RateBytesPerSec() int64 {
	if l == nil {
		return 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.bps
}

// WaitN blocks until n bytes can be transmitted under the current rate limit
// or ctx is canceled. If the rate is changed to unlimited while waiting, WaitN
// unblocks immediately.
func (l *RateLimiter) WaitN(ctx context.Context, n int) error {
	if l == nil || n <= 0 {
		return nil
	}
	remaining := n
	for remaining > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		l.mu.Lock()
		bps := l.bps
		if bps <= 0 {
			l.mu.Unlock()
			return nil
		}
		now := time.Now()
		if !l.last.IsZero() && now.After(l.last) {
			elapsed := now.Sub(l.last).Seconds()
			l.tokens += elapsed * float64(bps)
			if l.tokens > l.burst {
				l.tokens = l.burst
			}
		}
		l.last = now

		maxStep := int(l.burst)
		if maxStep < 1 {
			maxStep = 1
		}
		chunk := remaining
		if chunk > maxStep {
			chunk = maxStep
		}

		if l.tokens >= float64(chunk) {
			l.tokens -= float64(chunk)
			remaining -= chunk
			l.mu.Unlock()
			continue
		}

		need := float64(chunk) - l.tokens
		waitDur := time.Duration(need / float64(bps) * float64(time.Second))
		if waitDur < time.Millisecond {
			waitDur = time.Millisecond
		}
		ch := l.notify
		l.mu.Unlock()

		timer := time.NewTimer(waitDur)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-ch:
			timer.Stop()
		case <-timer.C:
		}
	}
	return nil
}

// throttledCopy streams src to dst while charging each chunk against lim.
func throttledCopy(ctx context.Context, dst io.Writer, src io.Reader, lim *RateLimiter) (int64, error) {
	buf := make([]byte, copyChunkBytes)
	var total int64
	for {
		nr, rerr := src.Read(buf)
		if nr > 0 {
			if err := lim.WaitN(ctx, nr); err != nil {
				return total, err
			}
			nw, werr := dst.Write(buf[:nr])
			if nw > 0 {
				total += int64(nw)
			}
			if werr != nil {
				return total, werr
			}
			if nw != nr {
				return total, io.ErrShortWrite
			}
		}
		if rerr != nil {
			if rerr == io.EOF {
				return total, nil
			}
			return total, rerr
		}
	}
}
