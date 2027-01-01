// Command mysqlstress 保留源码树内的旧 go run 入口。测试逻辑及数据库保护只在 benchmark 模块维护。
package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
)

// main 从当前源码位置找到同仓库的独立模块，原样转发原有命令行参数和标准流。
func main() {
	_, file, _, ok := runtime.Caller(0)
	if !ok || !filepath.IsAbs(file) {
		fmt.Fprintln(os.Stderr, "请从仓库根目录执行 go -C benchmark run .")
		os.Exit(1)
	}
	dir := filepath.Join(filepath.Dir(file), "../../../benchmark")
	cmd := exec.Command("go", append([]string{"-C", dir, "run", "."}, os.Args[1:]...)...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
