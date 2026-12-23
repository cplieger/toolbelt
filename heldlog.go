package toolbelt

import (
	"context"
	"log/slog"
	"slices"
	"sync"
)

// heldLog holds what code under a store lock logs until the lock is released:
// an app's log handler may call back into the engine, and one called under
// the lock would wait on it forever.
type heldLog struct {
	records []heldRecord
	mu      sync.Mutex
}

type heldRecord struct {
	ctx   context.Context
	scope []heldScope
	rec   slog.Record
}

// heldScope is one WithGroup step (group set) or WithAttrs step.
type heldScope struct {
	group string
	attrs []slog.Attr
}

// heldHandler records into a heldLog. It takes every level: the logger it is
// replayed to judges each record then.
type heldHandler struct {
	log   *heldLog
	scope []heldScope
}

func (*heldHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *heldHandler) Handle(ctx context.Context, r slog.Record) error { //nolint:gocritic // hugeParam: slog.Handler's own signature
	h.log.mu.Lock()
	defer h.log.mu.Unlock()
	h.log.records = append(h.log.records, heldRecord{ctx: ctx, scope: h.scope, rec: r.Clone()})
	return nil
}

func (h *heldHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	if len(attrs) == 0 {
		return h
	}
	return &heldHandler{log: h.log, scope: append(slices.Clip(h.scope), heldScope{attrs: slices.Clone(attrs)})}
}

func (h *heldHandler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	return &heldHandler{log: h.log, scope: append(slices.Clip(h.scope), heldScope{group: name})}
}

// replay hands every held record to to's handler in the order it was logged.
func (l *heldLog) replay(to *slog.Logger) {
	l.mu.Lock()
	records := l.records
	l.records = nil
	l.mu.Unlock()
	for i := range records {
		hr := &records[i]
		h := to.Handler()
		for _, s := range hr.scope {
			if s.group != "" {
				h = h.WithGroup(s.group)
			} else {
				h = h.WithAttrs(slices.Clone(s.attrs))
			}
		}
		if h.Enabled(hr.ctx, hr.rec.Level) {
			_ = h.Handle(hr.ctx, hr.rec)
		}
	}
}
