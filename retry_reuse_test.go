package ai

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type countedBody struct {
	io.ReadCloser
	closes atomic.Int32
}

func (b *countedBody) Close() error {
	b.closes.Add(1)
	return b.ReadCloser.Close()
}

func TestDrainClosesOnce(t *testing.T) {
	r, w := io.Pipe()
	defer w.Close()
	// Release a stuck reader even if the drain timer is broken.
	watchdog := time.AfterFunc(5*time.Second, func() { w.Close() })
	defer watchdog.Stop()
	for name, rc := range map[string]io.ReadCloser{
		"short":   io.NopCloser(strings.NewReader("busy")),
		"large":   io.NopCloser(strings.NewReader(strings.Repeat("x", 1<<17))),
		"stalled": r,
	} {
		b := &countedBody{ReadCloser: rc}
		drain(b)
		if n := b.closes.Load(); n != 1 {
			t.Errorf("%s body closed %d times, want once", name, n)
		}
	}
}

// A retried request goes out on the connection the refused one came in on:
// the error body is read to its end before the body is closed.
func TestRetryReusesConnection(t *testing.T) {
	var mu sync.Mutex
	conns := map[string]bool{}
	calls := 0
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		if n < 3 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(strings.Repeat("overloaded ", 400)))
			return
		}
		_, _ = w.Write([]byte("ok"))
	}))
	srv.Config.ConnState = func(c net.Conn, state http.ConnState) {
		if state == http.StateNew {
			mu.Lock()
			conns[c.RemoteAddr().String()] = true
			mu.Unlock()
		}
	}
	srv.Start()
	defer srv.Close()

	o := NewOptions("key", WithHTTPClient(&http.Client{Transport: &http.Transport{}}), WithMaxRetries(2))
	resp, err := o.Do(context.Background(), http.MethodPost, srv.URL, []byte("{}"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ReadResponse(resp.Body); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	mu.Lock()
	defer mu.Unlock()
	if calls != 3 || len(conns) != 1 {
		t.Fatalf("%d requests over %d connections, want 3 over 1", calls, len(conns))
	}
}

// A schema with several mistakes names the same one every time.
func TestStrictSchemaErrorIsStable(t *testing.T) {
	schema := []byte(`{"type":"object","additionalProperties":false,
		"required":["a","b","c","d","e","f"],
		"properties":{
			"f":{"type":"object","properties":{"x":{"type":"string"}}},
			"e":{"type":"object","properties":{"x":{"type":"string"}}},
			"d":{"type":"object","properties":{"x":{"type":"string"}}},
			"c":{"type":"object","properties":{"x":{"type":"string"}}},
			"b":{"type":"object","properties":{"x":{"type":"string"}}},
			"a":{"type":"object","properties":{"x":{"type":"string"}}}},
		"$defs":{"z":{"properties":{"q":{}}},"y":{"properties":{"q":{}}}}}`)
	for i := 0; i < 50; i++ {
		err := ValidateStrictSchema(schema)
		if !errors.Is(err, ErrBadStrictSchema) || !strings.Contains(err.Error(), "properties.a:") {
			t.Fatalf("run %d: %v", i, err)
		}
	}
}

// Fields other than data, comments and line endings of either kind leave the
// payload untouched.
func TestSSEEventsFields(t *testing.T) {
	const stream = "\ufeff: comment\r\nevent: delta\r\ndata: one\r\ndata:two\r\ndata\r\ndata:  padded\r\nid: 7\r\n\r\n" +
		"data:\n\nretry: 5\n\ndatax: no\ndata: last"
	var got []string
	for data, err := range SSEEvents(strings.NewReader(stream)) {
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, data)
	}
	want := []string{"one\ntwo\n\n padded", "", "last"}
	if len(got) != len(want) {
		t.Fatalf("events %q, want %q", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("event %d: %q, want %q", i, got[i], want[i])
		}
	}
}

// A refused response whose body never ends does not hold the retry back.
func TestRetryDoesNotWaitForSlowBody(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusServiceUnavailable)
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			return
		}
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	o := NewOptions("key", WithMaxRetries(1), WithTimeout(150*time.Millisecond))
	start := time.Now()
	resp, err := o.DoStream(ctx, http.MethodPost, srv.URL, []byte("{}"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || calls.Load() != 2 {
		t.Fatalf("status %d after %d requests", resp.StatusCode, calls.Load())
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("retry took %v", d)
	}
}
