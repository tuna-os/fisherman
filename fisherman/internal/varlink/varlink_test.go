package varlink

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func startServer(t *testing.T, setup func(*Server)) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "vl")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	path := filepath.Join(dir, "s")
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	srv := NewServer(ServiceInfo{Vendor: "v", Product: "p", Version: "1", URL: "u"}, nil)
	setup(srv)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = srv.Serve(ctx, l); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	return path
}

func dial(t *testing.T, path string) *Client {
	t.Helper()
	c, err := Dial(path)
	if err != nil {
		t.Fatal(err)
	}
	c.SetDeadline(time.Now().Add(5 * time.Second))
	t.Cleanup(func() { c.Close() })
	return c
}

func TestCallAndError(t *testing.T) {
	path := startServer(t, func(s *Server) {
		s.Handle("t.Echo", func(_ context.Context, c *Call, w ReplyWriter) error {
			var p map[string]any
			if err := c.Decode(&p); err != nil {
				return err
			}
			return w.Reply(p, false)
		})
		s.Handle("t.Fail", func(context.Context, *Call, ReplyWriter) error {
			return &Error{Name: "t.Nope", Params: map[string]int{"n": 3}}
		})
		s.Handle("t.Silent", func(context.Context, *Call, ReplyWriter) error { return nil })
		s.Handle("t.Boom", func(context.Context, *Call, ReplyWriter) error { return errors.New("secret detail") })
	})
	c := dial(t, path)

	var out map[string]any
	if err := c.Call("t.Echo", map[string]any{"a": 1}, &out); err != nil || out["a"] != float64(1) {
		t.Fatalf("echo: %v %v", out, err)
	}
	var ve *Error
	if err := c.Call("t.Fail", nil, nil); !errors.As(err, &ve) || ve.Name != "t.Nope" {
		t.Fatalf("fail: %v", err)
	}
	if err := c.Call("t.Silent", nil, nil); err != nil {
		t.Fatalf("silent handler must get an empty reply: %v", err)
	}
	err := c.Call("t.Boom", nil, nil)
	if !errors.As(err, &ve) || ve.Name != ErrInternal || strings.Contains(ve.Error(), "secret detail") {
		t.Fatalf("internal errors must not leak detail: %v", err)
	}
	if err := c.Call("t.Missing", nil, nil); !errors.As(err, &ve) || ve.Name != ErrMethodNotFound {
		t.Fatalf("missing: %v", err)
	}
}

func TestWireBytes(t *testing.T) {
	path := startServer(t, func(s *Server) {
		s.Handle("t.Stream", func(_ context.Context, _ *Call, w ReplyWriter) error {
			_ = w.Reply(map[string]int{"n": 1}, true)
			_ = w.Reply(NoParameters, true)
			return w.Reply(map[string]int{"n": 2}, false)
		})
	})
	c := dial(t, path)
	if err := c.SendRaw([]byte(`{"method":"t.Stream","more":true}`)); err != nil {
		t.Fatal(err)
	}
	want := []string{`{"parameters":{"n":1},"continues":true}`, `{"continues":true}`, `{"parameters":{"n":2}}`}
	for _, w := range want {
		got, err := c.ReadFrame()
		if err != nil || string(got) != w {
			t.Fatalf("frame %q, want %q (%v)", got, w, err)
		}
	}
}

func TestStream(t *testing.T) {
	path := startServer(t, func(s *Server) {
		s.Handle("t.Count", func(_ context.Context, _ *Call, w ReplyWriter) error {
			for i := 1; i <= 3; i++ {
				if err := w.Reply(map[string]int{"i": i}, i < 3); err != nil {
					return err
				}
			}
			return nil
		})
	})
	c := dial(t, path)
	st, err := c.CallMore("t.Count", nil)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for {
		var o struct{ I int }
		ok, err := st.Next(&o)
		if err != nil {
			t.Fatal(err)
		}
		if !ok {
			break
		}
		n++
		if o.I != n {
			t.Fatalf("i=%d at %d", o.I, n)
		}
	}
	if n != 3 {
		t.Fatalf("got %d replies", n)
	}
	// the connection is reusable after a stream
	var o map[string]any
	if err := c.Call("org.varlink.service.GetInfo", nil, &o); err != nil || o["vendor"] != "v" {
		t.Fatalf("getinfo: %v %v", o, err)
	}
}

func TestDisconnectCancelsHandler(t *testing.T) {
	cancelled := make(chan struct{})
	started := make(chan struct{})
	path := startServer(t, func(s *Server) {
		s.Handle("t.Hang", func(ctx context.Context, _ *Call, w ReplyWriter) error {
			_ = w.Reply(map[string]int{}, true)
			close(started)
			<-ctx.Done()
			close(cancelled)
			return ctx.Err()
		})
	})
	c := dial(t, path)
	if _, err := c.CallMore("t.Hang", nil); err != nil {
		t.Fatal(err)
	}
	<-started
	c.Close()
	select {
	case <-cancelled:
	case <-time.After(3 * time.Second):
		t.Fatal("handler context was not cancelled after the client left")
	}
}

func TestIntrospection(t *testing.T) {
	path := startServer(t, func(s *Server) { s.AddInterface("t.x", "interface t.x\n") })
	c := dial(t, path)
	var d struct{ Description string }
	if err := c.Call("org.varlink.service.GetInterfaceDescription", map[string]string{"interface": "t.x"}, &d); err != nil || d.Description != "interface t.x\n" {
		t.Fatalf("%v %v", d, err)
	}
	var ve *Error
	err := c.Call("org.varlink.service.GetInterfaceDescription", map[string]string{"interface": "nope"}, nil)
	if !errors.As(err, &ve) || ve.Name != ErrInterfaceNotFound {
		t.Fatalf("%v", err)
	}
}

