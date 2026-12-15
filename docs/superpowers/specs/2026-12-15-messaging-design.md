# 框架 Queue 消息化改造设计（充电桩业务统一 Queue 契约）

日期：2026-12-15
状态：已实现并验证（目标版本 `v1.7.0`）
模块：`contracts/queue.go` + `queue/internal/driverkit/` + `queue/messaging/` + 现有 4 驱动与 `MockQueue`

## 1. 背景与目标

充电桩业务（协议入口 Handler → 计费/结算 P1~P5）要求协议 Handler 调用 `Publish` 成功后**绝不丢消息**。
经评审确认：**Queue 本就是消息队列**，不另起独立的 `MessageQueue` 契约，而是统一扩展 `contracts.Queue`，同时承载任务模式（`Job`/`Chain`）与消息模式（`Publish`/`Subscribe`/`Run`/`Close`/`Stats`）。

- **三级发布兜底**：RabbitMQ（主）→ Redis（兜底）→ 本地磁盘 spill（恢复后自动回补）；三级全失败才返回 `error`。
- **双通道消费、介质无感**：每个 Topic 同时运行 RBMQ consumer 与 Redis fallback consumer，执行同一 handler；不做消息回迁，RBMQ 恢复后 Redis 自然排空切回。
- **统一延时与重试**：不依赖 RBMQ 延时插件，延时消息与重试退避统一走 Redis ZSET（score = 执行毫秒时间戳），框架内置 Lua 原子搬移。
- **幂等挂点**：透传 `RequestID`，提供 `WithDeduper` 钩子；业务幂等状态机（Redis SET NX proc/done）、DB 条件抢占与订单状态机留在 app 层。

## 2. 关键决策

| 决策点 | 结论 |
|---|---|
| 统一契约 | 扩展 `contracts.Queue`：保留 `Job`/`Chain`，新增 `Publish`/`Subscribe`/`Run`/`Close`/`Stats` |
| 存量驱动 | `memory` / `redis_driver` / `kafka_driver` / `rabbitmq_driver` / `mock.MockQueue` 全部补齐消息模式方法 |
| 共享管线 | `driverkit` 提供 `MessageExecutor`（Deduper → Handler → 指数退避重试/DLQ + panic 恢复 + 原子 Stats）、`PubSubRunner`（订阅注册表 + Run/Close 生命周期）、`RawScheduler` |
| 高可靠驱动 | 新增 `queue/messaging/`（`Engine` 实现 `contracts.Queue`），通过 `queue.driver: messaging` 启用 |
| 任务兼容 | `messaging.Engine` 的 `Job`/`Chain` 序列化到内部 Topic `__gofast_jobs`，同样享受三级兜底持久化 |
| 消息 ID | `Publish` 时 `ID` 为空则调用 `id.New()` 生成；`Attempt` 由框架维护（首次为 0） |
| 延时消息 | `Delay > 0` 直接写 Redis ZSET `<prefix>:fb:<topic>:delay`，mover 每 `delay_poll_ms` 用 Lua 原子搬入 `<prefix>:fb:<topic>` |
| 重试与 DLQ | 失败且未达上限写 Redis ZSET 退避后 Ack 原消息（ZSET 写失败则 Nack/requeue 或回写 List）；耗尽后写 `<topic>.dlq`（`DLQEnvelope`：原始 Topic、Error、Attempt、FailedAt、Message） |
| 幂等语义 | `Deduper` 返回 `skip=true` 直接 Ack；返回 `err` 视为处理失败进入重试 |
| 默认行为 | `queue.driver` 仍为 `memory`；`messaging.auto_run` 默认 `true`（Boot 自动后台启动 `Run`，业务手动调用 `Run` 亦安全） |

## 3. 统一契约（`contracts/queue.go`）

