// Package obs 是可观测性的三件套：日志、追踪、指标。
//
// 为什么合在一起：三者共享同一条约束——都要在最外层装配一次，并且要在每条
// 处理路径上拿到同一个 context。分成三个包时，接入层要 import 三次、装配三次，
// 最容易出的偏差是「日志接了 trace_id，指标却没接」。
//
// 职责仍然按文件分开：
//   - logging.go  slog 装配、上下文注入、标准库日志桥接
//   - trace.go    W3C traceparent 解析、span 生命周期
//   - metrics.go  指标注册表与 Prometheus 文本导出
package obs
