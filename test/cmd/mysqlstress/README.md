# MySQL 压测兼容入口

本目录只兼容源码树内的 `go -C test run ./cmd/mysqlstress -h`。实现、参数、数据库准备、
安全限制和结果判定统一见 [benchmark](../../../benchmark/README.md)。

正式压测请从仓库根目录运行 `bash benchmark/mysql-stress.sh` 并指定场景。脚本直接执行压测二进制，
便于通过 PID 发送信号；不要将 `go run` 的编译进程当作压测进程。
