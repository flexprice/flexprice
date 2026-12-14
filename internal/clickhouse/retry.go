package clickhouse

import (
	"context"
	"database/sql/driver"
	"errors"
	"io"
	"net"
	"strings"
	"syscall"
	"time"

	clickhouse_go "github.com/ClickHouse/clickhouse-go/v2"
	chdriver "github.com/ClickHouse/clickhouse-go/v2/lib/driver"
)

const retryMaxAttempts = 3

var retryBackoff = [retryMaxAttempts - 1]time.Duration{50 * time.Millisecond, 200 * time.Millisecond}

// retryConn retries reads that fail on dead pooled connections.
type retryConn struct {
	chdriver.Conn
}

func isReadQuery(query string) bool {
	q := strings.ToUpper(strings.TrimSpace(query))
	return strings.HasPrefix(q, "SELECT") || strings.HasPrefix(q, "WITH")
}

func isConnError(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var exc *clickhouse_go.Exception
	if errors.As(err, &exc) {
		return false
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return false
	}
	for _, target := range []error{
		io.EOF, io.ErrUnexpectedEOF, syscall.ECONNRESET, syscall.EPIPE,
		syscall.ECONNREFUSED, driver.ErrBadConn, net.ErrClosed,
	} {
		if errors.Is(err, target) {
			return true
		}
	}
	return false
}

// withRetry runs op, retrying on connection errors.
func withRetry(ctx context.Context, query string, op func() error) error {
	err := op()
	if !isReadQuery(query) {
		return err
	}
	for i := 0; i < len(retryBackoff) && isConnError(err); i++ {
		if ctx.Err() != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(retryBackoff[i]):
		}
		err = op()
	}
	return err
}

func (c *retryConn) Select(ctx context.Context, dest any, query string, args ...any) error {
	return withRetry(ctx, query, func() error { return c.Conn.Select(ctx, dest, query, args...) })
}

func (c *retryConn) Query(ctx context.Context, query string, args ...any) (chdriver.Rows, error) {
	var rows chdriver.Rows
	err := withRetry(ctx, query, func() (err error) {
		rows, err = c.Conn.Query(ctx, query, args...)
		return err
	})
	return rows, err
}

func (c *retryConn) QueryRow(ctx context.Context, query string, args ...any) chdriver.Row {
	return &retryRow{conn: c.Conn, ctx: ctx, query: query, args: args, row: c.Conn.QueryRow(ctx, query, args...)}
}

// retryRow re-issues the query when the lazy row fails.
type retryRow struct {
	conn  chdriver.Conn
	ctx   context.Context
	query string
	args  []any
	row   chdriver.Row
}

func (r *retryRow) run(fn func(chdriver.Row) error) error {
	first := true
	return withRetry(r.ctx, r.query, func() error {
		if !first {
			r.row = r.conn.QueryRow(r.ctx, r.query, r.args...)
		}
		first = false
		return fn(r.row)
	})
}

func (r *retryRow) Err() error {
	return r.run(func(row chdriver.Row) error { return row.Err() })
}

func (r *retryRow) Scan(dest ...any) error {
	return r.run(func(row chdriver.Row) error { return row.Scan(dest...) })
}

func (r *retryRow) ScanStruct(dest any) error {
	return r.run(func(row chdriver.Row) error { return row.ScanStruct(dest) })
}
