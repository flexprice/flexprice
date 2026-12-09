package postgres

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"time"
)

// SessionLock is an advisory lock held on its own connection: it lasts until Release, or until that connection
// closes, so a crashed process frees it without anyone cleaning up.
type SessionLock interface {
	Release(ctx context.Context) error
}

// errNoWriterDB is returned by session locks on a client built without its writer *sql.DB.
var errNoWriterDB = errors.New("session advisory locks need the writer database handle")

// TryLockSession takes the session advisory lock on key on a connection pinned for it, without waiting; ok is false
// when another session holds it. The caller must Release the lock.
func (c *Client) TryLockSession(ctx context.Context, key string) (SessionLock, bool, error) {
	if c.writerDB == nil {
		return nil, false, errNoWriterDB
	}
	conn, err := c.writerDB.Conn(ctx)
	if err != nil {
		return nil, false, fmt.Errorf("failed to pin a connection for the session lock: %w", err)
	}
	var locked bool
	if err := conn.QueryRowContext(ctx, "SELECT pg_try_advisory_lock(hashtext($1))", key).Scan(&locked); err != nil {
		conn.Close() // #nosec G104 -- returning the query error
		return nil, false, fmt.Errorf("failed to try the session lock: %w", err)
	}
	if !locked {
		return nil, false, conn.Close()
	}
	return &sessionLock{conn: conn, key: key}, true, nil
}

// IsSessionLocked reports whether any session holds the advisory lock on key.
func (c *Client) IsSessionLocked(ctx context.Context, key string) (bool, error) {
	if c.writerDB == nil {
		return false, errNoWriterDB
	}
	tx, err := c.writerDB.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("failed to check the session lock: %w", err)
	}
	defer tx.Rollback() // #nosec G104 -- read-only probe; rolling back releases the probe's lock
	// A transaction-level try-lock conflicts with any session holding the lock and is released on rollback.
	var free bool
	if err := tx.QueryRowContext(ctx, "SELECT pg_try_advisory_xact_lock(hashtext($1))", key).Scan(&free); err != nil {
		return false, fmt.Errorf("failed to check the session lock: %w", err)
	}
	return !free, nil
}

type sessionLock struct {
	conn *sql.Conn
	key  string
}

// Release unlocks and returns the connection to the pool; when the unlock fails the connection is discarded, which
// frees the lock too.
func (l *sessionLock) Release(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	_, unlockErr := l.conn.ExecContext(ctx, "SELECT pg_advisory_unlock(hashtext($1))", l.key)
	if unlockErr != nil {
		// Back in the pool the connection would keep holding the lock, so it is discarded instead.
		_ = l.conn.Raw(func(any) error { return driver.ErrBadConn })
	}
	return errors.Join(unlockErr, l.conn.Close())
}
