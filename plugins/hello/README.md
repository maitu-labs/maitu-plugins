# hello 示例插件

返回固定的假数据，用来联调插件仓库的 SDK、CI、签名发布，以及主程序的安装、升级、回滚。不访问任何外部网络，也不需要任何 Key。

- 类型：`metric_source`（协议 v1 兼容，不声明 `protocolVersion`，任何版本的主程序都能装）。
- 指标：`hello.demo`，工作日取值 `100 + 当月日期 + offset`，周末没有数据。
- 配置：`offset`（整数，可选）。
- 额外实现了 `health.check`（协议 v2 的通用方法），宿主按 v1 挂载时不会调用它，冒烟测试会调用。

```sh
go run ./tools/pluginpack -plugin hello -targets linux/amd64 -out dist
go run ./tools/smoke -zip dist/hello_0.1.0_linux_amd64.zip -call metric.fetch -params '{"metric":"hello.demo","from":"2026-12-01","to":"2026-12-05"}'
```
