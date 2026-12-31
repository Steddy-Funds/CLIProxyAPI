package usagetest

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

const ClientKey = "client-key-1"

type Ledger struct {
	AuthID    string
	ClientKey string

	mu      sync.Mutex
	records []usage.Record
	drained chan struct{}
}

type Record struct {
	Failed        bool
	Input, Output int64
}

type noopPlugin struct{}

func (noopPlugin) HandleUsage(context.Context, usage.Record) {}

func NewLedger(t *testing.T) *Ledger {
	t.Helper()
	ledger := &Ledger{AuthID: "login-" + t.Name(), ClientKey: ClientKey, drained: make(chan struct{}, 1)}
	usage.RegisterNamedPlugin(t.Name(), ledger)
	t.Cleanup(func() { usage.RegisterNamedPlugin(t.Name(), noopPlugin{}) })
	return ledger
}

func (l *Ledger) HandleUsage(_ context.Context, record usage.Record) {
	switch record.AuthID {
	case l.AuthID:
		l.mu.Lock()
		l.records = append(l.records, record)
		l.mu.Unlock()
	case l.AuthID + "/drained":
		l.drained <- struct{}{}
	}
}

func (l *Ledger) Context(t *testing.T) (context.Context, context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithCancel(usage.WithAPIKey(t.Context(), l.ClientKey))
	t.Cleanup(cancel)
	return ctx, cancel
}

func (l *Ledger) Records(t *testing.T) []usage.Record {
	t.Helper()
	usage.PublishRecord(context.Background(), usage.Record{AuthID: l.AuthID + "/drained"})
	select {
	case <-l.drained:
	case <-time.After(10 * time.Second):
		t.Fatal("usage queue did not drain")
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]usage.Record(nil), l.records...)
}

func (l *Ledger) recordsOnceBooked(t *testing.T, count int) []usage.Record {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	records := l.Records(t)
	for len(records) < count && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
		records = l.Records(t)
	}
	return records
}

func (l *Ledger) Expect(t *testing.T, want ...Record) {
	t.Helper()
	records := l.recordsOnceBooked(t, len(want))
	if len(records) != len(want) {
		t.Fatalf("got %d usage records, want %d: %+v", len(records), len(want), records)
	}
	for i, record := range records {
		if got := (Record{record.Failed, record.Detail.InputTokens, record.Detail.OutputTokens}); got != want[i] {
			t.Errorf("usage record %d = %+v, want %+v", i, got, want[i])
		}
		if record.APIKey != l.ClientKey {
			t.Errorf("usage record %d: client key = %q, want %q", i, record.APIKey, l.ClientKey)
		}
	}
}
