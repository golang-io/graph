package example_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	driver "github.com/go-sql-driver/mysql"
	"github.com/golang-io/graph"
	"github.com/golang-io/graph/engine"
	"github.com/golang-io/graph/engine/durable"
	"github.com/golang-io/graph/engine/immediate"
	"github.com/golang-io/graph/service"
	"github.com/golang-io/graph/test"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
)

// demoCase 的输入和已知答案来自 demo_test.go 和原始样例。先断言已知值，再比较整个
// 输出和执行过程，避免两个引擎同时算错却因彼此相等而通过。cut 为空表示路径没有活动节点。
type demoCase struct {
	id, name, input, want string
	cut                   string
}

func demoCases() []demoCase {
	return []demoCase{
		{"demo_all_nodes", "local", `{"name":"Bob","score":85}`, `{"result":"FAIL | 你好，Bob！当前得分 85 | score 未达标"}`, ""},
		{"demo_all_nodes", "offline", `{"name":"Bob","score":40}`, `{"result":"OK | 你好，Bob！当前得分 40 | http=200 | llm=fixture"}`, "fetch"},
		{"demo_child_echo", "echo", `{"name":"Ada"}`, `{"greet":"echo:Ada"}`, ""},
		{"demo_code", "arithmetic", `{"a":3,"b":8,"name":"Ada"}`, `{"total":11,"pass":true,"label":"Ada:11"}`, "calc"},
		{"demo_implicit_fork", "both", `{"name":"Ada"}`, `{"greeting":"同源：Ada","left":"上路:Ada","right":"下路:Ada","summary":"上路:Ada | 下路:Ada"}`, ""},
		{"demo_loop_merge", "low", `{"score":40,"items":["a","b","c"]}`, `{"tag":"lo","acc":"abc"}`, "concat"},
		{"demo_loop_merge", "high", `{"score":80,"items":["x"]}`, `{"tag":"hi","acc":"x"}`, "concat"},
		{"demo_map_reduce", "orders", `{"orders":[{"name":"键盘","price":120,"qty":1},{"name":"苹果","price":3,"qty":4},{"name":"显示器","price":899,"qty":2}],"threshold":100}`, `{"total":1930,"report":"键盘：大单 120 元；苹果：小单 12 元；显示器：大单 1798 元"}`, "calc"},
		{"demo_p1_control", "failure", `{"name":"Ada","force_fail":1}`, "", ""},
		{"demo_p1_control", "child", `{"name":"Ada","force_fail":0}`, `{"result":"ok","sub":{"greet":"echo:Ada"}}`, "ok"},
		{"demo_tour", "low", `{"name":"Ada","score":40,"items":["a","b","c"]}`, `{"tag":"lo","lane":"lo|Ada","opt":"乐观：你好，Ada！得分 40","pess":"审慎：lo","acc":"abc"}`, "mark"},
		{"demo_tour", "high", `{"name":"Bob","score":80,"items":["x"]}`, `{"tag":"hi","acc":"x"}`, "mark"},
		{"demo_wait_wake", "AB", `{}`, `{"Result":"A 已唤醒，B 已唤醒，后续节点已执行"}`, "waitA"},
		{"demo_wait_wake", "BA", `{}`, `{"Result":"A 已唤醒，B 已唤醒，后续节点已执行"}`, "waitB"},
		{"demo_perf_1000", "default", `{}`, `{"nodes":1000,"score":207,"grade":"MID","summary":"perf:MID:s5=26:s10=51:s15=76:s20=101|L10|L21|H32|H43|score=207"}`, "s01_red"},
		{"demo_perf_1000", "high", `{"seed":120,"items":[2,5],"mode":"bench"}`, `{"nodes":1000,"score":291,"grade":"HIGH","map_report":"L20|H51"}`, "s10_ser_06"},
		{"demo_perf_1000", "scalar", `{"seed":1,"items":1,"mode":1}`, `{"nodes":1000,"score":207}`, "s15_ser_06"},
		{"demo_perf_1000", "fullwidth", `{"seed":1,"items":"【1，2，3，4，5，6，7，8，9】","mode":1}`, `{"nodes":1000}`, "s19_ser_06"},
	}
}

