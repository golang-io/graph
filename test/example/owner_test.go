package example_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/golang-io/graph"
	"github.com/golang-io/graph/engine/durable"
	"github.com/golang-io/graph/node"
	"gorm.io/gorm"
)

// ownerRequest 只传样例名和本轮身份，子进程独立读取原始 JSON，数据库账号只从环境获取。
type ownerRequest struct {
	Path, Ticket, GraphID, Name, Mode string
}

// pausedOwner 在故障点发回已完成的节点轨迹。SIGKILL 之后不依赖退出回调或进程内存。
type pausedOwner struct {
	ID    string
	Cut   invocation
	Calls []invocation
}

type demoOwner struct {
	cmd   *exec.Cmd
	ready pausedOwner
}

// startOwner 用当前测试二进制启动单 worker，直到确定目标 Run 已取得租约。
func startOwner(t *testing.T, ctx context.Context, path, ticket string, c demoCase, mode string) *demoOwner {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("process takeover requires Unix signals")
	}
	raw, err := json.Marshal(ownerRequest{path, ticket, c.id, c.name, mode})
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestExampleOwner$")
	cmd.Env = append(os.Environ(), "GRAPH_EXAMPLE_OWNER=1", "GRAPH_TEST_MYSQL_DSN=", "GRAPH_TEST_MYSQL_RUNTIME_DSN=")
	cmd.Stdin, cmd.Stderr = bytes.NewReader(raw), os.Stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})
	owner := &demoOwner{cmd: cmd}
	if err := json.NewDecoder(out).Decode(&owner.ready); err != nil {
		t.Fatalf("waiting for %s/%s in child: %v", c.id, c.cut, err)
	}
	if owner.ready.ID == "" || owner.ready.Cut.Node != c.cut {
		t.Fatalf("unexpected interruption: %+v", owner.ready.Cut)
	}
	return owner
}

// checkLease 在新进程首次加载接管的 Run 时核对令牌和失联次数。推进到下一节点后 LostCount
// 会清零，只看最终状态无法区分正常交接和正常交接失败后等待租约过期的情况。
func (o *demoOwner) checkLease(t *testing.T, db *gorm.DB, mode string, tr *executionTrace) {
	t.Helper()
	key := o.ready.Cut.Key
	var prev durable.DurableRun
	if err := db.Where(map[string]any{"RunID": key.RunID, "TaskID": key.TaskID}).Take(&prev).Error; err != nil {
		t.Fatal(err)
	}
	if prev.Status != graph.RUNNING || prev.Result != nil || prev.LostCount != 0 || prev.Seq != key.Seq || prev.Attempt != key.Attempt {
		t.Fatalf("invalid handover state for %s: %s lost=%d", key.RunID, prev.Status, prev.LostCount)
	}
	wantLost := 0
	if mode == "crash" {
		wantLost = 1
	}
	var first sync.Once
	if err := db.Callback().Query().After("gorm:query").Register("example:check_takeover", func(tx *gorm.DB) {
		if r, ok := tx.Statement.Dest.(*durable.DurableRun); ok && r.RunID == key.RunID && tx.Error == nil {
			first.Do(func() {
				if r.LostCount != wantLost || r.LeaseToken != prev.LeaseToken+1 {
					tr.EngineError(fmt.Errorf("%s: lost=%d token=%d, want %d/%d", mode, r.LostCount, r.LeaseToken, wantLost, prev.LeaseToken+1))
				}
			})
		}
	}); err != nil {
		t.Fatal(err)
	}
}

// exit 必须分清正常退出与真实 SIGKILL，不能把普通测试失败当作成功注入故障。
func (o *demoOwner) exit(t *testing.T, mode string) ([]invocation, invocation) {
	t.Helper()
	if mode == "graceful" {
		if err := o.cmd.Process.Signal(syscall.SIGTERM); err != nil {
			t.Fatal(err)
		}
		if err := o.cmd.Wait(); err != nil {
			t.Fatal(err)
		}
		return o.ready.Calls, o.ready.Cut
	}
	if err := o.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	err := o.cmd.Wait()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
		t.Fatalf("expected SIGKILL: %v", err)
	}
	// 仅剔除唯一已计算、尚未保存的调用，接管方必须逐字段重现该次输入输出。
	n := len(o.ready.Calls)
	if n == 0 || o.ready.Calls[n-1] != o.ready.Cut {
		t.Fatal("missing interrupted call")
	}
	return o.ready.Calls[:n-1], o.ready.Cut
}

// TestExampleOwner 是受父测试控制的进程入口。正常交接停在加载 Run 后、调用执行器前；
// 强制退出停在真实 Execute 已返回、引擎尚未保存 Result 的时刻。
func TestExampleOwner(t *testing.T) {
	if os.Getenv("GRAPH_EXAMPLE_OWNER") != "1" {
		t.Skip("subprocess only")
	}
	var req ownerRequest
	if err := json.NewDecoder(os.Stdin).Decode(&req); err != nil {
		t.Fatal(err)
	}
	var c demoCase
	for _, candidate := range demoCases() {
		if candidate.id == req.GraphID && candidate.name == req.Name {
			c = candidate
		}
	}
	if c.cut == "" || req.Ticket == "" || (req.Mode != "crash" && req.Mode != "graceful") {
		t.Fatal("invalid takeover fixture")
	}
	sig, stop := signal.NotifyContext(t.Context(), syscall.SIGTERM)
	defer stop()
	db := demoDB(t, req.Path)
	tr := new(executionTrace)
	entered := make(chan invocation, 1)
	release := make(chan struct{})
	block := func(call invocation) {
		if call.Node == c.cut {
			entered <- call
			<-release
		}
	}
	if req.Mode == "crash" {
		tr.after = block
	} else if err := db.Callback().Query().After("gorm:query").Register("example:hold_loaded_run", func(tx *gorm.DB) {
		if r, ok := tx.Statement.Dest.(*durable.DurableRun); ok && tx.Error == nil && r.Status == graph.RUNNING {
			block(invocation{Node: r.NodeID, Key: node.RunKey{TaskID: r.TaskID, RunID: r.RunID, Seq: r.Seq, Attempt: r.Attempt}})
		}
	}); err != nil {
		t.Fatal(err)
	}
	e := demoEngine(t, db, tr, 1, 2*time.Second)
	resume := sync.OnceFunc(func() { close(release) })
	defer resume()
	rec, err := e.Start(t.Context(), c.request(t, req.Ticket, graph.ExecParallel))
	if err != nil {
		t.Fatal(err)
	}
	select {
	case cut := <-entered:
		if err := json.NewEncoder(os.Stdout).Encode(pausedOwner{rec.TaskID, cut, tr.snapshot(t)}); err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Minute):
		t.Fatal("target activity not reached")
	}
	<-sig.Done()
	e.(*durable.Engine).StopScheduling()
	resume()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := e.Close(ctx); err != nil {
		t.Fatal(err)
	}
}
