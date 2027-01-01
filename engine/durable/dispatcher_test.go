package durable

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/golang-io/graph"
	"github.com/golang-io/graph/engine"
)

// TestDispatcherNextWait 直接检查各轮等待策略，不依赖实际调度速度或随机抖动的具体取值。
func TestDispatcherNextWait(t *testing.T) {
	const poll = 100 * time.Millisecond
	e := &Engine{opt: Options{PollInterval: poll}, kick: make(chan struct{}, 1)}
	d := dispatcher{e: e}
	outage := errors.New("database unavailable")
	// 先留下一个未消费的通知，验证只有空队列能被它提前唤醒。
	e.kickDispatcher()
	for _, tc := range []struct {
		name      string
		claimed   int
		contested bool
		err       error
		min, max  time.Duration
		wake      bool
	}{
		{"empty", 0, false, nil, poll, poll, true},
		{"backlog", 1, false, nil, 0, 0, false},
		{"first conflict", 0, true, nil, 0, 0, false},
		{"second conflict", 0, true, nil, time.Millisecond, 2 * time.Millisecond, false},
		{"partial failure", 1, false, outage, poll, 2 * poll, false},
		{"continued outage", 0, false, outage, 2 * poll, 4 * poll, false},
		{"conflict after outage", 0, true, nil, 0, 0, false},
		{"new outage", 0, false, outage, poll, 2 * poll, false},
		{"recovered", 0, false, nil, poll, poll, true},
	} {
		delay, kick := d.nextWait(tc.claimed, tc.contested, tc.err)
		if delay < tc.min || delay > tc.max || (kick != nil) != tc.wake {
			t.Fatalf("%s: delay=%v wake=%t, want [%v,%v] wake=%t", tc.name, delay, kick != nil, tc.min, tc.max, tc.wake)
		}
	}
	// 长时间竞争时延迟必须有上限，也不能一直立即重试；重新取得租约后恢复连续领取。
	for i := range 100 {
		delay, kick := d.nextWait(0, true, nil)
		if kick != nil || delay > 64*time.Millisecond || (i > 0 && delay < time.Millisecond) {
			t.Fatalf("conflict %d: delay=%v wake=%t", i+1, delay, kick != nil)
		}
	}
	// 短轮询达到退避上限后仍应在区间内抖动，而不是统一截断到 5ms。
	e.opt.PollInterval = 5 * time.Millisecond
	if delay, _ := d.nextWait(0, true, nil); delay < e.opt.PollInterval/2 || delay >= e.opt.PollInterval {
		t.Fatalf("conflict delay=%v, want [2.5ms,5ms)", delay)
	}
	if delay, _ := d.nextWait(1, false, nil); delay != 0 || d.conflicts != 0 || d.failures != 0 {
		t.Fatalf("successful claim: delay=%v conflicts=%d failures=%d", delay, d.conflicts, d.failures)
	}
}

// TestNotifyDueRuns 固定提交后的时钟，区分未到期重试、到期边界与不可领取的状态。
func TestNotifyDueRuns(t *testing.T) {
	now := time.UnixMilli(1000)
	e := &Engine{
		cfg: engine.EngineConfig{Clock: func() time.Time { return now }},
		opt: Options{Workers: 128},
		// 特意留出多个位置，验证单次提交只发送一次，而非依赖通道已满阻止广播。
		kick: make(chan struct{}, 8),
	}
	b := &batch{runs: []DurableRun{
		{Run: engine.Run{Status: graph.PENDING, AvailableAt: 1001}},
		{Run: engine.Run{Status: graph.WAITING, AvailableAt: 999}},
	}}
	e.notify(b)
	if n := len(e.kick); n != 0 {
		t.Fatalf("notifications before retry is due = %d, want 0", n)
	}
	now = now.Add(time.Millisecond)
	e.notify(b)
	if n := len(e.kick); n != 1 {
		t.Fatalf("notifications at retry deadline = %d, want 1", n)
	}
}

// TestNotifyCoalesces 验证没有消费者时并发提交通知不会阻塞，且消费后可以再次唤醒。
func TestNotifyCoalesces(t *testing.T) {
	e := &Engine{opt: Options{Workers: 128}, kick: make(chan struct{}, 1)}
	b := &batch{runs: []DurableRun{{Run: engine.Run{Status: graph.PENDING}}}}
	var wg sync.WaitGroup
	for range 128 {
		wg.Go(func() { e.notify(b) })
	}
	wg.Wait()
	if len(e.kick) != 1 {
		t.Fatal("concurrent commits did not leave one pending notification")
	}
	<-e.kick
	e.notify(b)
	if len(e.kick) != 1 {
		t.Fatal("next commit did not notify after consumption")
	}
}
