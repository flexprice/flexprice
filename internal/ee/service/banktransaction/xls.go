package banktransaction

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"runtime"
	"runtime/debug"
	"runtime/metrics"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/flexprice/flexprice/internal/config"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/pbnjay/grate"
	"github.com/pbnjay/grate/commonxl"
	"github.com/pbnjay/grate/xls"
	"github.com/pbnjay/grate/xls/cfb"
)

// A legacy .xls is read by this same binary re-started with xlsChildEnv set, under time, CPU, memory and output caps:
// its reader trusts the file's own sizes and links, so a malformed file may only kill that child.
const (
	xlsChildEnv     = "FLEXPRICE_XLS_CHILD"
	xlsChildFileEnv = "FLEXPRICE_XLS_CHILD_FILE"
	xlsChildHeapEnv = "FLEXPRICE_XLS_CHILD_MAX_HEAP"
	xlsChildCPUEnv  = "FLEXPRICE_XLS_CHILD_MAX_CPU_SECONDS"
	// xlsChildStderrMax is how much of the child's stderr is read; only its last line reaches the error.
	xlsChildStderrMax = 4 << 10
	// xlsErrorLineMax caps the child's last stderr line in an error, which may quote the file.
	xlsErrorLineMax = 160
	// xlsDate1904Days is how many days the 1904 date base is ahead of the 1900 one.
	xlsDate1904Days = 1462
)

// xlsChildHook is set once RunXLSChildIfRequested has run in this process: without it a re-started binary would not
// turn into the reader and would run its whole main (or test suite) again.
var xlsChildHook atomic.Bool

// LegacyXLSReader reads legacy .xls statements in child processes, at most its slot count at once.
type LegacyXLSReader struct {
	slots     chan struct{}
	slotWait  time.Duration
	timeout   time.Duration
	maxHeap   int64
	maxOutput int64
}

// NewLegacyXLSReader sizes the reader from bank_statement config: how many children at once and each one's heap cap.
func NewLegacyXLSReader(cfg *config.Configuration) *LegacyXLSReader {
	concurrent, heapMB := 8, 192
	if cfg != nil && cfg.BankStatement.XLSMaxConcurrent > 0 {
		concurrent = cfg.BankStatement.XLSMaxConcurrent
	}
	if cfg != nil && cfg.BankStatement.XLSMaxHeapMB > 0 {
		heapMB = cfg.BankStatement.XLSMaxHeapMB
	}
	return &LegacyXLSReader{
		slots:     make(chan struct{}, concurrent),
		slotWait:  5 * time.Second,
		timeout:   10 * time.Second,
		maxHeap:   int64(heapMB) << 20,
		maxOutput: 4 * types.MaxBankStatementBytes,
	}
}

// errXLSUnreadable is the 400 for every way reading a legacy .xls can fail; reason is for the logs.
func errXLSUnreadable(reason string) error {
	return ierr.NewErrorf("legacy xls not read: %s", reason).
		WithHint("We couldn't read this .xls file. Save it as .xlsx or .csv and upload that.").
		Mark(ierr.ErrValidation)
}