func TestFrameLimitAndGarbage(t *testing.T) {
	path := startServer(t, func(*Server) {})
	c := dial(t, path)
	// not JSON: the server drops the connection
	if err := c.SendRaw([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ReadFrame(); !errors.Is(err, io.EOF) && err == nil {
		t.Fatalf("want a closed connection, got %v", err)
	}
	// oversized frame: also dropped, and the server survives
	c2 := dial(t, path)
	_, _ = c2.conn.Write([]byte(strings.Repeat("a", maxFrame+10)))
	_, _ = c2.conn.Write([]byte{0})
	c3 := dial(t, path)
	if err := c3.Call("org.varlink.service.GetInfo", nil, nil); err != nil {
		t.Fatalf("server must survive: %v", err)
	}
}

type slowDebugHandler struct{}

func (slowDebugHandler) Enabled(context.Context, slog.Level) bool { return true }
func (slowDebugHandler) Handle(context.Context, slog.Record) error {
	time.Sleep(50 * time.Millisecond)
	return nil
}
func (h slowDebugHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h slowDebugHandler) WithGroup(string) slog.Handler      { return h }

func runLeakTestServer(t *testing.T, logger *slog.Logger, setup func(*Server)) (string, int, func()) {
	t.Helper()
	dir, err := os.MkdirTemp("", "vl")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	path := filepath.Join(dir, "s")
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	base := runtime.NumGoroutine()
	srv := NewServer(ServiceInfo{Vendor: "v", Product: "p", Version: "1", URL: "u"}, logger)
	if setup != nil {
		setup(srv)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = srv.Serve(ctx, l); close(done) }()
	stop := func() { cancel(); <-done }
	t.Cleanup(stop)
	return path, base, stop
}

func assertNoGoroutineLeak(t *testing.T, base int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		if n := runtime.NumGoroutine(); n <= base {
			return
		} else if time.Now().After(deadline) {
			buf := make([]byte, 1<<16)
			t.Fatalf("goroutines: %d, want at most %d\n%s", n, base, buf[:runtime.Stack(buf, true)])
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestPipelineMalformedClosesReader(t *testing.T) {
	path, base, stop := runLeakTestServer(t, slog.New(slowDebugHandler{}), nil)

	// Pipeline >16 frames starting with a malformed call so serveConn returns
	// early while the 16-slot frames buffer is full and the reader reaches EOF.
	payload := []byte(strings.Repeat("not-json\x00", 17))
	c, err := net.DialTimeout("unix", path, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	uc := c.(*net.UnixConn)
	if _, err := uc.Write(payload); err != nil {
		uc.Close()
		t.Fatal(err)
	}
	if err := uc.CloseWrite(); err != nil {
		uc.Close()
		t.Fatal(err)
	}
	// Wait for serveConn to drop the connection before shutting down the server,
	// so server shutdown does not cancel ctx before the reader hits EOF.
	_, _ = io.ReadAll(uc)
	uc.Close()

	stop()
	assertNoGoroutineLeak(t, base)
}

func TestPipelineWriteErrorClosesReader(t *testing.T) {
	started := make(chan struct{})
	handlerDone := make(chan struct{})
	path, base, stop := runLeakTestServer(t, nil, func(s *Server) {
		s.Handle("t.HangThenReply", func(ctx context.Context, _ *Call, w ReplyWriter) error {
			defer close(handlerDone)
			close(started)
			<-ctx.Done()
			// Client has closed the socket, so Reply fails and sets w.err != nil.
			return w.Reply(nil, false)
		})
	})

	c, err := net.DialTimeout("unix", path, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Write([]byte(`{"method":"t.HangThenReply"}` + "\x00")); err != nil {
		c.Close()
		t.Fatal(err)
	}
	<-started
	// Fill all 16 slots of frames and close so the reader reaches EOF while
	// serveConn is blocked in the handler and then exits on w.err != nil.
	if _, err := c.Write([]byte(strings.Repeat("not-json\x00", 16))); err != nil {
		c.Close()
		t.Fatal(err)
	}
	c.Close()

	// Wait for the handler to observe the reader's cancel() and fail Reply
	// before calling stop().
	<-handlerDone
	stop()
	assertNoGoroutineLeak(t, base)
}

// An idle client must not keep Serve running after its context is cancelled,
// and a handler that is still running must be able to send its reply.
func TestServeShutdownWithOpenConnections(t *testing.T) {
	dir, err := os.MkdirTemp("", "vl")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	path := filepath.Join(dir, "s")
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	started, release := make(chan struct{}), make(chan struct{})
	srv := NewServer(ServiceInfo{}, nil)
	srv.Handle("t.Slow", func(_ context.Context, _ *Call, w ReplyWriter) error {
		close(started)
		<-release
		return w.Reply(struct{}{}, false)
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx, l) }()

	idle := dial(t, path)
	// A round trip proves the server has accepted the idle connection.
	if err := idle.Call("org.varlink.service.GetInfo", nil, nil); err != nil {
		t.Fatal(err)
	}
	busy := dial(t, path)
	reply := make(chan error, 1)
	go func() { reply <- busy.Call("t.Slow", nil, nil) }()
	<-started

	cancel()
	select {
	case <-done:
		t.Fatal("Serve returned while a handler was still running")
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	if err := <-reply; err != nil {
		t.Fatalf("running handler could not reply: %v", err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Serve still running 3s after cancel with an idle client")
	}
}
