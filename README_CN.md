# Atlas

[English](README.md)

> **Atlas**（阿特拉斯）——古希腊神话中肩扛苍穹的泰坦巨神。以双肩承载天穹，亦以框架承载服务。

Atlas 是一套精练的 Go 后端服务框架，构建于 Gin 之上，为追求简洁与效率的团队而设计。

它将认证、存储、缓存、可观测性（tracing + metrics）、服务间通信等后端常用基础设施整合为一组内聚的构建模块，采用灵感源自希腊神话的**四域架构**——埃忒耳/以太（Aether）、立柱（Pillar）、神器（Artifact）各司其职，开箱即用，零样板代码。

## 快速开始

```go
package main

import (
    "github.com/gin-gonic/gin"
    "github.com/shiliu-ai/go-atlas/aether/response"
    "github.com/shiliu-ai/go-atlas/atlas"
)

func main() {
    a := atlas.New("my-service")

    a.Route(func(r *gin.RouterGroup) {
        r.GET("/health", func(c *gin.Context) {
            response.OK(c, gin.H{"status": "ok"})
        })
    })

    a.MustRun()
}
```

就这些。结构化日志、请求 ID、panic 恢复、CORS、i18n、优雅关停——全部自动就绪。

## 安装

```bash
go get github.com/shiliu-ai/go-atlas
```

依赖重型云厂商 SDK 的 Pillar 作为独立子模块发布，保持核心模块依赖轻量；按需安装即可（import 路径不变）：

```bash
go get github.com/shiliu-ai/go-atlas/pillar/storage  # S3 / COS / OSS / TOS
go get github.com/shiliu-ai/go-atlas/pillar/sms      # 腾讯云短信
go get github.com/shiliu-ai/go-atlas/pillar/email    # SMTP / 腾讯云 SES
```

需要 Go 1.25+。

## 架构概览

Atlas 按四个领域组织代码，命名源自希腊神话，但每个名称都有明确的工程对应：

| 领域 | 名称 | 神话含义 | 对应传统概念 | 放什么 |
|------|------|----------|-------------|--------|
| 核心 | **Atlas** | 擎天的泰坦 | **框架本体** | 配置、服务器、生命周期、中间件引擎 |
| 内置 | **Aether** | 弥漫天际的神圣空气 | **核心库**（类比标准库 `net/http`） | errors、i18n、log、pagination、response、validate——始终可用，无需配置 |
| 扩展 | **Pillar** | 撑起苍穹的石柱 | **插件 / 模块** | auth、database、cache、storage——按需注册，有生命周期 |
| 工具 | **Artifact** | 众神锻造的器物 | **工具包**（类比 `utils/` 目录） | crypto、ID 生成、JSON 工具——纯函数，零框架依赖 |

> **速查口诀**：需要 `atlas.New()` 才能用的是 **Pillar**；任何 Go 项目都能直接用的是 **Artifact**；不用额外 import 就自动生效的是 **Aether**。

```
atlas/              泰坦 — 框架核心
  *.go              配置、服务器、生命周期、中间件、Pillar 接口
aether/             以太 — 内置必备组件（始终可用）
  ├── errors        结构化错误码 → HTTP 状态码映射
  ├── i18n          国际化，Accept-Language 自动检测
  ├── log           结构化日志（基于 slog）
  ├── pagination    分页绑定与响应
  ├── response      统一 JSON API 响应
  └── validate      请求绑定与校验
pillar/             立柱 — 可插拔基础设施（通过 Pillar() 按需注册）
  ├── auth          JWT 认证（令牌轮换、重放检测、吊销）
  ├── cache         Redis 缓存 + 分布式锁
  ├── database      GORM（MySQL/PostgreSQL，多命名连接）
  ├── email         邮件发送（SMTP、腾讯云 SES）［独立子模块］
  ├── httpclient    生产级 HTTP 客户端
  ├── oauth         OAuth2 提供商
  ├── ratelimit     基于 Redis 的分布式限流器
  ├── scheduler     分布式定时任务调度器
  ├── serviceclient 类型化服务间 RPC
  ├── sms           短信发送（腾讯云）［独立子模块］
  ├── snowflake     分布式 Snowflake Worker ID 自动租约分配
  ├── storage       对象存储（S3/COS/OSS/TOS）［独立子模块］
  └── telemetry     OpenTelemetry 链路追踪 + 指标（共享 Resource，OTLP + Prometheus）
artifact/           神器 — 独立工具集（零框架依赖）
  ├── crypto        密码哈希、AES-GCM 加密
  ├── id            UUID、NanoID、ShortID、NumericID、Snowflake
  └── jsonutil      JSON 辅助工具
```

