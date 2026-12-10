package banktransaction

import (
	"context"
	"encoding/binary"
	"testing"
	"time"

	cerrors "github.com/cockroachdb/errors"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/stretchr/testify/require"
)

const (
	secFree       = 0xFFFFFFFF
	secEndOfChain = 0xFFFFFFFE
)

// compoundFile is a minimal OLE2 container (version 3, 512-byte sectors) whose header lists numFAT FAT sectors and a
// DIFAT chain from firstDIFAT, followed by the given sectors.
func compoundFile(numFAT, firstDIFAT, numDIFAT uint32, sectors ...[]uint32) []byte {
	le := binary.LittleEndian
	header := make([]byte, 512)
	copy(header, ole2Magic)
	le.PutUint16(header[24:], 0x3E)
	le.PutUint16(header[26:], 3)
	le.PutUint16(header[28:], 0xFFFE)
	le.PutUint16(header[30:], 9)
	le.PutUint16(header[32:], 6)
	le.PutUint32(header[44:], numFAT)
	le.PutUint32(header[48:], secEndOfChain)
	le.PutUint32(header[56:], 0x1000)
	le.PutUint32(header[60:], secEndOfChain)
	le.PutUint32(header[68:], firstDIFAT)
	le.PutUint32(header[72:], numDIFAT)
	for i := range 109 {
		le.PutUint32(header[76+4*i:], secFree)
	}
	data := header
	for _, entries := range sectors {
		sector := make([]byte, 512)
		for i := range 128 {
			value := uint32(secFree)
			if i < len(entries) {
				value = entries[i]
			}
			le.PutUint32(sector[4*i:], value)
		}
		data = append(data, sector...)
	}
	return data
}

// difatSector is a DIFAT sector naming the given FAT sectors whose last entry chains to next.
func difatSector(next uint32, fat ...uint32) []uint32 {
	entries := make([]uint32, 128)
	for i := range entries {
		entries[i] = secFree
	}
	copy(entries, fat)
	entries[127] = next
	return entries
}

// spinningXLS loops on its own DIFAT sector forever without allocating.
func spinningXLS() []byte { return compoundFile(1, 0, 1, difatSector(0)) }

func testXLSReader(change func(r *LegacyXLSReader)) *LegacyXLSReader {
	r := NewLegacyXLSReader(nil)
	change(r)
	return r
}

func requireUnreadable(t *testing.T, err error, reason string) {
	t.Helper()
	require.True(t, ierr.IsValidation(err), "%v", err)
	require.Equal(t, "We couldn't read this .xls file. Save it as .xlsx or .csv and upload that.", cerrors.FlattenHints(err))
	require.Contains(t, err.Error(), reason)
}

func TestLegacyXLSReader(t *testing.T) {
	ctx := context.Background()

	t.Run("a valid file is read", func(t *testing.T) {
		sheets, err := NewLegacyXLSReader(nil).read(ctx, readStatementFixture(t, "hdfc-statement.xls"))
		require.NoError(t, err)
		require.Len(t, sheets, 1)
		require.Equal(t, "Statement", sheets[0].Name)
	})

	t.Run("a DIFAT chain that loops on itself is killed at the timeout", func(t *testing.T) {
		r := testXLSReader(func(r *LegacyXLSReader) { r.timeout = 2 * time.Second })
		started := time.Now()
		_, err := r.read(ctx, spinningXLS())
		requireUnreadable(t, err, "timed out")
		require.Less(t, time.Since(started), 5*time.Second)
	})

	t.Run("a looping DIFAT chain that keeps allocating is stopped by the memory cap", func(t *testing.T) {
		r := testXLSReader(func(r *LegacyXLSReader) { r.timeout, r.maxHeap = 20*time.Second, 64<<20 })
		started := time.Now()
		_, err := r.read(ctx, compoundFile(1, 0, 1, difatSector(0, 1), make([]uint32, 128)))
		requireUnreadable(t, err, "heap over 67108864 bytes")
		require.Less(t, time.Since(started), 15*time.Second, "well before the timeout")
	})

	t.Run("a FAT sector count far past any real file kills only the child, and only its last line is kept", func(t *testing.T) {
		_, err := NewLegacyXLSReader(nil).read(ctx, compoundFile(0x7FFFFFFF, secEndOfChain, 0))
		requireUnreadable(t, err, "panic: runtime error: makeslice")
		require.NotContains(t, err.Error(), "goroutine", "no panic trace in the error")
	})

	t.Run("output past the cap is refused", func(t *testing.T) {
		r := testXLSReader(func(r *LegacyXLSReader) { r.maxOutput = 100 })
		_, err := r.read(ctx, readStatementFixture(t, "hdfc-statement.xls"))
		requireUnreadable(t, err, "output over 100 bytes")
	})

	t.Run("waiting for a slot does not eat the child's time budget", func(t *testing.T) {
		r := testXLSReader(func(r *LegacyXLSReader) { r.slots, r.timeout = make(chan struct{}, 1), 1500*time.Millisecond })
		r.slots <- struct{}{}
		time.AfterFunc(time.Second, func() { <-r.slots })
		started := time.Now()
		_, err := r.read(ctx, spinningXLS())
		requireUnreadable(t, err, "timed out after 1.5s")
		require.GreaterOrEqual(t, time.Since(started), 2400*time.Millisecond, "the full budget runs after the 1 s wait")
	})

	t.Run("a busy reader answers 429 after the slot wait", func(t *testing.T) {
		r := testXLSReader(func(r *LegacyXLSReader) { r.slots, r.slotWait = make(chan struct{}, 1), 200*time.Millisecond })
		r.slots <- struct{}{}
		_, err := r.read(ctx, readStatementFixture(t, "hdfc-statement.xls"))
		require.True(t, cerrors.Is(err, ierr.ErrTooManyRequests), "%v", err)
	})

	t.Run("a cancelled request kills the child and frees its slot", func(t *testing.T) {
		r := testXLSReader(func(r *LegacyXLSReader) { r.slots, r.timeout = make(chan struct{}, 1), 30*time.Second })
		cancelled, cancel := context.WithCancel(ctx)
		time.AfterFunc(300*time.Millisecond, cancel)
		started := time.Now()
		_, err := r.read(cancelled, spinningXLS())
		require.ErrorIs(t, err, context.Canceled)
		require.Less(t, time.Since(started), 3*time.Second, "not the 30 s budget")
		require.Empty(t, r.slots, "the slot is free again")
	})

	t.Run("without the hook installed nothing is started", func(t *testing.T) {
		xlsChildHook.Store(false)
		defer xlsChildHook.Store(true)
		started := time.Now()
		_, err := NewLegacyXLSReader(nil).read(ctx, readStatementFixture(t, "hdfc-statement.xls"))
		require.True(t, cerrors.Is(err, ierr.ErrSystem), "%v", err)
		require.Less(t, time.Since(started), 100*time.Millisecond, "refused before starting any process")
	})
}

func TestLastLineKeepsOnlyTheEnd(t *testing.T) {
	require.Equal(t, "not a readable xls: bad sector", lastLine([]byte("cpu limit not set: x\n\nnot a readable xls: bad sector\n")))
	require.Equal(t, "panic: runtime error: makeslice: cap out of range",
		lastLine([]byte("panic: runtime error: makeslice: cap out of range\n\ngoroutine 1 [running]:\nmain.main()\n\t/x/y.go:1 +0x2\n")))
	long := make([]byte, 500)
	for i := range long {
		long[i] = 'x'
	}
	require.Len(t, []rune(lastLine(long)), xlsErrorLineMax+1)
}
