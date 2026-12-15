package hooks

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

type eventDefaultsHook struct{}

func newUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}

func isMissing(raw json.RawMessage, ok bool) bool {
	if !ok {
		return true
	}
	s := strings.TrimSpace(string(raw))
	return s == "null" || s == `""`
}

func fillEvent(raw json.RawMessage) (json.RawMessage, bool) {
	var ev map[string]json.RawMessage
	if json.Unmarshal(raw, &ev) != nil || ev == nil {
		return raw, false
	}
	changed := false
	if id, ok := ev["event_id"]; isMissing(id, ok) {
		b, _ := json.Marshal(newUUID())
		ev["event_id"] = b
		changed = true
	}
	if ts, ok := ev["timestamp"]; isMissing(ts, ok) {
		b, _ := json.Marshal(time.Now().UTC().Format("2006-01-02T15:04:05.000Z"))
		ev["timestamp"] = b
		changed = true
	}
	if !changed {
		return raw, false
	}
	out, err := json.Marshal(ev)
	if err != nil {
		return raw, false
	}
	return out, true
}

func fillBody(path string, body []byte) ([]byte, bool) {
	if !strings.HasSuffix(path, "/events/bulk") {
		return fillEvent(body)
	}
	var top map[string]json.RawMessage
	if json.Unmarshal(body, &top) != nil || top == nil {
		return body, false
	}
	var items []json.RawMessage
	if json.Unmarshal(top["events"], &items) != nil {
		return body, false
	}
	changed := false
	for i, item := range items {
		if out, ok := fillEvent(item); ok {
			items[i], changed = out, true
		}
	}
	if !changed {
		return body, false
	}
	top["events"], _ = json.Marshal(items)
	out, err := json.Marshal(top)
	if err != nil {
		return body, false
	}
	return out, true
}

func (eventDefaultsHook) BeforeRequest(_ BeforeRequestContext, req *http.Request) (*http.Request, error) {
	path := strings.TrimRight(req.URL.Path, "/")
	if req.Method != http.MethodPost || !(strings.HasSuffix(path, "/events") || strings.HasSuffix(path, "/events/bulk")) {
		return req, nil
	}
	if req.GetBody == nil {
		return req, nil
	}
	rc, err := req.GetBody()
	if err != nil {
		return req, nil
	}
	body, err := io.ReadAll(rc)
	rc.Close()
	if err != nil {
		return req, nil
	}
	out, changed := fillBody(path, body)
	if !changed {
		return req, nil
	}
	next := req.Clone(req.Context())
	next.Body = io.NopCloser(bytes.NewReader(out))
	next.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(out)), nil
	}
	next.ContentLength = int64(len(out))
	next.Header.Del("Content-Length")
	return next, nil
}