// read parses a legacy .xls in a child process: its worksheets, dates as ISO dates and numbers in plain notation.
// Waiting for a free slot is bounded on its own; the child's time budget starts once it has a slot. Both end with ctx.
func (r *LegacyXLSReader) read(ctx context.Context, data []byte) ([]types.StatementSheet, error) {
	if r == nil || !xlsChildHook.Load() {
		return nil, ierr.NewError("legacy xls reader not installed").
			WithHint("Legacy .xls files cannot be read on this server; save it as .xlsx or .csv and upload that").
			Mark(ierr.ErrSystem)
	}
	if err := r.acquire(ctx); err != nil {
		return nil, err
	}
	defer func() { <-r.slots }()

	file, err := os.CreateTemp("", "statement-*.xls")
	if err != nil {
		return nil, ierr.WithError(err).WithHint("The .xls file could not be read").Mark(ierr.ErrSystem)
	}
	defer os.Remove(file.Name()) // #nosec G104 -- best-effort cleanup of our own temp file, also after a killed child
	_, writeErr := file.Write(data)
	if closeErr := file.Close(); writeErr != nil || closeErr != nil {
		return nil, ierr.WithError(errors.Join(writeErr, closeErr)).WithHint("The .xls file could not be read").Mark(ierr.ErrSystem)
	}

	childCtx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	cmd := exec.CommandContext(childCtx, r.executable()) // #nosec G204 -- our own binary, no arguments // nosemgrep: go.lang.security.audit.dangerous-exec-command.dangerous-exec-command
	// None of the server's environment (secrets included) reaches the child.
	cmd.Env = []string{
		xlsChildEnv + "=1",
		xlsChildFileEnv + "=" + file.Name(),
		xlsChildHeapEnv + "=" + strconv.FormatInt(r.maxHeap, 10),
		xlsChildCPUEnv + "=" + strconv.Itoa(int(math.Ceil(r.timeout.Seconds()))),
		"GOMAXPROCS=2",
		"GOTRACEBACK=single",
	}
	isolateXLSChild(cmd)
	cmd.WaitDelay = time.Second
	stderr := &cappedBuffer{max: xlsChildStderrMax}
	cmd.Stderr = stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, ierr.WithError(err).WithHint("The .xls file could not be read").Mark(ierr.ErrSystem)
	}
	if err := cmd.Start(); err != nil {
		return nil, ierr.WithError(err).WithHint("The .xls file could not be read").Mark(ierr.ErrSystem)
	}
	output := &countingReader{reader: stdout, max: r.maxOutput}
	sheets, decodeErr := decodeXLSOutput(output)
	if decodeErr != nil {
		cancel()
	}
	_, _ = io.Copy(io.Discard, stdout) // lets the child finish writing when it is not killed
	waitErr := cmd.Wait()

	switch {
	case ctx.Err() != nil:
		return nil, ierr.WithError(ctx.Err()).WithHint("The request ended before the .xls file was read").Mark(ierr.ErrSystem)
	case output.over:
		return nil, errXLSUnreadable(fmt.Sprintf("output over %d bytes", r.maxOutput))
	case errors.Is(decodeErr, errXLSTooLarge):
		return nil, ierr.WithError(decodeErr).
			WithHintf("A statement can have up to %d worksheets, %d rows and %d columns", statementMaxSheets, statementMaxRows, statementMaxColumns).
			Mark(ierr.ErrValidation)
	case errors.Is(childCtx.Err(), context.DeadlineExceeded):
		return nil, errXLSUnreadable(fmt.Sprintf("timed out after %s", r.timeout))
	case waitErr != nil:
		return nil, errXLSUnreadable(fmt.Sprintf("reader exited: %v: %s", waitErr, lastLine(stderr.Bytes())))
	case decodeErr != nil:
		return nil, errXLSUnreadable(fmt.Sprintf("bad output: %v", decodeErr))
	case len(sheets) == 0:
		return nil, errXLSUnreadable("no worksheet")
	}
	return sheets, nil
}

// acquire waits for a free slot, at most slotWait: a busy server answers 429 rather than holding the request.
func (r *LegacyXLSReader) acquire(ctx context.Context) error {
	waitCtx, cancel := context.WithTimeout(ctx, r.slotWait)
	defer cancel()
	select {
	case r.slots <- struct{}{}:
		return nil
	case <-waitCtx.Done():
		if ctx.Err() != nil {
			return ierr.WithError(ctx.Err()).WithHint("The request ended before the .xls file was read").Mark(ierr.ErrSystem)
		}
		return ierr.NewError("too many xls files being read").
			WithHint("Too many .xls statements are being read right now; try again in a moment").
			Mark(ierr.ErrTooManyRequests)
	}
}

// executable is the running binary; on Linux /proc/self/exe, which still works when a deploy replaced the file.
func (r *LegacyXLSReader) executable() string {
	if runtime.GOOS == "linux" {
		return "/proc/self/exe"
	}
	exe, err := os.Executable()
	if err != nil {
		return os.Args[0]
	}
	return exe
}

// RunXLSChildIfRequested turns the process into the .xls reader when started as one, and then never returns. Call it
// first in main and in TestMain; reading .xls statements is refused in a process that never called it.
func RunXLSChildIfRequested() {
	if os.Getenv(xlsChildEnv) != "1" {
		xlsChildHook.Store(true)
		return
	}
	os.Exit(runXLSChild())
}

func runXLSChild() int {
	maxHeap, err := strconv.ParseInt(os.Getenv(xlsChildHeapEnv), 10, 64)
	if err != nil || maxHeap <= 0 {
		reportToParent("missing heap limit")
		return 2
	}
	cpuSeconds, _ := strconv.ParseUint(os.Getenv(xlsChildCPUEnv), 10, 64)
	limitXLSChild(maxHeap, cpuSeconds)
	debug.SetMemoryLimit(maxHeap)
	go watchXLSChildHeap(maxHeap)

	sheets, err := (&statementParser{}).parseXLSFile(os.Getenv(xlsChildFileEnv))
	if err != nil {
		reportToParent(err.Error())
		return 1
	}
	if err := json.NewEncoder(os.Stdout).Encode(xlsChildOutput{Sheets: sheets}); err != nil {
		reportToParent(err.Error())
		return 1
	}
	return 0
}

