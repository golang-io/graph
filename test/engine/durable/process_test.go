//go:build unix

package durable_test

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/golang-io/graph"
	"github.com/golang-io/graph/engine"
	"github.com/golang-io/graph/engine/durable"
	"github.com/golang-io/graph/engine/immediate"
	"github.com/golang-io/graph/node"
	"github.com/golang-io/graph/service"
	"github.com/golang-io/graph/test/engine/enginetest"
)

// TestMySQLProcessTakeover 使用已执行完整 engine/durable/mysql.sql 的独占空库及仅有读写权限的账号。
// 两个子进程各占一个首节点，父进程随后加入；分别正常、强制退出子进程，只留下父进程接管。
func TestMySQLProcessTakeover(t *testing.T) {
	r := openMySQLTest(t, "GRAPH_TEST_MYSQL_RUNTIME_DSN")
	opt := durable.Options{Workers: 1, PollInterval: 10 * time.Millisecond,
		LeaseDuration: 2 * time.Second, RecoveryInterval: 100 * time.Millisecond}
	if os.Getenv("GRAPH_TAKEOVER_CHILD") == "1" {
		runOwner(t, r, opt)
		return
	}
	r.requireEmpty()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	var ids []string
	var owners []*exec.Cmd
	t.Cleanup(func() { r.deleteTasks(ids) })
	for range 2 {
		// 复用当前测试二进制，DSN 只从环境继承。读取执行器已进入的通知后才启动下一个实例。
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestMySQLProcessTakeover$")
		// 子进程只使用运行账号，不能借用其他集成测试配置的迁移账号。
		cmd.Env = append(os.Environ(), "GRAPH_TEST_MYSQL_DSN=", "GRAPH_TAKEOVER_CHILD=1")
		cmd.Stderr = os.Stderr
		stdout, err := cmd.StdoutPipe()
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
		line, err := bufio.NewReader(stdout).ReadString('\n')
		id, ok := strings.CutPrefix(strings.TrimSpace(line), "running ")
		if err != nil || !ok || !graph.ValidID(id) {
			t.Fatalf("owner did not start: %q (%v)", line, err)
		}
		ids = append(ids, id)
		owners = append(owners, cmd)
	}
	var calls sync.Map
	var total atomic.Int64
	survivor := r.open(counted(&calls, &total), opt, 0, nil)
	if err := owners[0].Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if err := owners[1].Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := owners[0].Wait(); err != nil {
		t.Fatal(err)
	}
	if err := owners[1].Wait(); err == nil || owners[1].ProcessState.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
		t.Fatalf("expected SIGKILL, got %v", err)
	}
	for i, id := range ids {
		s := waitStatus(t, survivor, id, graph.SUCCEEDED)
		// 正常退出只需接力第二个节点；强制退出需重领首节点一次。同一 Run 每次领取令牌递增。
		if len(s.Runs) != 1 || r.run(s.Runs[0].RunID).LeaseToken != int64(2+i) {
			t.Fatalf("unexpected claims for task %s: %+v", id, s.Runs)
		}
	}
	if total.Load() != 3 {
		t.Fatalf("survivor executions = %d, want 3", total.Load())
	}
}

// runOwner 通过完整 Runtime 启动，验证定义库及两种引擎均无需 DDL。
// 收到 SIGTERM 后先停止领取才放行已开始的业务调用；SIGKILL 则没有任何清理机会。
func runOwner(t *testing.T, r *rig, opt durable.Options) {
	sig, stop := signal.NotifyContext(t.Context(), syscall.SIGTERM)
	defer stop()
	finish := make(chan struct{})
	op := enginetest.FuncNode{NodeSpec: enginetest.OpSpec().Spec(), Exec: func(ctx context.Context, in node.NodeInput) (node.NodeOutput, error) {
		fmt.Println("running", in.Key.TaskID)
		select {
		case <-finish:
			return node.NodeOutput{}, nil
		case <-ctx.Done():
			return node.NodeOutput{}, ctx.Err()
		}
	}}
	rt, err := service.Start(t.Context(), service.Options{
		DB: r.db, Nodes: []node.Node{op}, Builders: []engine.Builder{immediate.Build, durable.With(opt)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Start(t.Context(), engine.StartRequest{Engine: engine.KindDurable, Graph: relayChain(2)}); err != nil {
		t.Fatal(err)
	}
	<-sig.Done()
	eng, err := rt.Engines.Engine(engine.KindDurable)
	if err != nil {
		t.Fatal(err)
	}
	eng.(*durable.Engine).StopScheduling()
	close(finish)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := rt.Close(ctx); err != nil {
		t.Fatal(err)
	}
}
