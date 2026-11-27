package server

import (
	"context"
	"expvar"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"

	// 注册 /debug/pprof 到 DefaultServeMux。
	_ "net/http/pprof"
)

// startedAt 进程级指标；包级注册避免同进程二次 Start 时 duplicate expvar panic。
var startedAt = expvar.NewString("mini_crdb_started_at")

// Server 装配各子系统并管理生命周期。
// M0（当前）：数据目录布局 + debug 端点（/debug/pprof、/debug/vars）+ 占位 SQL listener。
// M1 起：打开 LSM、校验 format-version、HLC clamp、恢复 WAL（见 docs/architecture.md §5.3）。
type Server struct {
	cfg     Config
	httpSrv *http.Server
	httpLn  net.Listener
	sqlLn   net.Listener
}

func New(cfg Config) *Server {
	return &Server{cfg: cfg}
}

// Start 初始化数据目录并启动监听。返回后服务即 ready。
func (s *Server) Start() error {
	for _, dir := range []string{
		filepath.Join(s.cfg.DataDir, "lsm", "wal"),
		filepath.Join(s.cfg.DataDir, "lsm", "sst"),
		filepath.Join(s.cfg.DataDir, "logs"),
	} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("create data dir: %w", err)
		}
	}

	// debug 端点：expvar 默认注册 /debug/vars，net/http/pprof 注册 /debug/pprof/*。
	mux := http.DefaultServeMux
	s.httpSrv = &http.Server{
		Addr:              s.cfg.HTTPAddr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	ln, err := net.Listen("tcp", s.cfg.HTTPAddr)
	if err != nil {
		return fmt.Errorf("listen http: %w", err)
	}
	s.httpLn = ln
	go func() {
		if err := s.httpSrv.Serve(ln); err != nil && err != http.ErrServerClosed {
			slog.Error("http debug endpoint failed", "err", err)
		}
	}()

	// 占位 SQL listener：M2 前仅返回提示。
	sqlLn, err := net.Listen("tcp", s.cfg.ListenAddr)
	if err != nil {
		// 清理已启动的 http listener，避免进程内重试/测试场景泄漏。
		s.httpSrv.Close()
		return fmt.Errorf("listen sql: %w", err)
	}
	s.sqlLn = sqlLn
	go func() {
		for {
			conn, err := sqlLn.Accept()
			if err != nil {
				return // listener 关闭
			}
			io.WriteString(conn, "mini-crdb: SQL interface not implemented yet (M2)\n")
			conn.Close()
		}
	}()

	startedAt.Set(time.Now().Format(time.RFC3339))
	return nil
}

// Stop 优雅停机：停 listener，等待活跃连接（M1 起：等待活跃事务、flush memtable）。
// 幂等：重复调用不再操作已关闭的资源。
func (s *Server) Stop(ctx context.Context) error {
	if s.sqlLn != nil {
		s.sqlLn.Close()
		s.sqlLn = nil
	}
	if s.httpSrv != nil {
		err := s.httpSrv.Shutdown(ctx)
		s.httpSrv = nil
		s.httpLn = nil
		return err
	}
	return nil
}
