package explorer

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestMaxTimeClamp(t *testing.T) {
	for ms, want := range map[int64]time.Duration{
		-1: time.Minute, 0: time.Minute, 1: time.Millisecond, 90_000: 90 * time.Second,
		600_000: 10 * time.Minute, 1 << 62: 10 * time.Minute,
	} {
		if got := maxTime(ms); got != want {
			t.Errorf("maxTime(%d) = %v, want %v", ms, got, want)
		}
	}
}

// The explorer has no client, so reaching the server would panic: each of these must be
// refused by the policy first.
func TestPipelinePolicyRefusesBeforeServer(t *testing.T) {
	e := &Explorer{}
	ctx := context.Background()
	pol := PipelinePolicy{
		Read:  func(c string) bool { return c == "a" },
		Write: func(c string) bool { return c == "a" },
	}
	const secretLookup = `[{"$lookup": {"from": "secret", "as": "s", "pipeline": []}}]`
	_, previewErr := e.PreviewStages(ctx, "db", "a", secretLookup, pol, 10)
	for name, err := range map[string]error{
		"preview reaching unreadable collection": previewErr,
		"view on unreadable source":              e.UpdateView(ctx, "db", "v", "secret", "[]", pol),
		"view reaching unreadable collection":    e.UpdateView(ctx, "db", "v", "a", secretLookup, pol),
		"view with $out":                         e.UpdateView(ctx, "db", "v", "a", `[{"$out": "a"}]`, pol),
	} {
		var ie *InputError
		if !errors.As(err, &ie) {
			t.Errorf("%s: expected *InputError, got %v", name, err)
		}
	}
}
