package main

import (
	"testing"
	"time"
)

// TestMonitorOrdering 覆盖数据库提交成功后，调用方收到回执与节点执行之间的两种顺序。
func TestMonitorOrdering(t *testing.T) {
	m := newMonitor(2)
	for _, id := range []string{"early", "late"} {
		begin := time.Now()
		m.TaskChanged(id)
		if id == "early" {
			m.accepted(id, begin)
		}
		m.executing(id)
		m.TaskChanged(id)
		if id == "late" {
			m.accepted(id, begin)
		}
		select {
		case got := <-m.completed:
			if got != id {
				t.Fatal(got)
			}
		default:
			t.Fatal("missing completion")
		}
		m.forget([]string{id})
	}
	if len(m.pending) != 0 || len(m.completed) != 0 || m.verified.Load() != 2 || m.latency.n != 2 || m.errors.Load() != 0 {
		t.Fatal("unexpected retention or counters")
	}
	m.executing("duplicate")
	m.executing("duplicate")
	if m.duplicates.Load() != 1 || len(m.failed) != 1 {
		t.Fatal("duplicate not reported")
	}
}

// TestPercentiles 验证长稳测试直方图不按任务数扩容，并保留毫秒以下的精度。
func TestPercentiles(t *testing.T) {
	var h histogram
	for i := 1; i <= 100; i++ {
		h.add(time.Duration(i) * time.Millisecond)
	}
	for _, p := range []int64{50, 95, 99} {
		if v := h.percentile(p); v < float64(p) || v > float64(p)*1.011 {
			t.Fatalf("p%d=%f", p, v)
		}
	}
}

// TestDSNGuard 不向数据库发送请求就拒绝缺少显式测试库后缀的连接串。
func TestDSNGuard(t *testing.T) {
	for _, dsn := range []string{"", "user@tcp(localhost:3306)/prod", "user@tcp(localhost:3306)/x_test_backup"} {
		if _, err := parseDSN(dsn); err == nil {
			t.Fatalf("unexpected acceptance: %s", dsn)
		}
	}
	for _, dsn := range []string{"mysql://user@tcp(localhost:3306)/graph_test", "user@unix(/tmp/test.sock)/graph_stress"} {
		if _, err := parseDSN(dsn); err != nil {
			t.Fatal(err)
		}
	}
}
