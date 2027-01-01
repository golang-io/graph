package durable

import (
	"runtime"
	"testing"
	"time"
)

// TestNormalizeOptions 验证零值配置沿用原有执行参数，领取上限随本机 worker 数缩小。
func TestNormalizeOptions(t *testing.T) {
	workers := max(2, runtime.NumCPU())
	want := Options{
		Workers: workers, LeaseDuration: 30 * time.Second, PollInterval: 100 * time.Millisecond,
		ClaimBatchSize: min(32, workers), ClaimConcurrency: min(4, workers), MaxRelayCount: 8,
		RecoveryBatchSize: 64, RecoveryBatchInterval: 250 * time.Millisecond, RecoveryInterval: 2 * time.Second,
	}
	if got := (Options{}).normalize("mysql"); got != want {
		t.Fatalf("normalize zero options = %+v, want %+v", got, want)
	}
}

// TestRecoveryLimits 短租期不会因满页等待而比正常扫描更慢，批次不能无限放大。
func TestRecoveryLimits(t *testing.T) {
	got := (Options{LeaseDuration: 300 * time.Millisecond, RecoveryBatchSize: 10000}).normalize("mysql")
	if got.RecoveryBatchInterval != 100*time.Millisecond || got.RecoveryBatchSize != 500 {
		t.Fatalf("unexpected recovery limits: %+v", got)
	}
}

// TestNormalizeClaimLimits 验证批次与并发上限逐级生效，SQLite 的默认值不覆盖显式配置。
func TestNormalizeClaimLimits(t *testing.T) {
	for _, tc := range []struct {
		name, dialect             string
		opt                       Options
		batch, concurrency, relay int
	}{
		{"large_pool", "postgres", Options{Workers: 128}, 32, 4, 8},
		{"nine_workers", "mysql", Options{Workers: 9}, 9, 4, 8},
		{"single_worker", "mysql", Options{Workers: 1, ClaimBatchSize: 32, ClaimConcurrency: 8}, 1, 1, 8},
		{"small_batch", "mysql", Options{Workers: 9, ClaimBatchSize: 2, ClaimConcurrency: 4}, 2, 2, 8},
		{"sqlite_default", "sqlite", Options{Workers: 9}, 9, 1, 8},
		{"sqlite_explicit", "sqlite", Options{Workers: 9, ClaimConcurrency: 3, MaxRelayCount: 2}, 9, 3, 2},
		{"negative_values", "mysql", Options{Workers: 64, ClaimBatchSize: -1, ClaimConcurrency: -1, MaxRelayCount: -1}, 32, 4, -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.opt.normalize(tc.dialect)
			if got.ClaimBatchSize != tc.batch || got.ClaimConcurrency != tc.concurrency || got.MaxRelayCount != tc.relay {
				t.Fatalf("normalize = %+v, want batch=%d concurrency=%d relay=%d", got, tc.batch, tc.concurrency, tc.relay)
			}
		})
	}
}