func (c demoCase) request(t *testing.T, ticket, mode string) engine.StartRequest {
	t.Helper()
	var input map[string]any
	if err := json.Unmarshal([]byte(c.input), &input); err != nil {
		t.Fatal(err)
	}
	g := mustGraph(t, c.id)
	if c.id == "demo_perf_1000" && len(g.Nodes) != 1000 {
		t.Fatalf("unexpected graph size: %d", len(g.Nodes))
	}
	return engine.StartRequest{GraphID: c.id, GraphVersion: 1, Graph: g, TicketID: ticket, Input: input,
		Policy: engine.TaskPolicy{ExecutionMode: mode}}
}

func (c demoCase) check(t *testing.T, task engine.Task) {
	t.Helper()
	if c.want == "" {
		if task.Status != graph.FAILED || !strings.Contains(task.Error, "forced fail for Ada") {
			t.Fatalf("expected forced failure, got %s: %s", task.Status, task.Error)
		}
		return
	}
	if task.Status != graph.SUCCEEDED || task.Error != "" {
		t.Fatalf("unexpected terminal state %s: %s", task.Status, task.Error)
	}
	var want map[string]json.RawMessage
	if err := json.Unmarshal([]byte(c.want), &want); err != nil {
		t.Fatal(err)
	}
	for k, v := range want {
		got, err := json.Marshal(task.Output[k])
		if err != nil || string(got) != string(v) {
			t.Fatalf("%s: got %s, want %s (%v)", k, got, v, err)
		}
	}
}

// demoDB 每次打开独立连接池。默认在临时 SQLite 上运行；MySQL 只接受显式指定、
// 已预建执行表的专用测试库，绝不调用 ExampleGraph 清空定义库或在运行账号下做迁移。
func demoDB(t *testing.T, path string) *gorm.DB {
	t.Helper()
	var db *gorm.DB
	var err error
	if raw := os.Getenv("GRAPH_EXAMPLE_MYSQL_DSN"); raw != "" {
		cfg, parseErr := driver.ParseDSN(raw)
		if parseErr != nil || !strings.HasSuffix(cfg.DBName, "_test") {
			t.Fatal("GRAPH_EXAMPLE_MYSQL_DSN requires a dedicated *_test database")
		}
		cfg.ParseTime = true
		db, err = gorm.Open(mysql.Open(cfg.FormatDSN()), engine.GormConfig())
	} else {
		db, err = test.Open(path)
	}
	if err != nil {
		t.Fatal(err)
	}
	pool, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pool.Close() })
	return db
}

// demoEngine 构造带调用记录的原始节点注册表，引用子图从同一份嵌入式 JSON 解析。
func demoEngine(t *testing.T, db *gorm.DB, tr *executionTrace, workers int, lease time.Duration) engine.Engine {
	t.Helper()
	child := mustGraph(t, "demo_child_echo")
	child.GraphID, child.GraphVersion = "demo_child_echo", 1
	cfg := engine.EngineConfig{DB: db, Nodes: tr.registry(t), Observer: tr,
		ResolveGraph: func(_ context.Context, id string) (graph.Graph, error) {
			if id != child.GraphID {
				return graph.Graph{}, fmt.Errorf("unexpected graph %q", id)
			}
			return child, nil
		}}
	build := immediate.Build
	if workers > 0 {
		build = durable.With(durable.Options{Workers: workers, LeaseDuration: lease,
			PollInterval: 10 * time.Millisecond, RecoveryInterval: 200 * time.Millisecond})
	}
	e, err := build(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := e.Close(ctx); err != nil {
			t.Error(err)
		}
	})
	return e
}

