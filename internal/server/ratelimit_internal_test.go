package server

import (
	"fmt"
	"testing"
	"time"
)

func TestLoginRateLimiterCapAndEviction(t *testing.T) {
	limiter := newLoginRateLimiter(5*time.Minute, 5)

	// Record 2048 distinct IPs; every single one fits within the 2048 cap.
	for i := 0; i < 2048; i++ {
		ip := fmt.Sprintf("203.0.%d.%d", i/256, i%256)
		limiter.recordFailure(ip)
	}
	if got := len(limiter.attempts); got != 2048 {
		t.Fatalf("attempts len = %d, want 2048", got)
	}

	// Recording 500 more rotating IPs must keep attempts capped at <= 2048 and evict oldest entries.
	for i := 2048; i < 2548; i++ {
		ip := fmt.Sprintf("203.0.%d.%d", i/256, i%256)
		limiter.recordFailure(ip)
		if got := len(limiter.attempts); got > 2048 {
			t.Fatalf("attempts len grew to %d after insert %d, want <= 2048", got, i)
		}
	}

	// Latest entry must be tracked, and oldest entry must have been evicted.
	if _, ok := limiter.attempts["203.0.0.0"]; ok {
		t.Fatalf("expected oldest entry 203.0.0.0 to be evicted")
	}
	if _, ok := limiter.attempts["203.0.9.243"]; !ok {
		t.Fatalf("expected newest entry 203.0.9.243 to be retained")
	}
}