```go
type RawMessage struct {
    ID        string        `json:"id"`
    RequestID string        `json:"request_id"`
    Topic     string        `json:"topic"`
    Key       string        `json:"key"`
    Type      string        `json:"type"`
    Payload   []byte        `json:"payload"`
    Delay     time.Duration `json:"delay"`
    Attempt   int           `json:"attempt"`
}

type MessageHandler func(ctx context.Context, msg RawMessage) error
type Deduper func(ctx context.Context, msg RawMessage) (skip bool, err error)
type SubOption func(*SubscribeConfig)

func WithConcurrency(n int) SubOption
func WithMaxRetries(n int) SubOption
func WithDeduper(d Deduper) SubOption

type MessageStats struct {
    PrimaryUp     bool
    FallbackDepth map[string]int
    SpillDepth    int
    Published     uint64
    Consumed      uint64
    Retried       uint64
    DLQed         uint64
    DedupSkipped  uint64
}

type DLQEnvelope struct {
    OriginalTopic string
    Error         string
    Attempt       int
    FailedAt      time.Time
    Message       RawMessage
}

type Queue interface {
    Job(job QueueJob, args []QueueArg) QueuePending
    Chain(jobs []QueueChain) QueuePending

    Publish(ctx context.Context, msg RawMessage) error
    Subscribe(topic string, h MessageHandler, opts ...SubOption)
    Run(ctx context.Context) error
    Close(ctx context.Context) error
    Stats() MessageStats
}
```

## 4. 配置约定（`queue.messaging.*`）

```yaml
queue:
  driver: messaging
  messaging:
    auto_run: true
    queue_prefix: hycharge
    rabbitmq:
      url: amqp://rabbitmq:rabbitmq@127.0.0.1:5672/
      exchange: hycharge.exchange
      reconnect_delay: 3s
      publish_timeout: 2s
    redis:
      addr: 127.0.0.1:6379
      password: ""
      db: 0
    spill_dir: storage/spill/messaging
    delay_poll_ms: 200
    retry:
      max_attempts: 3
      base_delay: 1s
    shutdown_timeout: 10s
```

## 5. 拓扑与存储命名

- **RabbitMQ**：`<exchange>`（topic, durable）+ `<prefix>.<topic>`（durable, binding=`<topic>`）+ `<prefix>.<topic>.dlq`（durable, binding=`<topic>.dlq`）；断线自动重连并幂等重声明；发布开启 Publisher Confirm，超时/失败立即降级 Redis。
- **Redis**：List `<prefix>:fb:<topic>`（`LPUSH` / `BRPOP`）、延时 ZSET `<prefix>:fb:<topic>:delay`（Lua 原子 `ZRANGEBYSCORE` + `ZREM` + `LPUSH`）。
- **磁盘 Spill**：`<spill_dir>/<yyyymmdd>/<unixnano>_<msg_id>.json`，先写 `.tmp` + `fsync` 再原子 `rename`；后台 replayer 每 300ms 按时间序回补（未到期的延时消息回补到 ZSET），成功后删除文件。

## 6. 验证记录

- **单元与一致性测试**：`driverkit.RunPubSubConformance` 在 `memory` / `redis`（miniredis）/ `kafka`（fake broker）/ `rabbitmq`（fake AMQP + 真实 RabbitMQ）/ `messaging` 上全部通过（含 `-race`）。
- **真实 broker 集成测试**：`TestMessagingLiveConformance` 在 `213` 真实 RabbitMQ + 真实 Redis 上通过。
- **充电桩生产场景测试**（`/tmp/gofast-charge-prodtest`）：
  - 20 把枪并发上报 200 笔订单 P1~P4 + 100 次协议重传 + 20 笔 P5 延时强结 + 1 笔毒丸；
  - TCP 代理注入 RBMQ 断连 → 50 笔订单经 Redis 兜底结算；
  - RBMQ + Redis 双断 → 30 笔订单落磁盘 spill → 恢复自动回补清零；
  - 毒丸指数退避重试 3 次进 `<topic>.dlq`；P5 准时触发；共 280 笔订单结算，**重复结算 = 0**；优雅停机在途任务全部排空。

## 7. 业务接线注意事项

`proc/done` 幂等状态机接入 `WithDeduper` 时：
- `done` 存在 → 返回 `skip=true`；
- `proc` 已存在但 `done` 不存在且 `msg.Attempt == 0` → 返回 `error` 触发框架退避重试（避免并发 worker 同时通过 `done` 检查造成重复结算）；
- `msg.Attempt > 0`（框架重试）→ 放行执行 handler，防止把重试误判为重复而跳过。

## 8. 非目标

- 不保证同 Key 全局有序（由业务订单状态机条件更新兜底）。
- 不在框架内实现业务 `services/idem`、DB 条件抢占与订单状态机。
- 不做跨介质消息回迁，不引入 RBMQ 延时插件。
