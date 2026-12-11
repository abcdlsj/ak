package gateway

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// rewriteModel replaces the body's top-level model field, leaving every other
// byte — number precision, string escaping, key order — as it was. A body that
// is not a JSON object, or has no string model, is returned unchanged.
func rewriteModel(body []byte, model string) []byte {
	vs, ve, ok := findTopLevelValue(body, "model")
	if !ok || vs >= len(body) || body[vs] != '"' {
		return body
	}
	quoted, err := json.Marshal(model)
	if err != nil {
		return body
	}
	out := make([]byte, 0, len(body)-(ve-vs)+len(quoted))
	out = append(out, body[:vs]...)
	out = append(out, quoted...)
	out = append(out, body[ve:]...)
	return out
}

// findTopLevelValue returns the byte range of a top-level object key's value.
// It scans without decoding, so nothing else in the document is disturbed.
func findTopLevelValue(body []byte, key string) (int, int, bool) {
	i, n := 0, len(body)
	skipWS := func() {
		for i < n && (body[i] == ' ' || body[i] == '\t' || body[i] == '\n' || body[i] == '\r') {
			i++
		}
	}
	skipWS()
	if i >= n || body[i] != '{' {
		return 0, 0, false
	}
	i++
	for {
		skipWS()
		if i >= n || body[i] == '}' {
			return 0, 0, false
		}
		if body[i] == ',' {
			i++
			continue
		}
		if body[i] != '"' {
			return 0, 0, false
		}
		ke, ok := skipString(body, i)
		if !ok {
			return 0, 0, false
		}
		k := string(body[i:ke])
		i = ke
		skipWS()
		if i >= n || body[i] != ':' {
			return 0, 0, false
		}
		i++
		skipWS()
		vs := i
		ve, ok := skipValue(body, vs)
		if !ok {
			return 0, 0, false
		}
		if k == `"`+key+`"` {
			return vs, ve, true
		}
		i = ve
	}
}

// skipString advances past a JSON string starting at i, returning the index
// just past its closing quote.
func skipString(b []byte, i int) (int, bool) {
	if i >= len(b) || b[i] != '"' {
		return i, false
	}
	i++
	for i < len(b) {
		switch b[i] {
		case '\\':
			i += 2
		case '"':
			return i + 1, true
		default:
			i++
		}
	}
	return i, false
}

// skipValue advances past the JSON value starting at i.
func skipValue(b []byte, i int) (int, bool) {
	if i >= len(b) {
		return i, false
	}
	switch b[i] {
	case '"':
		return skipString(b, i)
	case '{', '[':
		depth := 0
		for i < len(b) {
			switch b[i] {
			case '"':
				ni, ok := skipString(b, i)
				if !ok {
					return i, false
				}
				i = ni
				continue
			case '{', '[':
				depth++
			case '}', ']':
				depth--
				if depth == 0 {
					return i + 1, true
				}
			}
			i++
		}
		return i, false
	default:
		for i < len(b) && b[i] != ',' && b[i] != '}' && b[i] != ']' {
			i++
		}
		return i, true
	}
}

// isEventStream reports whether a response body is server-sent events.
func isEventStream(h http.Header) bool {
	return strings.Contains(strings.ToLower(h.Get("Content-Type")), "text/event-stream")
}

// streamSSE serves an event stream, holding the beginning back until its first
// content so an error that opens the stream fails over instead of reaching the
// agent. Nothing is written before that, so a failure there is retryable.
func streamSSE(w http.ResponseWriter, resp *http.Response) forwardOutcome {
	flusher, _ := w.(http.Flusher)
	timer := time.AfterFunc(streamIdle, func() { resp.Body.Close() })
	defer timer.Stop()

	var head []byte
	scan := 0
	committed := false
	buf := make([]byte, 16<<10)
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			timer.Reset(streamIdle)
			if committed {
				if _, werr := w.Write(buf[:n]); werr != nil {
					return forwardOutcome{handled: true, err: fmt.Errorf("%w: %v", errClientWrite, werr)}
				}
				if flusher != nil {
					flusher.Flush()
				}
			} else {
				head = append(head, buf[:n]...)
				var content, failure bool
				scan, content, failure = scanEvents(head, scan)
				if failure {
					return forwardOutcome{retryable: true,
						err: errors.New("upstream stream failed before its content")}
				}
				if content || len(head) >= streamHead {
					copyHeaders(w.Header(), resp.Header)
					w.Header().Set("Cache-Control", "no-cache")
					// nginx buffers a proxied response unless told not to.
					w.Header().Set("X-Accel-Buffering", "no")
					w.WriteHeader(resp.StatusCode)
					if _, werr := w.Write(head); werr != nil {
						return forwardOutcome{handled: true, err: fmt.Errorf("%w: %v", errClientWrite, werr)}
					}
					if flusher != nil {
						flusher.Flush()
					}
					committed = true
				}
			}
		}
		if rerr != nil {
			if !committed {
				if errors.Is(rerr, io.EOF) && len(head) > 0 {
					// A stream that ended cleanly before any marker we know is
					// still a complete reply; replaying it would bill it twice.
					copyHeaders(w.Header(), resp.Header)
					w.WriteHeader(resp.StatusCode)
					if _, werr := w.Write(head); werr != nil {
						return forwardOutcome{handled: true, err: fmt.Errorf("%w: %v", errClientWrite, werr)}
					}
					return forwardOutcome{handled: true, ok: true, status: resp.StatusCode}
				}
				return forwardOutcome{retryable: true, err: rerr}
			}
			if errors.Is(rerr, io.EOF) {
				return forwardOutcome{handled: true, ok: true, status: resp.StatusCode}
			}
			return forwardOutcome{handled: true, status: resp.StatusCode, err: rerr}
		}
	}
}

