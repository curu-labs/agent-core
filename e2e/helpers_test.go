package e2e

import (
	"bytes"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"testing"
)

// chanListener feeds both OS pipe connections (from child `vcoder-runner`) and `net.Pipe()`
// client connections into standard `http.Server` + `gorilla/websocket` without requiring TCP ports.
type chanListener struct {
	conns  chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func newChanListener() *chanListener {
	return &chanListener{
		conns:  make(chan net.Conn, 16),
		closed: make(chan struct{}),
	}
}

func (l *chanListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *chanListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *chanListener) Addr() net.Addr {
	return &net.UnixAddr{Name: "inproc", Net: "unix"}
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

// bridgeSubprocessStdio bridges a child process's stdout/stdin pipes onto a `net.Pipe()`
// so `http.Server` + `gorilla/websocket` perform a genuine RFC 6455 WebSocket upgrade over
// stdio pipes, and `net/http`'s `Hijack()` deadline cancellation (`SetReadDeadline`) works natively.
func bridgeSubprocessStdio(r io.ReadCloser, w io.WriteCloser) net.Conn {
	srvConn, proxyConn := net.Pipe()
	go func() {
		_, _ = io.Copy(proxyConn, r)
		_ = proxyConn.Close()
	}()
	go func() {
		_, _ = io.Copy(w, proxyConn)
		_ = w.Close()
	}()
	return srvConn
}

// requireRunnerBin returns the path of a `vcoder-runner` binary supplied via
// VCODER_RUNNER_BIN. In this repository the runner is built from crates/
// (`cargo build -p vcoder-runner --manifest-path crates/Cargo.toml`) and CI always
// sets the variable, so the Go brain and Rust executor are tested at the same commit.
// Locally the tests are skipped when the variable is unset.
func requireRunnerBin(t *testing.T) string {
	t.Helper()
	bin := strings.TrimSpace(os.Getenv("VCODER_RUNNER_BIN"))
	if bin == "" {
		t.Skip("VCODER_RUNNER_BIN not set; skipping real vcoder-runner E2E test")
	}
	st, err := os.Stat(bin)
	if err != nil {
		t.Fatalf("VCODER_RUNNER_BIN=%q is not accessible: %v", bin, err)
	}
	if st.IsDir() {
		t.Fatalf("VCODER_RUNNER_BIN=%q is a directory, expected an executable", bin)
	}
	return bin
}
