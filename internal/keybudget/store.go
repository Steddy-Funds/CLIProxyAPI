package keybudget

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/kvstore"
	log "github.com/sirupsen/logrus"
)

const (
	storePrefix  = "kb:v1:"
	valueVersion = 1
)

var (
	errNoKVStore       = errors.New("the kv store is off")
	errUnreadableValue = errors.New("decode value")
)

type storedValue struct {
	Version int             `json:"v"`
	Value   json.RawMessage `json:"d"`
}

type KV struct {
	client func() (kvstore.KVClient, bool, error)

	writing sync.Mutex

	mu      sync.Mutex
	pending map[string]pendingValue
	order   uint64
}

type pendingValue struct {
	encoded []byte
	ttl     time.Duration
	order   uint64
}

var _ Store = (*KV)(nil)

func NewKV(client func() (kvstore.KVClient, bool, error)) *KV {
	if client == nil {
		client = kvstore.CurrentKVClient
	}
	return &KV{client: client, pending: map[string]pendingValue{}}
}

func (s *KV) current() (kvstore.KVClient, error) {
	client, on, err := s.client()
	if err != nil {
		return nil, err
	}
	if !on || client == nil {
		return nil, errNoKVStore
	}
	return client, nil
}

func (s *KV) Load(key string, into any) (bool, error) {
	s.mu.Lock()
	waiting, ok := s.pending[key]
	s.mu.Unlock()
	if ok {
		return true, decodeValue(waiting.encoded, into)
	}
	client, err := s.current()
	if err != nil {
		return false, err
	}
	encoded, found, err := client.KVGet(context.Background(), storePrefix+key)
	if err != nil || !found {
		return false, err
	}
	return true, decodeValue(encoded, into)
}

func (s *KV) Save(key string, value any, ttl time.Duration) {
	encoded, err := encodeValue(value)
	if err != nil {
		log.Errorf("key budgets: a value can't be encoded: %v", err)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.order++
	s.pending[key] = pendingValue{encoded: encoded, ttl: ttl, order: s.order}
}

func (s *KV) SaveNow(ctx context.Context, key string, value any, ttl time.Duration) error {
	encoded, err := encodeValue(value)
	if err != nil {
		return err
	}
	s.mu.Lock()
	before := s.order
	s.mu.Unlock()
	s.writing.Lock()
	defer s.writing.Unlock()
	client, err := s.current()
	if err != nil {
		return err
	}
	if err = setValue(ctx, client, key, encoded, ttl); err != nil {
		return err
	}
	if syncer, ok := client.(interface{ KVSync(context.Context) error }); ok {
		if err = syncer.KVSync(ctx); err != nil {
			return fmt.Errorf("sync kv store: %w", err)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pending[key].order <= before {
		delete(s.pending, key)
	}
	return nil
}

func (s *KV) Flush(ctx context.Context) error {
	s.writing.Lock()
	defer s.writing.Unlock()
	s.mu.Lock()
	batch := make(map[string]pendingValue, len(s.pending))
	for key, value := range s.pending {
		batch[key] = value
	}
	s.mu.Unlock()
	if len(batch) == 0 {
		return nil
	}
	client, err := s.current()
	if err != nil {
		return err
	}
	var failed error
	for key, value := range batch {
		if err = setValue(ctx, client, key, value.encoded, value.ttl); err != nil {
			failed = errors.Join(failed, err)
			continue
		}
		s.mu.Lock()
		if s.pending[key].order == value.order {
			delete(s.pending, key)
		}
		s.mu.Unlock()
	}
	return failed
}

func setValue(ctx context.Context, client kvstore.KVClient, key string, encoded []byte, ttl time.Duration) error {
	if _, err := client.KVSet(ctx, storePrefix+key, encoded, kvstore.KVSetOptions{EX: ttl}); err != nil {
		return fmt.Errorf("write %s: %w", key, err)
	}
	return nil
}

func encodeValue(value any) ([]byte, error) {
	inner, err := json.Marshal(value)
	if err != nil {
		return nil, fmt.Errorf("encode value: %w", err)
	}
	encoded, err := json.Marshal(storedValue{Version: valueVersion, Value: inner})
	if err != nil {
		return nil, fmt.Errorf("encode value: %w", err)
	}
	return encoded, nil
}

func decodeValue(encoded []byte, into any) error {
	var stored storedValue
	if err := json.Unmarshal(encoded, &stored); err != nil {
		return fmt.Errorf("%w: %w", errUnreadableValue, err)
	}
	if stored.Version != valueVersion {
		return fmt.Errorf("%w: it has version %d", errUnreadableValue, stored.Version)
	}
	if err := json.Unmarshal(stored.Value, into); err != nil {
		return fmt.Errorf("%w: %w", errUnreadableValue, err)
	}
	return nil
}
