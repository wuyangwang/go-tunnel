// Package guilog provides a bounded slog handler for the GUI log panel.
package guilog

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
)

// Buffer keeps the most recent log records and formats them for display.
type Buffer struct {
	mu      sync.Mutex
	limit   int
	entries []slog.Record
	version uint64
}

var _ slog.Handler = (*Buffer)(nil)

// New creates a buffer holding at most limit records.
func New(limit int) *Buffer {
	if limit <= 0 {
		limit = 500
	}
	return &Buffer{limit: limit}
}

func (b *Buffer) Enabled(context.Context, slog.Level) bool { return true }

func (b *Buffer) Handle(_ context.Context, r slog.Record) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.entries) == b.limit {
		copy(b.entries, b.entries[1:])
		b.entries[len(b.entries)-1] = r.Clone()
	} else {
		b.entries = append(b.entries, r.Clone())
	}
	b.version++
	return nil
}

func (b *Buffer) WithAttrs([]slog.Attr) slog.Handler { return b }
func (b *Buffer) WithGroup(string) slog.Handler      { return b }

// Version changes whenever a record is added; the UI uses it to throttle
// redraws without locking around every log write.
func (b *Buffer) Version() uint64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.version
}

// Snapshot returns the current records formatted as single-line messages.
func (b *Buffer) Snapshot() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]string, 0, len(b.entries))
	for _, r := range b.entries {
		line := fmt.Sprintf("%s %-5s %s", r.Time.Format("15:04:05"), r.Level.String(), r.Message)
		r.Attrs(func(a slog.Attr) bool {
			line += fmt.Sprintf(" %s=%v", a.Key, a.Value)
			return true
		})
		out = append(out, line)
	}
	return out
}

// Clear removes all records.
func (b *Buffer) Clear() {
	b.mu.Lock()
	b.entries = nil
	b.version++
	b.mu.Unlock()
}