// wakeDemo 在两个订阅真实写入后按给定顺序唤醒。先确认第一路已到汇合点，
// 才发送第二个事件，避免只验证提前通知、不验证等待中的状态恢复。
func wakeDemo(t *testing.T, ctx context.Context, e engine.Engine, id, order string) {
	t.Helper()
	for i, key := range order {
		for {
			s, err := e.Snapshot(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			external, join := 0, 0
			for _, run := range s.Runs {
				switch run.WaitReason {
				case engine.WaitExternal:
					external++
				case engine.WaitJoin:
					join++
				}
			}
			if external == 2-i && join == i {
				break
			}
			if graph.IsTerminal(s.Task.Status) || ctx.Err() != nil {
				t.Fatalf("before wake %c: %s, %s, %v", key, s.Task.Status, s.Task.Error, ctx.Err())
			}
			time.Sleep(5 * time.Millisecond)
		}
		if _, err := e.Signal(ctx, id, engine.Signal{Kind: engine.SignalWake, WaitKey: "ready:" + string(key), WakeVersion: 1}); err != nil {
			t.Fatal(err)
		}
	}
}

// waitPersisted 不反复加载千节点图。immediate 在终态才插表，durable 则持续更新同一行。
func waitPersisted(t *testing.T, ctx context.Context, db *gorm.DB, id string) {
	t.Helper()
	for {
		var state engine.Task
		if err := db.WithContext(ctx).Select("Status").Where(map[string]any{"TaskID": id}).Limit(1).Find(&state).Error; err != nil {
			t.Fatalf("wait %s: %v", id, err)
		}
		if graph.IsTerminal(state.Status) {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
}

// TestExampleParity 同一个原始 JSON 和输入，先生成串行对照，再逐项核对其他运行方式。
// 大图的多次真实落库成本较高，使用 GRAPH_EXAMPLE_FULL=1 单独启用。
func TestExampleParity(t *testing.T) {
	ids, err := service.ExampleIDs()
	if err != nil {
		t.Fatal(err)
	}
	covered := map[string]bool{}
	for _, c := range demoCases() {
		covered[c.id] = true
		t.Run(c.id+"/"+c.name, func(t *testing.T) {
			if c.id == "demo_perf_1000" && os.Getenv("GRAPH_EXAMPLE_FULL") != "1" {
				t.Skip("set GRAPH_EXAMPLE_FULL=1 for the 1000-node durable matrix")
			}
			path := filepath.Join(t.TempDir(), "examples.db")
			if os.Getenv("GRAPH_EXAMPLE_MYSQL_DSN") == "" {
				test.MustOpen(t, path)
			}
			db := demoDB(t, path)
			var occupied bool
			if err := db.Raw("SELECT EXISTS(SELECT 1 FROM tb_graph_task) OR EXISTS(SELECT 1 FROM tb_graph_run)").Row().Scan(&occupied); err != nil || occupied {
				t.Fatalf("expected empty execution tables: occupied=%t err=%v", occupied, err)
			}
			want := runExample(t, c, path, db, "serial", 1, 0)
			for _, p := range []struct {
				name               string
				instances, workers int
			}{{"parallel", 1, 0}, {"single", 1, 1}, {"pool", 1, 4}, {"cluster", 3, 4}} {
				t.Run(p.name, func(t *testing.T) {
					want.compare(t, runExample(t, c, path, db, p.name, p.instances, p.workers))
				})
			}
			// 订单循环体并发度为 2，两实例各一个 worker 时，两路同时到达必然来自不同实例。
			if c.id == "demo_map_reduce" {
				t.Run("split", func(t *testing.T) {
					want.compare(t, runExample(t, c, path, db, "split", 2, 1))
				})
			}
			if c.cut != "" {
				for _, mode := range []string{"graceful", "crash"} {
					t.Run(mode, func(t *testing.T) {
						want.compare(t, runExample(t, c, path, db, mode, 1, 4))
					})
				}
			}
		})
	}
	for _, id := range ids {
		if !covered[id] {
			t.Errorf("missing example fixture: %s", id)
		}
	}
}
