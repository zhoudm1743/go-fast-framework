# GoFast Framework

> GoFast 框架核心 -- 一个轻量、可扩展的 Go 语言 Web 框架内核。提供 IoC 容器、ServiceProvider 生命周期、Facade 门面、配置文件、结构化日志、可插拔数据库、缓存、文件存储等企业级基础设施。

[![Go Version](https://img.shields.io/badge/Go-1.25+-blue.svg)](https://go.dev/)
[![License](https://img.shields.io/badge/License-Apache%202.0-blue.svg)](LICENSE)

---

## 安装

```bash
go get github.com/zhoudm1743/go-fast-framework@latest
```

## 快速开始

```go
package main

import (
    "os"
    "os/signal"
    "syscall"

    "github.com/zhoudm1743/go-fast-framework/cache"
    "github.com/zhoudm1743/go-fast-framework/config"
    "github.com/zhoudm1743/go-fast-framework/database"
    "github.com/zhoudm1743/go-fast-framework/facades"
    "github.com/zhoudm1743/go-fast-framework/filesystem"
    "github.com/zhoudm1743/go-fast-framework/foundation"
    gohttp "github.com/zhoudm1743/go-fast-framework/http"
    "github.com/zhoudm1743/go-fast-framework/log"
    gofastfiber "github.com/zhoudm1743/gofast-fiber"
    gormdriver "github.com/zhoudm1743/gofast-gorm"
)

func main() {
    app := foundation.NewApplication(".")

    app.SetProviders([]foundation.ServiceProvider{
        &config.ServiceProvider{},
        &log.ServiceProvider{},
        &cache.ServiceProvider{},
        &database.ServiceProvider{},
        &gormdriver.ServiceProvider{},   // ORM 驱动需显式注册
        &filesystem.ServiceProvider{},
        &gohttp.ServiceProvider{},
        &gofastfiber.ServiceProvider{}, // HTTP 引擎需显式注册（亦可换 gofast-gin）
    })
    app.Boot()
    facades.SetApp(app)

    // 使用 Facade 访问服务
    facades.Log().Info("Hello, GoFast!")

    // 启动 HTTP 服务
    go func() {
        facades.Http.Route().Run()
    }()

    quit := make(chan os.Signal, 1)
    signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
    <-quit
    app.Shutdown()
}
```

完整项目骨架请参阅 [github.com/zhoudm1743/go-fast](https://github.com/zhoudm1743/go-fast)。

---

## 核心模块

| 模块 | 路径 | 说明 |
|------|------|------|
| **foundation** | `foundation/` | IoC 容器与 Application 生命周期管理 |
| **contracts** | `contracts/` | 所有服务接口契约定义 |
| **facades** | `facades/` | 全局静态门面，一行代码访问任意服务 |
| **config** | `config/` | 基于 Viper 的配置管理，Go 代码 + YAML 双模式 |
| **log** | `log/` | 基于 Zap 的结构化日志，控制台/文件/混合输出 |
| **database** | `database/` | 数据库管理器（多连接、时序 ID）；ORM 驱动见独立插件 |
| **cache** | `cache/` | 缓存服务，支持内存/Redis/文件驱动 |
| **http** | `http/` | HTTP 抽象层（validator/session/view）；引擎见独立插件 |
| **filesystem** | `filesystem/` | 文件存储，本地/OSS/COS/MinIO/S3 |
| **jwt** | `jwt/` | JWT 鉴权服务 |
| **event** | `event/` | 事件系统 |
| **queue** | `queue/` | 队列系统（任务 + 消息双模式），支持 memory / redis / kafka / rabbitmq / messaging 驱动 |
| **schedule** | `schedule/` | 基于 cron 的任务调度 |
| **fast** | `fast/` | CLI 控制台，脚手架命令 |
| **id** | `id/` | UUID v7 时序 ID 生成 |
| **utils** | `utils/` | 通用工具函数 |

### ORM 驱动插件（独立仓库）

框架核心不再内置 ORM。按需安装并显式注册：

| 插件 | 模块 | 配置 `driver` |
|------|------|----------------|
| [gofast-gorm](https://github.com/zhoudm1743/gofast-gorm) | `github.com/zhoudm1743/gofast-gorm` | `gormdriver` |
| [gofast-xorm](https://github.com/zhoudm1743/gofast-xorm) | `github.com/zhoudm1743/gofast-xorm` | `xorm` |

```bash
go get github.com/zhoudm1743/gofast-gorm@latest
# 或
go get github.com/zhoudm1743/gofast-xorm@latest
```

### HTTP 引擎插件（独立仓库）

框架核心不再内置 Gin / Fiber。按需安装并显式注册：

| 插件 | 模块 | 配置 `server.driver` |
|------|------|----------------------|
| [gofast-fiber](https://github.com/zhoudm1743/gofast-fiber) | `github.com/zhoudm1743/gofast-fiber` | `fiber`（默认） |
| [gofast-gin](https://github.com/zhoudm1743/gofast-gin) | `github.com/zhoudm1743/gofast-gin` | `gin` |

```bash
go get github.com/zhoudm1743/gofast-fiber@latest
# 或
go get github.com/zhoudm1743/gofast-gin@latest
```

### 队列驱动配置

注册 `&queue.ServiceProvider{}` 后通过 `facades.Queue()` 使用。默认 `memory`（进程内 worker 池，零外部依赖），也可切换为 `redis` / `kafka` / `rabbitmq`：

```yaml
queue:
  driver: rabbitmq        # memory（默认）| redis | kafka | rabbitmq | messaging
  workers: 2              # 消费协程数（memory 默认 CPU 核数，其余默认 1）

  redis:
    host: 127.0.0.1
    port: 6379
    password: ""
    db: 0
    prefix: gofast

  kafka:
    brokers: ["192.168.110.223:9092"]
    topic: gofast-queue   # default 队列写入该 topic，其他队列写入 <topic>-<queue>
    queues: ["default", "emails"]  # 消费的队列列表
    group_id: gofast-queue
    username: ""          # 可选 SASL PLAIN
    password: ""
    dial_timeout: 5s

  rabbitmq:
    url: amqp://rabbitmq:rabbitmq@127.0.0.1:5672/
    prefix: gofast        # 队列名 <prefix>.<queue>（如 gofast.default、gofast.emails）
    queues: ["default", "emails"]
    prefetch: 4           # 每个消费者 channel 的 QoS 预取数，默认 workers*2
    dial_timeout: 5s
    shutdown_timeout: 10s # 优雅停机等待在途任务完成并 Ack 的最长时间

  # driver: messaging 时生效：RabbitMQ 主通道 + Redis 兜底/统一延时 + 本地磁盘 spill 三级高可靠引擎
  messaging:
    auto_run: true        # Boot 时自动后台启动 Run(ctx)；false 时由业务自行调用 facades.Queue().Run(ctx)
    queue_prefix: hycharge
    rabbitmq:
      url: amqp://rabbitmq:rabbitmq@127.0.0.1:5672/
      exchange: hycharge.exchange
      reconnect_delay: 3s
      publish_timeout: 2s # Confirm 超时即降级 Redis，不阻塞协议 Handler
    redis:
      addr: 127.0.0.1:6379
      password: ""        # 密码不内置默认值，由 config.yaml 注入
      db: 0
    spill_dir: storage/spill/messaging
    delay_poll_ms: 200
    retry:
      max_attempts: 3     # 默认重试 3 次（不含首次执行）
      base_delay: 1s      # 指数退避基数（1s / 2s / 4s）
    shutdown_timeout: 10s
```

持久化驱动（`redis` / `kafka` / `rabbitmq`）在消费端按任务签名重建任务实例，需在应用启动时注册工厂（三个驱动共享同一注册表，内核 `notify` 的异步任务已自动注册）：

```go
import "github.com/zhoudm1743/go-fast-framework/queue/rabbitmq_driver"

rabbitmq_driver.Register("order:send_sms", func() contracts.QueueJob {
    return &SendSMSJob{}
})
```

> 说明：单介质驱动（`rabbitmq` / `kafka` / `redis`）的 `Delay` 延迟投递与失败重试退避由进程内调度器到期后写回 broker；`messaging` 驱动统一使用 Redis ZSET 存储延时与重试消息，进程重启不丢失。

### 消息模式（Topic / Pub-Sub）

`contracts.Queue` 同时提供任务模式（`Job` / `Chain`）与消息模式（`Publish` / `Subscribe` / `Run` / `Close` / `Stats`），消息模型为 `contracts.RawMessage`（含 `ID` / `RequestID` / `Topic` / `Key` / `Type` / `Payload` / `Delay` / `Attempt`）：

```go
q := facades.Queue()

// 订阅主题：支持并发数与业务幂等钩子 WithDeduper
q.Subscribe("fee.settle", func(ctx context.Context, msg contracts.RawMessage) error {
    // 处理计费/结算消息；返回 error 触发指数退避重试，耗尽后自动写入 fee.settle.dlq
    return handleSettle(ctx, msg)
},
    contracts.WithConcurrency(4),
    contracts.WithDeduper(func(ctx context.Context, msg contracts.RawMessage) (bool, error) {
        // done 已存在 → skip=true 直接 Ack；proc 已被其他 worker 占用（首次投递）→ 返回 error 退避重试
        return idem.CheckAndMark(ctx, msg.RequestID, msg.Attempt)
    }),
)

// 启动消费循环（messaging 驱动默认 auto_run=true，无需重复调用）
go func() { _ = q.Run(ctx) }()

// 发布消息：messaging 驱动下成功返回即代表已受理（RabbitMQ → Redis → 本地磁盘 spill 三级兜底）
err := q.Publish(ctx, contracts.RawMessage{
    RequestID: "req-order-001-P4", // 业务链路 ID，全链路透传
    Topic:     "fee.settle",
    Key:       "order-001",
    Type:      "P4",
    Payload:   payloadBytes,
    Delay:     0,                  // >0 时写入 Redis ZSET 延时投递（如 P5 超时强结）
})
```

- **死信队列**：handler 重试耗尽后自动写入 `<topic>.dlq`，载荷为 `contracts.DLQEnvelope`（含原始 Topic、错误信息、Attempt、失败时间与原消息），可正常 `Subscribe("<topic>.dlq", ...)` 消费告警。
- **幂等接线建议**：业务 `proc/done` 状态机中，仅 `done` 存在时返回 `skip=true`；若 `proc` 已存在且 `msg.Attempt == 0`（其他 worker 正在处理同一 `RequestID`），返回 `error` 让框架退避重试；`msg.Attempt > 0` 的框架重试应放行执行，避免把重试误判为重复消息。

---

## HTTP 参数绑定与默认值

控制器通过 `ctx.Bind(&req)` 自动解析请求参数并校验，支持三类标签：

| 标签 | 来源 | 示例 |
|------|------|------|
| `uri` | URL 路径参数 | `uri:"id"` |
| `query` | 查询字符串 | `query:"page"` |
| `json` | 请求体 | `json:"name"` |
| `binding` | 校验规则 | `binding:"required,min=1"` |

字段可附加 `default` 标签声明默认值，`Bind` 会在零值（未传入）时自动填充，无需在控制器里手写 `if` 判断：

```go
type ListReq struct {
    Page  int    `query:"page" default:"1"`
    Size  int    `query:"size" default:"20"`
    Sort  string `query:"sort" default:"desc"`
    IDs   []int  `query:"ids" default:"1,2,3"`
}

var req ListReq
if err := ctx.Bind(&req); err != nil {
    return ctx.Response().Validation(err)
}
```

`default` 支持的类型：基础类型（`string` / `int` / `uint` / `float` / `bool`，含底层为基础类型的自定义类型）、指针、切片（逗号分隔）、`time.Duration`（如 `5s`）、`time.Time`（如 `2006-01-02`）、以及实现 `encoding.TextUnmarshaler` 的自定义类型。请求中已传入的值不会被默认值覆盖。

---

## HTTP 响应哨兵与双写规避

`ctx.Response()` 的所有写出方法（`Build` / `Json` / `String` / `Success` / `Fail` / `Created` / `Unauthorized` / `Forbidden` / `NotFound` / `Validation` / `Paginate` / `View` 等）在**成功发送响应后返回哨兵错误** `contracts.ErrResponseSent`，而不是 `nil`。框架路由层识别到该哨兵后会直接结束本次请求、不再渲染错误响应，从根源上避免"同一请求写两次响应"。

**推荐写法**：helper / 私有方法中直接把写出方法的返回值作为 error 向上返回，哨兵会随调用链传播并由框架处理：

```go
func (c *OrderController) Show(ctx contracts.Context) error {
    var o Order
    if err := db.First(&o, "id = ?", ctx.Param("id")); err != nil {
        return ctx.Response().NotFound("订单不存在") // 写出 404，返回哨兵
    }
    return ctx.Response().Success(o)
}
```

**判别已响应**：需要区分"响应已发出"与真实错误时，使用 `contracts.IsResponseSent(err)`：

```go
if err := ctx.Response().Fail(500, "boom"); err != nil && !contracts.IsResponseSent(err) {
    // 仅处理真实错误（写出失败等）；哨兵表示响应已成功发出，无需再处理
    facades.Log().Error("响应写出失败: " + err.Error())
}
```

**升级注意**：此前"写出成功返回 nil"的语义已变更为返回哨兵。形如下方的旧代码现在恒为真（哨兵非 nil），若错误分支里会再次写响应或把 err 当真实错误记录，必须改用 `IsResponseSent` 判别：

```go
// 旧写法（升级后恒进入分支，可能造成双写或误导性错误日志）：
if err := resp.Fail(403, "无权限"); err != nil {
    return resp.Fail(500, "发送失败") // ❌ 哨兵非 nil 会走到这里，造成双写
}

// 正确写法：
if err := resp.Fail(403, "无权限"); err != nil && !contracts.IsResponseSent(err) {
    return err // 仅真实写出错误向上传播
}
```

---

## HTTP 服务配置

以下配置均为可选项，写入 `config/config.yaml` 即可生效（Gin / Fiber 双引擎行为一致）：

```yaml
server:
  driver: fiber                 # HTTP 引擎：fiber（默认）| gin
  host: 0.0.0.0
  port: 8080
  cors_allow_origins:           # 放行的跨域来源，默认 "*"
    - https://app.example.com
    - https://admin.example.com
  cors_allow_methods: "GET,POST,PUT,DELETE,PATCH,OPTIONS"       # 放行的跨域方法，默认同左
  cors_allow_headers: "Origin,Content-Type,Accept,Authorization,X-Token"  # 放行的跨域请求头（默认不含 X-Token 等自定义头）
  cors_expose_headers: "X-Request-ID,X-Total-Count"             # 允许浏览器脚本读取的响应头，默认不输出
  cors_allow_credentials: true  # 允许携带 Cookie 等凭据；未配置时仅当 origins 非 * 时自动开启
  cors_max_age: 86400           # 预检结果缓存秒数，默认 86400；<=0 不输出该头
  security_headers_enabled: true          # 基础安全响应头，默认关闭
  security_hsts_max_age: 31536000         # HSTS max-age，默认 31536000；<=0 不输出 HSTS
```

说明：

- **CORS**：`cors_allow_origins` 支持字符串数组或逗号分隔字符串。配置多个来源时按请求 `Origin` 逐请求回显命中的值；启用 `cors_allow_credentials` 后即使来源为 `*` 也会回显具体 Origin（CORS 规范禁止 `*` 搭配凭据）。
- **安全响应头**：开启 `security_headers_enabled` 后每个响应附带 `X-Frame-Options: DENY`、`X-Content-Type-Options: nosniff`、`Referrer-Policy: strict-origin-when-cross-origin`，HTTPS 请求额外附带 HSTS。

---

## License

[Apache 2.0](LICENSE)