// xlsChildOutput is what the child writes on stdout.
type xlsChildOutput struct {
	Sheets []types.StatementSheet `json:"sheets"`
}

// watchXLSChildHeap ends the child once its live heap passes maxHeap: the memory cap on every platform.
func watchXLSChildHeap(maxHeap int64) {
	sample := []metrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}}
	for range time.Tick(10 * time.Millisecond) {
		metrics.Read(sample)
		if sample[0].Value.Kind() == metrics.KindUint64 && sample[0].Value.Uint64() > uint64(maxHeap) {
			reportToParent(fmt.Sprintf("heap over %d bytes", maxHeap))
			os.Exit(3)
		}
	}
}

// parseXLSFile reads a BIFF .xls's worksheets, up to statementMaxSheets; it runs only in the child.
func (p *statementParser) parseXLSFile(path string) ([]types.StatementSheet, error) {
	book, err := xls.Open(path)
	if err != nil {
		return nil, fmt.Errorf("not a readable xls: %w", err)
	}
	defer book.Close() // #nosec G104 -- read-only workbook
	// The library reads the workbook's date base but dates every cell from 1900; a 1904 workbook is shifted here.
	shift := 0
	if p.xlsDate1904(path) {
		shift = xlsDate1904Days
	}
	names, err := book.List()
	if err != nil || len(names) == 0 {
		return nil, errors.New("xls has no worksheet")
	}
	var sheets []types.StatementSheet
	for _, name := range names[:min(len(names), statementMaxSheets)] {
		records, err := p.readXLSSheet(book, name, shift)
		if err != nil {
			return nil, err
		}
		sheets = append(sheets, types.StatementSheet{Name: name, Records: records})
	}
	return sheets, nil
}

func (p *statementParser) readXLSSheet(book grate.Source, name string, shiftDays int) ([][]string, error) {
	collection, err := book.Get(name)
	if err != nil {
		return nil, fmt.Errorf("worksheet %q: %w", name, err)
	}
	sheet, ok := collection.(*commonxl.Sheet)
	if !ok {
		return nil, fmt.Errorf("worksheet %q: unexpected type", name)
	}
	if sheet.NumRows > statementMaxRows || sheet.NumCols > statementMaxColumns {
		return nil, fmt.Errorf("worksheet is %d rows by %d columns", sheet.NumRows, sheet.NumCols)
	}
	var records [][]string
	for sheet.Next() {
		if len(records) >= statementMaxRows {
			return nil, fmt.Errorf("worksheet has more than %d rows", statementMaxRows)
		}
		cells := sheet.Raw()
		if len(cells) > statementMaxColumns {
			return nil, fmt.Errorf("row has %d columns", len(cells))
		}
		record := make([]string, len(cells))
		for i, cell := range cells {
			record[i] = p.xlsCellText(cell, shiftDays)
		}
		records = append(records, record)
	}
	return records, sheet.Err()
}

func (p *statementParser) xlsCellText(cell commonxl.Cell, shiftDays int) string {
	switch value := cell.Value().(type) {
	case nil:
		return ""
	case time.Time:
		return value.AddDate(0, 0, shiftDays).Format("2006-01-02")
	case float64:
		return p.normalizeNumber(strconv.FormatFloat(value, 'f', -1, 64))
	case int64:
		return strconv.FormatInt(value, 10)
	case string:
		return value
	default:
		return fmt.Sprint(value)
	}
}

// xlsDate1904 reports a workbook whose DATEMODE record says its dates count from 1904 (old Mac Excel files).
func (p *statementParser) xlsDate1904(path string) bool {
	doc, err := cfb.Open(path)
	if err != nil {
		return false
	}
	stream, err := doc.Open("Workbook")
	if err != nil {
		return false
	}
	raw, err := io.ReadAll(io.LimitReader(stream, types.MaxBankStatementBytes))
	if err != nil {
		return false
	}
	// Records of the workbook globals, up to their EOF: type, length, data.
	for pos := 0; pos+4 <= len(raw); {
		kind, size := binary.LittleEndian.Uint16(raw[pos:]), int(binary.LittleEndian.Uint16(raw[pos+2:]))
		data := raw[pos+4 : min(len(raw), pos+4+size)]
		switch {
		case kind == 0x0022 && len(data) >= 2:
			return binary.LittleEndian.Uint16(data) == 1
		case kind == 0x000A:
			return false
		}
		pos += 4 + size
	}
	return false
}