### Pillar 模式

Pillar 是**按需注册的基础设施模块**——可以理解为带生命周期管理的插件。Atlas 在启动时初始化它们，退出时按注册逆序优雅关停。

每个 Pillar 遵循相同的两步模式：**注册 → 获取**。

```go
import (
    "github.com/shiliu-ai/go-atlas/atlas"
    "github.com/shiliu-ai/go-atlas/pillar/auth"       // ← Pillar 包
    "github.com/shiliu-ai/go-atlas/pillar/database"
    "github.com/shiliu-ai/go-atlas/pillar/cache"
)

// 第一步 — 注册：告诉 Atlas 你需要哪些 Pillar。
//   每个 xxx.Pillar() 返回一个 atlas.Option，用于注册该模块。
a := atlas.New("my-service",
    auth.Pillar(),        // 注册 JWT 认证
    database.Pillar(),    // 注册 GORM 数据库管理器
    cache.Pillar(),       // 注册 Redis 缓存
)

// 第二步 — 获取：通过 xxx.Of(a) 获取已初始化的实例。
//   类型安全——你拿到的是具体类型，而非接口。
jwt   := auth.Of(a)       // *auth.JWT
dbm   := database.Of(a)   // *database.Manager
redis := cache.Of(a)      // *cache.RedisCache
```

底层所有 Pillar 实现 `atlas.Pillar` 接口：

```go
type Pillar interface {
    Name() string
    Init(core *Core) error        // 启动时调用
    Stop(ctx context.Context) error // 关停时调用（注册逆序）
}
```

Pillar 可选实现 `Starter`（后台协程）、`HealthChecker`（并发 `/healthz` 探针）、`PreMiddlewareProvider` / `MiddlewareProvider`（自动注入中间件）、`RouteProvider`（注册附加路由如 `/metrics`）或 `RateLimiterProvider`（如 `ratelimit.Pillar()`）。

若希望在启动阶段显式处理错误（不 panic），可使用 `atlas.NewE(...)`；轻量级后台任务与关停钩子可通过 `a.OnStart(fn)` / `a.OnStop(fn)`（或 `atlas.WithOnStart` / `atlas.WithOnStop`）挂载。需要复用 Redis 连接池的 Pillar（`auth`、`snowflake`、`ratelimit`）均可配合 `cache.Pillar()` 使用 `WithSharedRedis()`。

## 配置