// scanEvents walks the complete events in buf from `from`, returning the new
// offset and whether one carried content or was the stream failing.
func scanEvents(buf []byte, from int) (int, bool, bool) {
	for {
		i, sep := eventBoundary(buf[from:])
		if i < 0 {
			return from, false, false
		}
		ev := buf[from : from+i]
		from += i + sep
		content, failure := sseEventKind(ev)
		if failure {
			return from, false, true
		}
		if content {
			return from, true, false
		}
	}
}

// eventBoundary is the index and width of the blank line ending an event.
func eventBoundary(b []byte) (int, int) {
	for i := 0; i+1 < len(b); i++ {
		if b[i] == '\n' && b[i+1] == '\n' {
			return i, 2
		}
		if i+3 < len(b) && b[i] == '\r' && b[i+1] == '\n' && b[i+2] == '\r' && b[i+3] == '\n' {
			return i, 4
		}
	}
	return -1, 0
}

// sseEventKind says whether one server-sent event carries content the reader
// will see, or is the stream reporting a failure.
func sseEventKind(ev []byte) (content, failure bool) {
	var data []byte
	for _, ln := range bytes.Split(ev, []byte("\n")) {
		ln = bytes.TrimRight(ln, "\r")
		if bytes.HasPrefix(ln, []byte("data:")) {
			if len(data) > 0 {
				data = append(data, '\n')
			}
			data = append(data, bytes.TrimSpace(ln[5:])...)
		}
	}
	if len(data) == 0 || bytes.Equal(data, []byte("[DONE]")) {
		return false, false
	}
	var v struct {
		Type   string          `json:"type"`
		Object string          `json:"object"`
		Error  json.RawMessage `json:"error"`
	}
	if json.Unmarshal(data, &v) != nil {
		return hasContentMarker(data), false
	}
	if v.Type == "error" || v.Object == "error" ||
		(len(v.Error) > 0 && !bytes.Equal(v.Error, []byte("null"))) {
		// An error every member would give (a conversation too long) is
		// passed to the agent like content rather than failed over.
		if overflowWords.Match(data) {
			return true, false
		}
		return false, true
	}
	return hasContentMarker(data), false
}

// hasContentMarker spots the first content of any protocol an agent speaks:
// text, reasoning or a tool call.
func hasContentMarker(data []byte) bool {
	for _, m := range [][]byte{
		[]byte(`"delta"`),
		[]byte(`"content_block_start"`),
		[]byte(`"output_item.added"`),
		[]byte(`"response.output_text"`),
		[]byte(`"response.reasoning"`),
		[]byte(`"response.content_part"`),
		[]byte(`"parts"`),
		[]byte(`"tool_calls"`),
		[]byte(`"function_call"`),
	} {
		if bytes.Contains(data, m) {
			return true
		}
	}
	return false
}

// copyIdle streams a body to the client, flushing after each read and cutting
// it when no bytes arrive within streamIdle.
func copyIdle(w http.ResponseWriter, r io.ReadCloser) error {
	flusher, _ := w.(http.Flusher)
	timer := time.AfterFunc(streamIdle, func() { r.Close() })
	defer timer.Stop()
	buf := make([]byte, 16<<10)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			timer.Reset(streamIdle)
			if _, werr := w.Write(buf[:n]); werr != nil {
				return fmt.Errorf("%w: %v", errClientWrite, werr)
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
	}
}