// errXLSTooLarge is a child's output past the statement caps.
var errXLSTooLarge = errors.New("worksheets past the statement caps")

// decodeXLSOutput reads the child's {"sheets":[{"name":…,"records":[[…],…]},…]} as it streams, stopping at the
// first worksheet, row or column past the caps instead of holding the whole output first.
func decodeXLSOutput(reader io.Reader) ([]types.StatementSheet, error) {
	dec := json.NewDecoder(reader)
	if err := expectDelim(dec, '{'); err != nil {
		return nil, err
	}
	var sheets []types.StatementSheet
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return nil, err
		}
		if key != "sheets" {
			var skip json.RawMessage
			if err := dec.Decode(&skip); err != nil {
				return nil, err
			}
			continue
		}
		if err := expectDelim(dec, '['); err != nil {
			return nil, err
		}
		for dec.More() {
			if len(sheets) == statementMaxSheets {
				return nil, fmt.Errorf("%w: more than %d worksheets", errXLSTooLarge, statementMaxSheets)
			}
			sheet, err := decodeXLSSheet(dec)
			if err != nil {
				return nil, err
			}
			sheets = append(sheets, sheet)
		}
		if err := expectDelim(dec, ']'); err != nil {
			return nil, err
		}
	}
	return sheets, expectDelim(dec, '}')
}

func decodeXLSSheet(dec *json.Decoder) (types.StatementSheet, error) {
	var sheet types.StatementSheet
	if err := expectDelim(dec, '{'); err != nil {
		return sheet, err
	}
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return sheet, err
		}
		switch key {
		case "name":
			if err := dec.Decode(&sheet.Name); err != nil {
				return sheet, err
			}
		case "records":
			if err := expectDelim(dec, '['); err != nil {
				return sheet, err
			}
			for dec.More() {
				if len(sheet.Records) == statementMaxRows {
					return sheet, fmt.Errorf("%w: more than %d rows", errXLSTooLarge, statementMaxRows)
				}
				var record []string
				if err := dec.Decode(&record); err != nil {
					return sheet, err
				}
				if len(record) > statementMaxColumns {
					return sheet, fmt.Errorf("%w: a row has %d columns", errXLSTooLarge, len(record))
				}
				sheet.Records = append(sheet.Records, record)
			}
			if err := expectDelim(dec, ']'); err != nil {
				return sheet, err
			}
		default:
			var skip json.RawMessage
			if err := dec.Decode(&skip); err != nil {
				return sheet, err
			}
		}
	}
	return sheet, expectDelim(dec, '}')
}

func expectDelim(dec *json.Decoder, want json.Delim) error {
	token, err := dec.Token()
	if err != nil {
		return err
	}
	if token != want {
		return fmt.Errorf("expected %q, got %v", want, token)
	}
	return nil
}

// countingReader stops reading past max bytes and remembers that it did.
type countingReader struct {
	reader io.Reader
	max    int64
	read   int64
	over   bool
}

func (c *countingReader) Read(buf []byte) (int, error) {
	if c.read >= c.max {
		c.over = true
		return 0, errors.New("output too large")
	}
	n, err := c.reader.Read(buf[:min(int64(len(buf)), c.max-c.read)])
	c.read += int64(n)
	return n, err
}

// lastLine is the one line of the child's stderr worth logging, cut short: a crash's panic or fatal error line, else
// the last line. A whole trace, or a line quoting the file, must not reach the logs.
func lastLine(stderr []byte) string {
	lines := strings.Split(strings.TrimSpace(string(stderr)), "\n")
	line := strings.TrimSpace(lines[len(lines)-1])
	for _, l := range lines {
		if strings.HasPrefix(l, "panic: ") || strings.HasPrefix(l, "fatal error: ") {
			line = strings.TrimSpace(l)
			break
		}
	}
	if len(line) > xlsErrorLineMax {
		line = line[:xlsErrorLineMax] + "…"
	}
	return line
}

// reportToParent writes one line to the child's stderr, which the parent reads for the error.
func reportToParent(line string) {
	_, _ = os.Stderr.WriteString(line + "\n")
}

// cappedBuffer keeps the last max bytes written to it, so the child's final line survives a long trace.
type cappedBuffer struct {
	bytes.Buffer
	max int
}

func (b *cappedBuffer) Write(data []byte) (int, error) {
	b.Buffer.Write(data)
	if over := b.Len() - b.max; over > 0 {
		b.Buffer.Next(over)
	}
	return len(data), nil
}
