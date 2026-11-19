package server

import "time"

// Config 对应 docs/architecture.md §5.2 的配置项。
type Config struct {
	DataDir               string
	ListenAddr            string
	HTTPAddr              string
	MemtableSize          int64
	L0CompactionThreshold int
	CompactCheckInterval  time.Duration
	GCTTL                 time.Duration
	LockWaitTimeout       time.Duration
	StrictClock           bool
	VecMemLimit           int64
	LogLevel              string
}

// DefaultConfig 返回架构文档 §5.2 的默认值。
func DefaultConfig() Config {
	return Config{
		DataDir:               "./mini-crdb-data",
		ListenAddr:            "127.0.0.1:26257",
		HTTPAddr:              "127.0.0.1:8080",
		MemtableSize:          4 << 20,
		L0CompactionThreshold: 4,
		CompactCheckInterval:  10 * time.Minute,
		GCTTL:                 4 * time.Hour,
		LockWaitTimeout:       30 * time.Second,
		StrictClock:           false,
		VecMemLimit:           256 << 20,
		LogLevel:              "info",
	}
}
