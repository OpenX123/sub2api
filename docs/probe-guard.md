# Anthropic 探测请求防护

单用户 Haiku 定时探测使用独立的[周期探测缓存](periodic-probe.md)。下文的 Go 客户端规则与它分别配置。

通过服务进程的环境变量 `SUB2API_PROBE_GUARD` 配置，未配置时关闭。修改后需要重启应用。以下为单实例 Docker Compose 示例，用户和 Key 均为示例数字 ID，不要填写密钥内容。

```yaml
environment:
  SUB2API_PROBE_GUARD: >-
    {"mode":"observe","targets":[{"user":123,"key":456}],"templates":["ping","Reply with OK"],"per_key":1,"per_user":2,"global":3,"rpm":6,"wait_ms":500,"cache_seconds":30}
```

1. 首先使用 `observe`。查看 `gateway.probe_observe` 日志。相同文本的 shape 在同一个进程内稳定，重启会变化。template_index 为模板列表从零开始的下标，-1 表示未匹配。观察不改变转发、计费或并发。使用运营方已确认的专用探测模板，避免将普通问候加入列表。
2. 确定目标和模板后切换为 `enforce`。只有命中指定用户和 Key 组合、Go 标准 HTTP 客户端标识、单条纯文本用户消息及完整模板的请求才会被管理。文本去除两端空白，区分大小写。上限为 96 字节，整个 JSON 最多 2048 字节，max_tokens 如存在须为 1 到 32。排除工具、系统提示、历史上下文和额外未知字段。适用于普通 Anthropic 分组的 Messages 和 Chat Completions，排除复合池、其他平台及已开始输出的请求。
3. 检查 `gateway.probe_forward`（获得转发预算）、`gateway.probe_join`（等待成功）、`gateway.probe_replay`（实际复用）和 `gateway.probe_throttled`（限制）。只记录网关事件。复用不创建第二条上游用量记录。异常时切回观察或移除变量，重新创建应用容器。

示例中的数值也是默认设置。单 Key、单用户及全局并发分别按活跃探测计算。rpm 为单 Key 滚动 60 秒内的转发准入次数，失败也消耗预算。wait_ms 仅用于相同请求等待首个结果，范围 0 至 3000。账号槽满时立即失败，跳过网关的账号容量重选及上游失败换号。独立限流返回 429 和 Retry-After。普通业务沿用原策略。保留原有用户并发、内容审核、计费准入及余额预留。

缓存仅保存真实成功且完整的 JSON 或 SSE 响应体和内容类型。按用户、Key、分组、会话、路由、请求头和原始请求体隔离。每次复用仍执行选号和准入，调度器可能短暂预占槽位。账号、修订时间或可调度状态变化时拒绝复用并丢弃旧结果。不同追踪头可能降低命中率。cache_seconds 范围 0 至 60，0 禁用完成后的缓存。每实例最多 256 项，每项最多 32 KiB。多实例间不共享计数或缓存。真实健康检查要求每次直连时，请关闭缓存并避免将相应模板纳入合并。
