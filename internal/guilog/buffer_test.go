package guilog

import (
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"
)

func TestBufferKeepsMostRecent(t *testing.T) {
	b := New(3)
	for i := 0; i < 5; i++ {
		r := slog.NewRecord(time.Time{}, slog.LevelInfo, "line", 0)
		r.AddAttrs(slog.Int("n", i))
		if err := b.Handle(context.Background(), r); err != nil {
			t.Fatal(err)
		}
	}
	lines := b.Snapshot()
	if len(lines) != 3 {
		t.Fatalf("got %d lines, want 3", len(lines))
	}
	if !strings.Contains(lines[0], "n=2") || !strings.Contains(lines[2], "n=4") {
		t.Fatalf("unexpected window: %q", lines)
	}
	if v := b.Version(); v != 5 {
		t.Fatalf("version=%d, want 5", v)
	}
	b.Clear()
	if len(b.Snapshot()) != 0 {
		t.Fatal("clear left records")
	}
}
