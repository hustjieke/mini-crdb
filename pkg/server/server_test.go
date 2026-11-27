package server

import (
	"context"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestStartStop(t *testing.T) {
	cfg := DefaultConfig()
	cfg.DataDir = t.TempDir()
	cfg.ListenAddr = "127.0.0.1:0"
	cfg.HTTPAddr = "127.0.0.1:0"

	s := New(cfg)
	if err := s.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}

	// /debug/vars 可达。
	resp, err := http.Get("http://" + s.httpLn.Addr().String() + "/debug/vars")
	if err != nil {
		t.Fatalf("GET /debug/vars: %v", err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/debug/vars status = %d", resp.StatusCode)
	}

	// SQL 端口返回 M2 占位提示。
	conn, err := net.DialTimeout("tcp", s.sqlLn.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatalf("dial sql: %v", err)
	}
	line, err := io.ReadAll(conn)
	conn.Close()
	if err != nil {
		t.Fatalf("read sql placeholder: %v", err)
	}
	if !strings.Contains(string(line), "not implemented yet") {
		t.Fatalf("unexpected sql placeholder: %q", line)
	}

	// Stop 幂等。
	if err := s.Stop(context.Background()); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if err := s.Stop(context.Background()); err != nil {
		t.Fatalf("second Stop should be a no-op: %v", err)
	}
}
