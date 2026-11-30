package client

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"
)

func TestRunGivesUpAfterMaxReconnects(t *testing.T) {
	var attempts int
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	start := time.Now()
	err := Run(ctx, Options{
		ServerAddr:     "127.0.0.1:1", // connection refused
		LocalAddr:      "127.0.0.1:1",
		ReconnectDelay: 10 * time.Millisecond,
		DialTimeout:    20 * time.Millisecond,
		OnState: func(s State) {
			if s == StateConnecting {
				attempts++
			}
		},
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err == nil || !strings.Contains(err.Error(), "gave up after 3 reconnect attempts") {
		t.Fatalf("expected give-up error, got %v", err)
	}
	if attempts != maxReconnects+1 {
		t.Errorf("attempts=%d, want %d (initial + %d retries)", attempts, maxReconnects+1, maxReconnects)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("took %v, expected to stop quickly", elapsed)
	}
}
