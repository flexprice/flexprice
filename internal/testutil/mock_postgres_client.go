package testutil

import (
	"context"
	"sync"

	"github.com/flexprice/flexprice/ent"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/types"
)

var _ postgres.IClient = (*MockPostgresClient)(nil) // Ensure MockPostgresClient implements IClient

// MockPostgresClient is a mock implementation of postgres client for testing
type MockPostgresClient struct {
	entClient *ent.Client
	logger    *logger.Logger
	// sessionLocks are the session advisory locks held, by key.
	mu           sync.Mutex
	sessionLocks map[string]bool
}

// NewMockPostgresClient creates a new mock postgres client
func NewMockPostgresClient(logger *logger.Logger) postgres.IClient {
	return &MockPostgresClient{
		logger:       logger,
		sessionLocks: map[string]bool{},
	}
}

// WithTx executes the given function within a transaction
func (c *MockPostgresClient) WithTx(ctx context.Context, fn func(context.Context) error) error {
	// If we're already in a transaction, reuse it
	if tx := c.TxFromContext(ctx); tx != nil {
		return fn(ctx)
	}

	// For testing, we just execute the function without a real transaction
	return fn(ctx)
}

// TxFromContext returns the transaction from context if it exists
func (c *MockPostgresClient) TxFromContext(ctx context.Context) *ent.Tx {
	if tx, ok := ctx.Value(types.CtxDBTransaction).(*ent.Tx); ok {
		return tx
	}
	return nil
}

// Writer returns the writer client for write operations
func (c *MockPostgresClient) Writer(ctx context.Context) *ent.Client {
	if tx := c.TxFromContext(ctx); tx != nil {
		return tx.Client()
	}
	return c.entClient
}

// Reader returns the appropriate client for read operations
func (c *MockPostgresClient) Reader(ctx context.Context) *ent.Client {
	if tx := c.TxFromContext(ctx); tx != nil {
		return tx.Client()
	}
	return c.entClient
}

// LockWithWait is a no-op for mock client
func (c *MockPostgresClient) LockWithWait(ctx context.Context, req postgres.LockRequest) error {
	return nil
}

// LockSharedWithWait is a no-op for mock client
func (c *MockPostgresClient) LockSharedWithWait(ctx context.Context, req postgres.LockRequest) error {
	return nil
}

// TryLockSession takes the in-memory session lock on key unless it is held.
func (c *MockPostgresClient) TryLockSession(_ context.Context, key string) (postgres.SessionLock, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.sessionLocks[key] {
		return nil, false, nil
	}
	c.sessionLocks[key] = true
	return &mockSessionLock{client: c, key: key}, true, nil
}

// IsSessionLocked reports whether the in-memory session lock on key is held.
func (c *MockPostgresClient) IsSessionLocked(_ context.Context, key string) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sessionLocks[key], nil
}

type mockSessionLock struct {
	client *MockPostgresClient
	key    string
}

func (l *mockSessionLock) Release(context.Context) error {
	l.client.mu.Lock()
	defer l.client.mu.Unlock()
	delete(l.client.sessionLocks, l.key)
	return nil
}

func (c *MockPostgresClient) Close() error {
	return nil
}