Atlas 底层使用 [Viper](https://github.com/spf13/viper)，在可执行文件同级目录放置 `config.yaml` 即可：

```yaml
server:
  port: 8080
  name: "my-service"
  mode: "release"           # debug | release | test
  read_timeout: 30s
  write_timeout: 30s
  shutdown_timeout: 10s

log:
  level: "info"             # debug | info | warn | error
  format: "text"            # text (默认) | json

i18n:
  default: "en"             # 默认语言标签，如 "en"、"zh-Hans"

auth:
  secret: "change-me-openssl-rand-base64-48"  # HS256 共享密钥，至少 32 字节
  issuer: "my-service"            # 盖在本服务签发的令牌上
  audience: ["my-service"]        # 同上
  valid_issuers: ["my-service"]   # 本服务验证令牌时接受的签发方
  valid_audiences: ["my-service"] # 同上
  access_expire: 15m
  refresh_expire: 168h      # 滑动窗口，每次轮换重新计算
  refresh_absolute_expire: 720h  # 单次登录的绝对上限；填 -1 表示不限
  leeway: 30s               # 允许的时钟偏移
  refresh_reuse_grace: 30s  # 已用掉的 refresh token 在此窗口内再次出现时发新票而不吊销会话（多标签页/重试），0 = 严格
  # signing_method: "HS256" # 令牌跨服务传递时改用 RS256/ES256/EdDSA
  # private_key: "/etc/atlas/jwt-key.pem"
  # public_key: "/etc/atlas/jwt-pub.pem"
  # key_id: "v2"            # "kid" 头，配置 keys: 后必填
  # keys:                   # 仅用于验签的历史密钥，支持轮换
  #   - id: "v1"
  #     secret: "上一版密钥，同样至少 32 字节"
  # disable_revocation_check: false
  # revocation_fail_open: false

databases:
  default:
    driver: "mysql"         # mysql | postgres
    dsn: "user:pass@tcp(127.0.0.1:3306)/mydb?charset=utf8mb4&parseTime=True"
    max_open_conns: 50
    max_idle_conns: 10
    max_lifetime: 1h
    log_level: "info"
  # readonly:
  #   driver: "mysql"
  #   dsn: "user:pass@tcp(127.0.0.1:3307)/mydb?charset=utf8mb4&parseTime=True"

redis:
  addr: "127.0.0.1:6379"

storages:
  default:
    driver: "s3"            # s3 | cos | oss | tos
    s3:
      endpoint: "https://s3.amazonaws.com"
      region: "us-east-1"
      bucket: "my-bucket"
      access_key_id: ""
      secret_access_key: ""
  # backup:
  #   driver: "cos"
  #   cos:
  #     bucket_url: "https://<bucket>-<appid>.cos.<region>.myqcloud.com"

# 短信（腾讯云）
sms:
  default:
    driver: "tencentcloud"
    tencent:
      secret_id: ""         # 建议通过环境变量 APP_SMS_DEFAULT_TENCENT_SECRET_ID 注入
      secret_key: ""        # 建议通过环境变量 APP_SMS_DEFAULT_TENCENT_SECRET_KEY 注入
      app_id: "1400000000"
      sign: "YourAppName"
      region: "ap-guangzhou"

telemetry:
  enabled: true
  resource:
    environment: "production"
  otlp:
    enabled: true
    endpoint: "localhost:4318"
    protocol: "http"            # http | grpc
    insecure: true
  prometheus:
    enabled: true               # 在服务基础路径下暴露 /metrics
    path: "/metrics"
  traces:
    enabled: true
    sample_rate: 1.0
  metrics:
    enabled: true
    runtime: true               # Go runtime 指标：GC、goroutine、堆
    http: true                  # 自动 HTTP RED（符合 semconv）
    cardinality_limit: 2000     # 属性组合数硬上限
    exemplars: true             # histogram 绑定 trace_id，一键从指标跳到 trace

httpclient:
  timeout: 5s
  max_retries: 2
  retry_wait: 500ms
  # ssrf_guard: false             # 请求用户提供的 URL 或 Webhook 回调时建议开启
  # ssrf_allowed_cidrs: []        # ssrf_guard 开启时的可选 CIDR/IP 白名单

services:
  user-service:
    base_url: "http://user-service:8080/user-service"
    timeout: 5s             # 覆盖全局 httpclient 超时
    max_retries: 3          # 覆盖全局 httpclient 重试次数

middleware:
  cors:
    allow_origins: ["*"]
    allow_methods: ["GET", "POST", "PUT", "DELETE", "PATCH", "OPTIONS"]
    allow_headers: ["Origin", "Content-Type", "Authorization", "X-Request-ID"]
    # allow_credentials: false  # 仅在显式 allow_origins 白名单下允许开启，禁止与 "*" 同时使用
    # expose_headers: []
    max_age: 86400
  rate_limit:
    rate: 100
    window: 1m
```

所有配置项均为可选。各 Pillar 在 `Init()` 阶段读取自身配置段——配置错误会触发 panic 快速失败。

环境变量支持两种方式：
- 直接覆盖：默认前缀为 `APP_`（可通过 `WithEnvPrefix` 自定义），嵌套键使用下划线分隔，即使没有配置文件或省略了对应配置段也能生效：`APP_SERVER_PORT=9090`、`APP_REDIS_ADDR=127.0.0.1:6379`。
- YAML 文件插值：支持 `${VAR}`、`${VAR:-default}` 和 `${VAR-default}`（使用 `$${VAR}` 输出字面 `${VAR}`；不展开裸 `$VAR`，避免密码或哈希中的 `$` 被误伤）。

已解码配置段内若出现未识别字段，默认输出结构化 `WARN` 日志提示（传入 `atlas.WithStrictConfig()` 可开启严格模式，返回 `atlas.ErrUnusedConfigKey` 快速失败）。

## 功能模块

### 认证

基于 JWT 的认证体系：access/refresh 令牌对、refresh token 轮换与重放检测、
令牌吊销。签名算法支持 HS256/384/512、RS256/384/512、PS256/384/512、
ES256/384/512 与 EdDSA，并支持基于 `kid` 的密钥轮换。

```yaml
auth:
  secret: "..."
  store:
    driver: "redis"        # redis | memory | none（默认）
    addr: "127.0.0.1:6379"
```

```go
// Store 是轮换、重放检测和吊销的前提。
// 不配置 Store 时，Pillar 只做无状态的签发与校验。
a := atlas.New("my-service", auth.Pillar())

jwt := auth.Of(a)

// 开启一个会话
pair, err := jwt.GeneratePair(ctx, userID, map[string]any{"role": "admin"})

// 保护路由
a.Route(func(r *gin.RouterGroup) {
    authorized := r.Group("/api", jwt.Middleware())

    // 提取用户信息
    authorized.GET("/me", func(c *gin.Context) {
        claims := auth.ClaimsFromContext(c.Request.Context())
        response.OK(c, gin.H{"user_id": claims.UserID})
    })
})
```

**刷新与轮换。** `Refresh` 会消费掉传入的 refresh token 并返回新的令牌对，
遵循 RFC 9700（OAuth 2.0 安全最佳实践）：

```go
pair, err := jwt.Refresh(ctx, presentedRefreshToken)
```

重复提交已被消费的 refresh token 会被判定为凭证泄露而非重试：整个令牌家族被
吊销，各方都需要重新登录 —— 这正是 refresh token 被窃取后限制损失的手段。
此时 `Refresh` 返回 `ErrRefreshReused`。

由此客户端需要遵守一份比较严格的约定，值得明确交代给客户端开发者：先持久化新
令牌对再使用；刷新失败一律当作「重新登录」处理，不要拿旧令牌重试；并发刷新必须
串行化。响应在网络中丢失后的重试，和真正的重放在服务端无法区分，两者都会导致会话
被终止。

**刷新时重新校验用户状态。** 默认情况下，登录时写入的 metadata 会随每次轮换
一路带下去，因此被降权或被停用的用户仍能继续签出带旧权限的 access token。
注册 loader 可在刷新时重新加载：

```go
auth.Pillar(
    auth.WithClaimsLoader(func(ctx context.Context, userID string) (map[string]any, error) {
        u, err := users.Load(ctx, userID)   // 返回 error 即中止本次刷新
        if err != nil {
            return nil, err
        }
        return map[string]any{"role": u.Role}, nil
    }),
)
```

**按 client 区分会话时长。** 浏览器是别人也可能坐下来用的共享界面，会话就该短；
CLI 和 connector 是存在 OS keychain 里的、针对某台机器的一次性明确授权，装一次
就该一直能用。给每个 client 配自己的窗口：

```yaml
auth:
  refresh_expire: 168h            # 浏览器：7 天
  refresh_absolute_expire: 720h   # 30 天
  clients:
    - id: "acme-cli"
      refresh_expire: 2160h            # 90 天
      refresh_absolute_expire: 2160h
```

```go
jwt.GeneratePair(ctx, userID, metadata, auth.WithClient("acme-cli"))
```

client id 会随 refresh token 一起记录，所以之后每次经 `Refresh` 轮换都会解析到
同一套策略 —— 登录时传一次 `WithClient`，窗口就不会在第一次轮换时悄悄塌回默认值。
未设置的字段继承顶层配置；未注册的 id 直接报错，而不是静默退回默认；窗口长于它
**继承来的**上限时，会在启动时报错，而不是被悄悄截断。

长会话本身是主流做法 —— Keycloak、Auth0、Okta、Cognito 都把时长挂在注册的 client
上 —— 但 RFC 9700 要求 public client 的 refresh token 要么做轮换加重放检测，要么
绑定持有者。在用上以月计的窗口之前先配好 Store，让这个授权可以被列出和撤销，而不是
只能等它自己过期。

**吊销。** access token 是自包含的，吊销必须依赖 Store。配置 Store 后，
中间件会在每个请求上检查：

```go
jwt.Logout(ctx, refreshToken)     // 结束当前会话
jwt.RevokeSession(ctx, sessionID) // 按 "sid" claim 结束指定会话
jwt.RevokeAll(ctx, userID)        // 全端下线（改密码等场景）
```

这会给每个请求增加一次 Store 往返；设置 `disable_revocation_check: true`
可以省掉它，代价是放弃上述保证。Store 不可用时默认拒绝请求，
设置 `revocation_fail_open: true` 可改为优先保证可用性。

如果已注册 `cache.Pillar()` 或进程里已有 Redis 客户端，可直接复用连接池，无需再拨一条连接：
`auth.Pillar(auth.WithSharedRedis())`（需将 `cache.Pillar()` 注册在 `auth.Pillar()` 之前）或
`auth.Pillar(auth.WithRedisClient(rdb))`。其他形态的存储 —— 数据库表、
测试用的假实现 —— 通过 `auth.WithStore` 注入。

**谁签的，签给谁。** `iss` 和 `aud` 在令牌的两端各有一层含义，所以各自拆成两个
字段。`issuer` / `audience` 是本服务**签发**令牌时盖上去的；`valid_issuers` /
`valid_audiences` 是本服务**验证**令牌时要求的。两者互不回落。

```yaml
# 签发方，同时也验证自己签的令牌：
auth:
  issuer: "auth-service"
  valid_issuers: ["auth-service"]

# 只验证 auth-service 令牌的服务：
auth:
  valid_issuers: ["auth-service"]   # issuer 留空：它不签发任何东西
```

`valid_issuers` 是列表，是为了让签发方改名不必停机 —— 过渡期两个名字都收，切完
再删掉旧的。令牌的 `iss` 缺失或不在列表里都会被拒；列表留空则不校验签发方。
`valid_audiences` 同理，在多个服务共用签名材料时最要紧：不设它，为其中一个服务
签的令牌在其余所有服务上都有效。

只配 `issuer` 不配 `valid_issuers` 会在启动时报错，而不是替你猜；`audience` 同理。
同一个字段的两种读法，区别在于「这个服务到底还收不收令牌」，而猜错的那一边是静默的，
一直到上线当天才会现形。

**签名密钥。** `HS256` 是对称密钥：任何能验签的服务同样能伪造令牌。
一旦令牌需要跨服务传递，就应改用非对称算法，并且只把公钥下发给验签方：

```yaml
auth:
  signing_method: "ES256"
  private_key: "/etc/atlas/jwt-key.pem"   # 签发方
  # public_key: "/etc/atlas/jwt-pub.pem"  # 验签方，无法签发
  key_id: "v2"
  keys:                                   # 旧密钥在存量令牌过期前继续验签
    - id: "v1"
      public_key: "/etc/atlas/jwt-pub-v1.pem"
```

`keys` 中的条目不写 `method` 时会继承外层的 `signing_method`，因此从对称密钥
迁移到非对称算法时，必须显式写明旧密钥用的算法：

```yaml
auth:
  signing_method: "ES256"
  private_key: "/etc/atlas/jwt-key.pem"
  key_id: "v2"
  keys:
    - id: "v1"
      method: "HS256"                     # 旧密钥使用的算法
      secret: "上一版密钥，同样至少 32 字节"
```

密钥材料在启动时校验，而不是等到第一个请求：HMAC 密钥至少 32 字节，
RSA 密钥至少 2048 位（RFC 7518 §3.3），ECDSA 密钥必须落在算法指定的曲线上
—— `ES256` 对应 P-256，`ES384` 对应 P-384，`ES512` 对应 P-521。

不中断在线用户地轮换密钥：把新密钥配成 active 并指定新的 `key_id`，
把旧密钥移入 `keys`，等 `refresh_expire` 时长过去后再删除旧条目。

这个"等存量令牌自然过期"的做法只适用于**计划内**轮换。如果轮换的原因是密钥泄露，
就不要把旧密钥放进 `keys` —— 能用它验签就能用它伪造，旧密钥必须立即下线，
由此产生的强制重新登录正是目的本身。

> **升级说明。** 本次改动有意破坏了存量令牌与配置的兼容性。旧版本签发的令牌
> 没有 `typ` claim，会被拒绝，客户端需要重新登录一次。`GeneratePair` 新增了
> `context.Context` 参数。HS256 密钥短于 32 字节会在启动时报错。
> `access_expire` 的默认值由 2h 改为 15m。原先「`jwt.Parse(refreshToken)`
> 之后再 `GeneratePair`」的写法由 `jwt.Refresh` 取代。位数不足的 RSA 密钥、
> 与算法不匹配的 ECDSA 曲线同样会在启动时报错。`issuer` 和 `audience` 不再决定
> 服务接受什么，要表达这层含义需补上 `valid_issuers` / `valid_audiences`，
> 否则服务不会启动。
>
> 需要逐个服务灰度升级？**先升签发方**。新版签出的令牌在仍跑旧版的服务上能正常
> 验证 —— 新增的 `typ`/`sid`/`jti`/`aud` 会被不认识它们的验证方直接忽略；反过来
> 不成立，因为新版解析强制要求 `typ`。签发的令牌有意不带 `nbf`，因此验证方的时钟
> 即使落后于签发方也不会误拒。

### 数据库

基于 GORM 的 ORM 层，支持多个命名连接、懒初始化（或 `eager_init` 快速失败）、连接池管理，兼容 MySQL/PostgreSQL，内置自动 OTel SQL 客户端 Span（仅记录参数化 SQL 且限长 4 KiB）与连接池指标采集。

```go
a := atlas.New("my-service", database.Pillar())

dbm := database.Of(a)

// 默认连接
db, err := dbm.Default()

// 命名连接（如只读副本）
db, err := dbm.Get("readonly")

// 事务上下文透传：优先返回 ctx 中活跃事务，否则回退到 db
txDB := database.DB(ctx, db)
roDB := database.NamedDB(ctx, "readonly", db)
```

### 缓存

Redis 客户端，统一缓存接口（`Get` / `GetFound` / `GetOrLoad` / `Set` / `Del` / `Exists`），内置 `singleflight` 并发回源合并防击穿，支持 Redis 6+ ACL `username` 与 TLS 1.2+，内置分布式锁、自动 OTel 命令/Pipeline 追踪与连接池指标采集。

```go
a := atlas.New("my-service",
    cache.Pillar(),
    auth.Pillar(auth.WithSharedRedis()),           // 复用 cache 的 Redis 连接池
    ratelimit.Pillar(ratelimit.WithSharedRedis()), // 分布式限流
)

redis := cache.Of(a)
redis.Set(ctx, "key", "value", 5*time.Minute)
val, found, err := redis.GetFound(ctx, "key")      // 区分 key 不存在与缓存空字符串
val, err = redis.GetOrLoad(ctx, "hot", time.Minute, func(ctx context.Context) (string, error) {
    return loadFromDB(ctx)                         // singleflight 合并并发穿透回源
})

// 分布式锁
l := redis.NewLock("my-lock", 10*time.Second)
acquired, err := l.Acquire(ctx)
defer l.Release(ctx)
ok, err := l.Extend(ctx, 30*time.Second)  // 延长锁的 TTL
```

### 对象存储

一套接口，四家云厂商。切换后端只需改一行配置。支持多个命名存储实例。作为独立子模块按需安装（`go get github.com/shiliu-ai/go-atlas/pillar/storage`）。

| 驱动 | 提供商 |
|------|--------|
| `s3`  | AWS S3、MinIO 及所有 S3 兼容服务 |
| `cos` | 腾讯云 COS |
| `oss` | 阿里云 OSS |
| `tos` | 火山引擎 TOS |

```go
a := atlas.New("my-service", storage.Pillar())

stm := storage.Of(a)

// 默认存储
store, err := stm.Get("default")
err = store.Put(ctx, "path/to/file.png", reader, size, "image/png")
url, err := store.SignURL(ctx, "path/to/file.png", 15*time.Minute)

// 命名存储
store, err := stm.Get("backup")
```

### 短信（SMS）

统一短信发送接口，支持多服务商（腾讯云）；命名实例支持多租户/OEM 场景。作为独立子模块按需安装（`go get github.com/shiliu-ai/go-atlas/pillar/sms`）。

```go
a := atlas.New("my-service", sms.Pillar())

smsMgr := sms.Of(a)
s, err := smsMgr.Default()
err = s.Send(ctx, &sms.SendRequest{
    Phone:      "+8613800138000",
    TemplateID: "123456",
    Params:     []string{"1234", "5"},
})
```

### 服务间通信

为调用其他 Atlas 服务提供的类型化 HTTP 客户端。自动解包标准 `R{code, message, data}` 响应信封（含非 2xx 错误响应）、跨上游共享同一连接池、转发请求头（`Authorization`、`X-Request-ID`、`Accept-Language` 及 `WithForwardHeaders` 自定义头；低信任上游可设 `forward_auth: false` 禁止透传认证头），支持按服务配置超时/重试。

```go
a := atlas.New("my-service",
    httpclient.Pillar(),
    serviceclient.Pillar(),
)

svcm := serviceclient.Of(a)
userSvc := svcm.MustGet("user-service")

// 类型化调用——response.data 自动反序列化到目标结构
var user User
err := serviceclient.Get(ctx, userSvc, "/v1/users/123", &user)

// 带查询参数
var users []User
err := serviceclient.Get(ctx, userSvc, "/v1/users", &users,
    serviceclient.WithQuery(url.Values{"page": {"1"}, "size": {"20"}}),
)

// POST 带请求体
var created User
err := serviceclient.Post(ctx, userSvc, "/v1/users", createReq, &created)
```

### HTTP 客户端

生产级 HTTP 客户端，内置幂等重试、指数退避、`429`/`503` 的 RFC 9110 `Retry-After` 遵循、响应体大小上限（`max_response_body_bytes`，默认 10 MiB）、可选 Dial 阶段 SSRF 防护（`ssrf_guard: true` 或 `httpclient.WithSSRFGuard()`，在 DNS 解析后拦截私网/回环/云元数据 IMDS/CGNAT IP 及非 http(s) 协议与重定向绕过）、敏感 URL 脱敏日志/追踪、OTel 客户端 Span 与耗时指标，以及链路追踪传播。

```go
a := atlas.New("my-service", httpclient.Pillar())

hc := httpclient.Of(a)
resp, err := hc.Get(ctx, "https://api.example.com/data")
body := resp.String()

resp, err := hc.PostJSON(ctx, url, payload)
resp, err := hc.PutJSON(ctx, url, payload)
resp, err := hc.Delete(ctx, url)
```

### ID 生成

多种策略，适配不同场景（独立工具，无需 Pillar）：

```go
id.UUID()                       // "550e8400-e29b-41d4-a716-446655440000" (UUIDv4)
id.UUIDv7()                     // "0195a3f1-7c2a-7000-8b1e-..." (RFC 9562 时间有序)
id.NanoID()                     // "V1StGXR8_Z5jdHi6B-myT"
id.ShortID()                    // "0h7a8sK2x9pL3mN1"
id.NumericID()                  // 1711929600001230001

sf, _ := id.NewSnowflake(1)
sf.MustGenerate()               // 182439823049723904
```

### 结构化错误

基于错误码的错误体系，与 HTTP 状态码自然映射。支持 i18n 消息键。

```go
errors.New(errors.CodeNotFound, "用户不存在")
errors.NewT(errors.CodeNotFound, "error.user_not_found")  // i18n 键
errors.Wrap(errors.CodeInternal, "数据库查询失败", err)

// 预定义哨兵错误
errors.ErrNotFound          // 404
errors.ErrUnauthorized      // 401
errors.ErrBadRequest        // 400

// 流式 API
errors.ErrNotFound.WithMessage("用户不存在")
errors.ErrNotFound.WithMsgKey("error.user_not_found")
errors.ErrBadRequest.WithReason("CODE_EXPIRED")                    // 同码精确 errors.Is 匹配
errors.ErrBadRequest.WithDetails(map[string]any{"field": "email"}) // 自动写入 R.Data

// 在 handler 中使用
response.Fail(c, errors.CodeBadRequest, "邮箱格式不正确")
response.FailT(c, errors.CodeBadRequest, "error.invalid_email")  // i18n
response.Err(c, err)  // 自动识别 *errors.Error
```

### 请求校验

一步完成绑定与校验，返回本地化、脱敏后的可读提示（按 `json`/`form`/`uri` 标签报告字段名，不泄露 Go 结构体内部信息），并在 `R.Data` 中附带结构化 `[]validate.FieldError` 明细：

```go
type CreateUserReq struct {
    Email string `json:"email" binding:"required,email"`
    Name  string `json:"name"  binding:"required,min=2,max=50"`
}

var req CreateUserReq
if !validate.BindJSON(c, &req) {
    return // 错误响应已自动发送
}
```

### 统一响应格式

全 API 一致的 JSON 响应结构：

```go
response.OK(c, data)
// {"code": 0, "message": "ok", "data": {...}, "trace_id": "..."}

response.Fail(c, errors.CodeNotFound, "用户不存在")
// {"code": 404, "message": "用户不存在", "trace_id": "..."}

response.Err(c, err)        // 从 *errors.Error 推导响应
response.AbortErr(c, err)   // 同 Err 但中止中间件链

// Server-Sent Events 流式输出（自动解除 server.write_timeout 与反代缓冲）
sse, _ := response.NewSSE(c)
_ = sse.Send("token", gin.H{"delta": "hello"})
```

### 分页

类型安全的泛型 `pagination.Response[T]`，自动将 `nil` 切片归一化为 `[]`，避免 JSON 输出 `null`：

```go
authorized.GET("/users", func(c *gin.Context) {
    pg := pagination.FromContext(c)   // 自动绑定 ?page=1&size=20
    users, total := fetchUsers(pg.Offset(), pg.Size)
    response.OK(c, pagination.NewResponse(users, total, pg))
})
```

### 国际化 (i18n)

内置 i18n 支持，通过 `Accept-Language` 请求头自动检测语言环境。

```go
// 注册自定义翻译
bundle := a.I18nBundle()
bundle.Register(language.English, map[string]string{
    "error.user_not_found": "User not found",
})
bundle.Register(language.SimplifiedChinese, map[string]string{
    "error.user_not_found": "用户不存在",
})

// 在响应中使用 i18n
response.FailT(c, errors.CodeNotFound, "error.user_not_found")
```

### 加密

独立工具，无需 Pillar：

```go
// 密码哈希 (bcrypt)
hash, _ := crypto.HashPassword("secret")
ok := crypto.CheckPassword(hash, "secret")

// AES-GCM 加密
cipher, _ := crypto.NewAES(key)
encrypted, _ := cipher.EncryptString("敏感数据")
decrypted, _ := cipher.DecryptString(encrypted)
```

### OAuth2

```go
a := atlas.New("my-service", oauth.Pillar())

oauthMgr := oauth.Of(a)
github := oauthMgr.MustGet("github")
url := github.AuthCodeURL("state-token")
```

### 自定义配置

使用 `a.Unmarshal()` 从同一配置文件读取自定义配置段：

```go
type BusinessConfig struct {
    MaxItems int    `mapstructure:"max_items"`
    Region   string `mapstructure:"region"`
}

var bizCfg BusinessConfig
if err := a.Unmarshal("business", &bizCfg); err != nil {
    panic(err)
}
```

## 中间件

Atlas 默认注册以下中间件：

| 中间件 | 说明 |
|--------|------|
| **Recovery** | 捕获 panic，记录堆栈，返回 500 |
| **Request ID** | 生成或透传 `X-Request-ID` 请求头 |
| **I18n** | 从 `Accept-Language` 请求头检测语言环境 |
| **Logging** | 结构化请求日志，包含耗时、状态码、路径 |
| **CORS** | 可配置的跨域资源共享 |
| **Rate Limit** | 固定窗口限流器，自动输出 `X-RateLimit-*` 与 RFC 9110 `Retry-After` 头（本地内存或通过 `ratelimit.Pillar()` 接入 Redis 分布式限流，并支持路由级 `rl.Middleware(...)`） |
| **Max Body Bytes** | 可选请求体大小上限（全局 `server.max_body_bytes` 或路由级 `atlas.MaxBodyBytes(limit)`） |

实现 `PreMiddlewareProvider` 接口的 Pillar（如 telemetry）会挂载在 Recovery 之后、核心默认中间件之前，使访问日志自动携带 `trace_id`/`span_id`，且被限流/拒绝的请求也能纳入 HTTP 指标。实现 `MiddlewareProvider` 接口的 Pillar（如 serviceclient）会自动注入在核心默认中间件与用户自定义中间件之间。

日志系统上下文感知——Trace ID 和 Request ID 自动贯穿整条链路。

使用 `WithoutDefaultMiddleware()` 可禁用所有默认中间件，使用 `WithMiddleware(...)` 可添加自定义中间件。

## 可观测性

注册 telemetry Pillar 即可启用统一的 OpenTelemetry 链路追踪与指标：

```go
a := atlas.New("my-service", telemetry.Pillar())

t := telemetry.Of(a)
tracer := t.Tracer("billing")
meter  := t.Meter("billing")
```

一个 Pillar、一份 `Resource`、一条 OTLP 连接。Tracing 与 metrics 同步发射，histogram bucket 携带当前活跃 span 的 `trace_id`（exemplar），在 Grafana 上可以从 P99 毛刺一键跳到具体的慢请求 trace。

```yaml
telemetry:
  enabled: true
  resource:
    environment: "production"
  otlp:
    enabled: true
    endpoint: "localhost:4318"
    protocol: "http"
    insecure: true
  prometheus:
    enabled: true
    path: "/metrics"
  traces:
    enabled: true
    sample_rate: 1.0
  metrics:
    enabled: true
    runtime: true
    http: true
    cardinality_limit: 2000
    exemplars: true
```

HTTP RED 指标遵循 OTel semconv 命名（`http.server.request.duration`、`http.server.active_requests`），`http.route` 标签取自 gin 的模板路径，天然低基数。全链路追踪与指标同时覆盖出站 HTTP（`httpclient` / `serviceclient`）、GORM SQL 查询与数据库连接池（`database`）、Redis 命令/Pipeline 与连接池状态（`cache`）、对象存储 / 短信 / 邮件 / OAuth2 令牌交换（`storage` / `sms` / `email` / `oauth`）以及定时任务根 Span 与耗时指标（`scheduler`），每个 API 响应都携带 `trace_id` 用于端到端排查。

扩展点（自定义 View、额外 Resource 属性、共享 Prometheus registry、可选关闭 OTel 全局注册）详见 [`pillar/telemetry/README.md`](pillar/telemetry/README.md)。

## 示例

完整可运行示例见 [example/main.go](example/main.go)，涵盖认证、分页、服务间调用、代理转发和 ID 生成。

## 许可证

MIT
