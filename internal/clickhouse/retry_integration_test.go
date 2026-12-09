//go:build integration

package clickhouse

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	clickhouse_go "github.com/ClickHouse/clickhouse-go/v2"
)

// resetProxy forwards TCP and can RST old connections.
type resetProxy struct {
	ln       net.Listener
	target   string
	mu       sync.Mutex
	armedGen int64
	gen      int64
	resets   atomic.Int64
}

func newResetProxy(t *testing.T, target string) *resetProxy {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &resetProxy{ln: ln, target: target}
	go p.serve()
	t.Cleanup(func() { ln.Close() })
	return p
}

func (p *resetProxy) addr() string { return p.ln.Addr().String() }

// arm makes existing connections reset on next client write.
func (p *resetProxy) arm() {
	p.mu.Lock()
	p.gen++
	p.armedGen = p.gen
	p.mu.Unlock()
}

func (p *resetProxy) serve() {
	for {
		c, err := p.ln.Accept()
		if err != nil {
			return
		}
		p.mu.Lock()
		born := p.gen
		p.mu.Unlock()
		go p.handle(c.(*net.TCPConn), born)
	}
}

func (p *resetProxy) handle(client *net.TCPConn, born int64) {
	server, err := net.Dial("tcp", p.target)
	if err != nil {
		client.Close()
		return
	}
	defer server.Close()
	go func() { io.Copy(client, server); client.Close() }()
	buf := make([]byte, 32*1024)
	for {
		n, err := client.Read(buf)
		if n > 0 {
			p.mu.Lock()
			doomed := p.armedGen > born
			p.mu.Unlock()
			if doomed {
				p.resets.Add(1)
				client.SetLinger(0)
				client.Close()
				return
			}
			if _, werr := server.Write(buf[:n]); werr != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}

func openVia(t *testing.T, addr string) clickhouse_go.Conn {
	conn, err := clickhouse_go.Open(&clickhouse_go.Options{
		Addr:         []string{addr},
		Auth:         clickhouse_go.Auth{Username: "default"},
		MaxOpenConns: 4,
		MaxIdleConns: 4,
		DialTimeout:  2 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}

func targetAddr(t *testing.T) string {
	a := os.Getenv("CH_TEST_ADDR")
	if a == "" {
		t.Skip("CH_TEST_ADDR not set")
	}
	return a
}

func warm(t *testing.T, ctx context.Context, conn clickhouse_go.Conn) {
	var v uint8
	if err := conn.QueryRow(ctx, "SELECT 1").Scan(&v); err != nil {
		t.Fatalf("warm: %v", err)
	}
}

func TestIntegration_RawConnFailsOnReset(t *testing.T) {
	ctx := context.Background()
	p := newResetProxy(t, targetAddr(t))
	conn := openVia(t, p.addr())
	warm(t, ctx, conn)
	p.arm()

	var v uint8
	err := conn.QueryRow(ctx, "SELECT 1").Scan(&v)
	if err == nil {
		t.Fatal("expected raw conn to fail after reset")
	}
	t.Logf("raw error: %v", err)
	if !errors.Is(err, syscall.ECONNRESET) && !errors.Is(err, io.EOF) {
		t.Fatalf("unexpected error kind: %v", err)
	}
	if !isConnError(err) {
		t.Fatalf("isConnError false for %v", err)
	}
}

func TestIntegration_RetryConnSurvivesReset(t *testing.T) {
	ctx := context.Background()
	p := newResetProxy(t, targetAddr(t))
	store := &ClickHouseStore{conn: openVia(t, p.addr())}
	warm(t, ctx, store.GetRawConn())

	p.arm()
	var v uint8
	if err := store.GetConn().QueryRow(ctx, "SELECT 1").Scan(&v); err != nil {
		t.Fatalf("QueryRow after reset: %v", err)
	}
	if v != 1 || p.resets.Load() != 1 {
		t.Fatalf("v=%d resets=%d", v, p.resets.Load())
	}

	warm(t, ctx, store.GetRawConn())
	p.arm()
	rows, err := store.GetConn().Query(ctx, "WITH 2 AS x SELECT x")
	if err != nil {
		t.Fatalf("Query after reset: %v", err)
	}
	rows.Close()
	t.Logf("resets survived: %d", p.resets.Load())
}

func TestIntegration_WriteNotRetried(t *testing.T) {
	ctx := context.Background()
	p := newResetProxy(t, targetAddr(t))
	store := &ClickHouseStore{conn: openVia(t, p.addr())}
	if err := store.GetRawConn().Exec(ctx, "CREATE TABLE IF NOT EXISTS default.fle2596 (x UInt8) ENGINE=Memory"); err != nil {
		t.Fatal(err)
	}
	p.arm()
	err := store.GetConn().Exec(ctx, "INSERT INTO default.fle2596 VALUES (1)")
	if err == nil {
		t.Fatal("expected insert to fail once, not be retried")
	}
	if p.resets.Load() != 1 {
		t.Fatalf("insert retried: resets=%d", p.resets.Load())
	}
}
