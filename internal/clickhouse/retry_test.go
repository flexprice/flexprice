package clickhouse

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"syscall"
	"testing"
	"time"

	clickhouse_go "github.com/ClickHouse/clickhouse-go/v2"
	chdriver "github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/stretchr/testify/assert"
)

var errConn = fmt.Errorf("query processing: failed to read first block packet from x:9000 (conn_id=1): %w", syscall.ECONNRESET)

type fakeConn struct {
	chdriver.Conn
	errs  []error
	calls int
}

func (f *fakeConn) next() error {
	f.calls++
	if f.calls <= len(f.errs) {
		return f.errs[f.calls-1]
	}
	return nil
}

func (f *fakeConn) Select(ctx context.Context, dest any, q string, args ...any) error {
	return f.next()
}

func (f *fakeConn) Query(ctx context.Context, q string, args ...any) (chdriver.Rows, error) {
	return nil, f.next()
}

func (f *fakeConn) QueryRow(ctx context.Context, q string, args ...any) chdriver.Row {
	return &fakeRow{err: f.next()}
}

func (f *fakeConn) Exec(ctx context.Context, q string, args ...any) error { return f.next() }

type fakeRow struct{ err error }

func (r *fakeRow) Err() error                { return r.err }
func (r *fakeRow) Scan(dest ...any) error    { return r.err }
func (r *fakeRow) ScanStruct(dest any) error { return r.err }

func TestRetryConn(t *testing.T) {
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	exc := &clickhouse_go.Exception{Code: 62, Message: "syntax"}

	tests := []struct {
		name      string
		ctx       context.Context
		query     string
		errs      []error
		method    string
		wantCalls int
		wantErr   bool
	}{
		{"conn error then success", context.Background(), "SELECT 1", []error{errConn}, "select", 2, false},
		{"three conn errors", context.Background(), "SELECT 1", []error{errConn, errConn, errConn}, "select", 3, true},
		{"exception no retry", context.Background(), "SELECT 1", []error{exc}, "select", 1, true},
		{"canceled ctx no retry", canceled, "SELECT 1", []error{errConn}, "select", 1, true},
		{"insert select no retry", context.Background(), "INSERT INTO t SELECT * FROM u", []error{errConn}, "query", 1, true},
		{"with retried", context.Background(), "  with x AS (SELECT 1) SELECT * FROM x", []error{errConn}, "query", 2, false},
		{"query row scan retried", context.Background(), "SELECT 1", []error{errConn}, "queryrow", 2, false},
		{"query row exhausted", context.Background(), "SELECT 1", []error{errConn, errConn, errConn}, "queryrow", 3, true},
		{"exec passthrough", context.Background(), "SELECT 1", []error{errConn}, "exec", 1, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := &fakeConn{errs: tt.errs}
			c := &retryConn{Conn: f}
			var err error
			switch tt.method {
			case "select":
				err = c.Select(tt.ctx, nil, tt.query)
			case "query":
				_, err = c.Query(tt.ctx, tt.query)
			case "queryrow":
				err = c.QueryRow(tt.ctx, tt.query).Scan()
			case "exec":
				err = c.Exec(tt.ctx, tt.query)
			}
			assert.Equal(t, tt.wantCalls, f.calls)
			assert.Equal(t, tt.wantErr, err != nil)
		})
	}
}

func TestRetryBackoffAborts(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	f := &fakeConn{errs: []error{errConn, errConn, errConn}}
	err := (&retryConn{Conn: f}).Select(ctx, nil, "SELECT 1")
	assert.Error(t, err)
	assert.Equal(t, 1, f.calls)
}

type timeoutErr struct{}

func (timeoutErr) Error() string   { return "i/o timeout" }
func (timeoutErr) Timeout() bool   { return true }
func (timeoutErr) Temporary() bool { return false }

func TestIsConnError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"eof", io.EOF, true},
		{"unexpected eof", io.ErrUnexpectedEOF, true},
		{"reset", syscall.ECONNRESET, true},
		{"epipe", syscall.EPIPE, true},
		{"refused", syscall.ECONNREFUSED, true},
		{"bad conn", driver.ErrBadConn, true},
		{"wrapped first block", errConn, true},
		{"canceled", context.Canceled, false},
		{"deadline", context.DeadlineExceeded, false},
		{"exception", &clickhouse_go.Exception{Code: 241}, false},
		{"wrapped exception", fmt.Errorf("w: %w", &clickhouse_go.Exception{Code: 241}), false},
		{"net timeout", fmt.Errorf("read: %w", timeoutErr{}), false},
		{"other", errors.New("boom"), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, isConnError(tt.err))
		})
	}
}
