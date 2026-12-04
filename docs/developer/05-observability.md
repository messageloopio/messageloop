# 可观测性指南

## 1. 概述

MessageLoop 服务器在进程内提供三类可观测性出口：

- **管理面 HTTP 服务器**：监听 `server.http.addr`（默认 `127.0.0.1:8080`，为空时回退到该值，见[《配置参考》](02-configuration.md)的 server 节），只挂载两个端点：
  - `GET /health` —— 健康检查，返回 JSON 状态；
  - `GET /metrics` —— Prometheus 指标，文本格式。
- **结构化日志**：由 lynx 框架输出（日志后端为 zap），核心包通过 `github.com/lynxland/x/log` 写入带上下文的键值对日志。
- **客户端可见的断连码（disconnect codes）**：连接被服务端关闭时，传输层把数值代码与原因文本交给客户端（见[《客户端协议参考》](../protocol.md)），是客户端侧可观测性的主要来源。

管理面 HTTP 服务器与面向客户端的监听器相互独立，不承载任何业务流量。

## 2. 健康检查

端点：`GET /health`（internal/runtime/health.go 的 `Node.HealthHandler`，由 cmd/server/main.go 挂载）。

响应为 JSON，始终包含三个字段：

| 字段 | 取值 | 含义 |
| --- | --- | --- |
| `status` | `ok` / `not ready` | 整体状态；任一子检查失败即为 `not ready` |
| `broker` | `ready` / `not ready` / `not applicable` | broker 就绪状态。内存 broker 与 Redis broker 均实现 `Ready()`，订阅建立后关闭；broker 未就绪时健康检查返回 503 |
| `redis` | `ok` / `unreachable` / `not applicable` | 集群模式下对 broker 的 Redis 连通性探测结果；未注入探针（非集群）时为 `not applicable` |

状态码语义：

- **200**：全部检查通过；
- **503**（`Service Unavailable`）：broker 尚未就绪，或集群模式下 Redis 连通性探测失败。

细节：

- 集群模式下，broker 的 `Ping` 会被注入为健康检查探针（`node.SetHealthCheck`）；每次探测受 `healthCheckTimeout`（2 秒）约束，Redis 黑洞等故障不会让端点无限挂起；
- 健康检查不区分就绪（readiness）与存活（liveness），单一端点同时承担两种语义；
- 配置了 `server.http.auth_token` 时，本端点要求 `Authorization: Bearer <token>`；
- 响应 `Content-Type` 为 `application/json`。

示例：

```bash
curl -s http://127.0.0.1:8080/health
```

单机 + 内存 broker 的典型响应：

```json
{"status":"ok","broker":"ready","redis":"not applicable"}
```

集群模式（Redis broker 正常）的典型响应：

```json
{"status":"ok","broker":"ready","redis":"ok"}
```

## 3. 指标

端点：`GET /metrics`，由 `promhttp.HandlerFor` 暴露，Prometheus 文本格式。

采集范围说明（cmd/server/main.go）：

- 指标注册在进程内新建的 `prometheus.NewRegistry()` 上：除 `messageloop` 指标外，还注册了 Go runtime 与 process 默认采集器，因此 `/metrics` 同时暴露 `go_*`、`process_*` 系列指标；
- `node.SetMetrics(metrics)` 后，`Node` 与 `Hub` 在运行路径中更新指标；集群模式下指标对象同时注入 Redis 命令总线与投影修复器；
- `messageloop_*` 指标以 `messageloop` 为命名空间；**cluster 启用且配置 `node_id` 时，指标自动带 `node_id` 标签**（`prometheus.WrapRegistererWith`）；`messageloop_connections_total` 另带 `transport` 标签（`ws`/`grpc`/`quic`/`kcp`）；其余语义标签见各表。

快速查看示例：

```bash
curl -s http://127.0.0.1:8080/metrics | grep '^messageloop_'
```

### 3.1 连接与订阅

| 指标名 | 类型 | 标签 | 含义 |
| --- | --- | --- | --- |
| `messageloop_connections_total` | gauge | `transport`（`ws`/`grpc`/`quic`/`kcp`） | 当前活跃客户端连接数。`Node.AddClient` 成功后按连接来源 +1，会话关闭时 -1 |
| `messageloop_subscriptions_total` | gauge | 无 | 当前活跃频道订阅数（含通配订阅）。订阅/退订时增减，会话恢复（resume）路径同样维护 |
| `messageloop_active_channels` | gauge | 无 | 当前至少有一个订阅者的频道数。频道首个订阅者加入时 +1，最后一名退出时 -1 |

### 3.2 发布与投递

| 指标名 | 类型 | 标签 | 含义 |
| --- | --- | --- | --- |
| `messageloop_messages_published_total` | counter | 无 | 发布成功累计数。`Node.Publish` 与 `Node.PublishTransient`（occupancy 事件等）成功时 +1 |
| `messageloop_messages_delivered_total` | counter | 无 | 实时投递给订阅者成功累计数（hub 广播路径）。不计入历史恢复（recovery）投递，仅统计实时广播 |
| `messageloop_delivery_failures_total` | counter | 无 | 投递失败累计数（死信）。广播时 `Send` 返回错误即 +1；occupancy 事件扇出失败同样计数 |
| `messageloop_live_drop_total` | counter | 无 | LiveBus 实时投递丢失累计数：live publication 的稠密 seq 相对投递基线前跳时，按跳过的条数累加（go-redis 缓冲满时静默丢弃的 publication 由此被计数）；legacy（Seq==0）与重连基线重置后的首条不计。投递受压（worker 队列满）时被非阻塞丢弃的 occupancy 事件同样按条累加——两类丢弃互不重叠，无双计 |
| `messageloop_live_degraded_channels` | gauge | 无 | 当前处于降级状态的频道数：频道因 occupancy 投递队列满被丢、或检出 publication 稠密 seq 跳变（缓冲溢出证据）时置位；该频道下一次成功入队时清除；pub/sub 重连时整体清空 |

**缓冲满语义**：投递 worker 队列（16 workers × 256 深）满时，occupancy 事件优先被非阻塞丢弃——计数 + Warn 日志 + 频道降级标记，状态由下一 occupancy 快照/事件自愈；publication 保持阻塞发送（反压到消费循环），最终由 go-redis 1024 缓冲溢出兜底并经 seq 跳变检测计数。降级标记仅用于指标与日志，不反向影响 Interest 或发布判定。

### 3.3 时长直方图

| 指标名 | 类型 | 标签 | 含义 |
| --- | --- | --- | --- |
| `messageloop_message_publish_duration_seconds` | histogram | 无 | 发布耗时，覆盖 `Publish` 与 `PublishTransient` 两条路径；桶为 Prometheus 默认桶 |
| `messageloop_rpc_duration_seconds` | histogram | 无 | RPC 请求处理耗时（代理往返），即客户端发起 RPC 到收到代理响应的时长；桶为默认桶 |

### 3.4 集群指标

仅在集群模式（Redis 控制面）下会被更新，非集群部署时恒为 0：

| 指标名 | 类型 | 标签 | 含义 |
| --- | --- | --- | --- |
| `messageloop_cluster_command_dedupe_hits_total` | counter | 无 | 集群命令去重命中次数（pkg/redisbroker/cluster_command_bus.go） |
| `messageloop_cluster_command_timeouts_total` | counter | 无 | 集群命令等待应答超时次数（同一文件） |
| `messageloop_cluster_command_unknown_final_state_total` | counter | 无 | 集群命令进入 `unknown_final_state` 的次数（同一文件） |
| `messageloop_cluster_command_hmac_reject_total` | counter | `reason`（`missing`/`bad`/`skew`/`id`） | 集群命令信封被 HMAC 校验拒绝的次数，按原因分类 |
| `messageloop_cluster_node_lease_renew_failures_total` | counter | 无 | 节点租约续期失败次数（internal/runtime/cluster_state.go） |
| `messageloop_cluster_projection_repairs_total` | counter | 无 | 投影修复成功的轮次（internal/runtime/cluster_repair.go） |
| `messageloop_cluster_projection_repair_failures_total` | counter | 无 | 投影修复失败的轮次（同一文件） |
| `messageloop_bind_fenced_total` | counter | 无 | 会话绑定/接管被 fencing 淘汰的次数：首登 CAS(nil) 抢权失败 + takeover CAS claim 失败 |
| `messageloop_bind_refresh_fail_total` | counter | 无 | 同 fence 续约被判 fenced 的次数：directory fencing 不符、directory version 更新、续约 CAS 失败三处 |
| `messageloop_evict_lag` | histogram | 无 | takeover 命令发往远端旧主的往返时延（秒），仅真实发往远端旧主时观测；桶为默认桶 |
| `messageloop_session_dual_activation_seconds` | histogram | 无 | takeover 重叠窗口时长（秒）：从接管 CAS 赢到 takeover 分支收尾，目标 0；无远端旧主时不观测；桶为默认桶 |

### 3.5 行为指标

| 指标名 | 类型 | 标签 | 含义 |
| --- | --- | --- | --- |
| `messageloop_channel_policy_transient_forced_total` | counter | 无 | 客户端发布因频道策略（`transient_only` / `history=false`）被强制转为瞬时投递的次数 |
| `messageloop_recovery_total` | counter | `path`（`connect`/`subscribe`）、`result`（`ok`/`truncated`/`failed`/`skipped`/`epoch_reset`） | 频道恢复尝试次数，按路径与结果分类（internal/runtime/recover.go） |
| `messageloop_recovery_publications` | histogram | `path` | 每次频道恢复交付的 publication 条数；桶为计数刻度 `[1..1000]`，不是时长刻度 |
| `messageloop_recovery_truncated_total` | counter | `path` | 命中上限（请求级配额或策略 `recover_limit`）被截断的频道恢复次数 |
| `messageloop_recovery_gap_total` | counter | `reason`（`head_trimmed`/`empty_expired`） | 恢复过程中观测到历史空洞的频道恢复次数 |
| `messageloop_live_gap_notice_total` | counter | `reason`（`middle`/`replay_truncated`） | catch-up 检出空洞后扇出给本节点订阅者的 gap 通知次数（pkg/redisbroker/pubsub.go） |
| `messageloop_heartbeat_idle_disconnects_total` | counter | 无 | 心跳以 3511 断开的连接数：idle 超时或服务端 ping 未应答（internal/session/heartbeat.go，一次性 CAS 保证只计一次） |
| `messageloop_server_api_user_fanout` | histogram | `op`（`publish`/`disconnect`/`subscribe`/`unsubscribe`） | 按 user 定向的 Server API 操作一次扇出的 session 数；桶为计数刻度 `[1..1000]`（internal/serverapi/api_handler.go） |
| `messageloop_server_api_auth_requests_total` | counter | `verifier`（`static`/`insecure`/`proxy`）、`key_id`、`result`（`allow`/`deny`） | Server API 认证尝试按验证通道与身份归因计数；只携带 key_id（无法归因时 `unknown`），永不含凭证明文（internal/serverapi/auth.go） |
| `messageloop_server_api_rpc_total` | counter | `method`（gRPC 全方法名）、`key_id`、`result`（`denied`/`ok`/`error`） | Server API RPC 按调用方身份归因计数：`denied` 为认证层拒绝（未进 handler），`ok`/`error` 为 handler 结果（internal/serverapi/auth.go） |
| `messageloop_survey_client_total` | counter | `result`（`ok` 或顶层错误码，如 `SURVEY_DISABLED`/`PERMISSION_DENIED`/`NAMESPACE_MISMATCH`/`SURVEY_TOO_MANY_SUBSCRIBERS`/`RATE_LIMITED`） | 客户端发起的 Survey 按结果计数（internal/session/client.go） |
| `messageloop_presence_publish_failures_total` | counter | 无 | presence join/leave 伴生频道（`ch/__presence`）发布失败累计 |
| `messageloop_presence_failures_total` | counter | `op`（`deliver`/`store`/`companion`/`emit`/`gen`） | presence 按操作分类的失败次数：`deliver` 事件投递失败、`store` presence 存储读写失败、`companion` 伴生发布失败、`emit` LiveBus occupancy 事件发布失败、`gen` occupancy generation 签发失败 |
| `messageloop_occupancy_gen_discard_total` | counter | 无 | 迟到 occupancy 事件丢弃次数：该 (channel, session) 已应用过同等或更新的 generation |

### 3.6 服务发现 proxy 指标

仅在配置了 service 型 proxy 后端（v1.1，registry 服务发现）时更新，全部按 registry 服务名 `service` 标注（internal/metrics/metrics.go，注入走 Node → ServiceProxy 的 SetMetrics 可选接口；运维语义见[《部署指南》](../deployment.md#service-discovery-registry-backed-proxies)）：

| 指标名 | 类型 | 标签 | 含义 |
| --- | --- | --- | --- |
| `messageloop_proxy_service_instances` | gauge | `service` | 最近一次 resolver 快照中的健康实例数，含 0（服务无实例时显式落 0，不是缺指标） |
| `messageloop_proxy_service_no_instance_total` | counter | `service` | 因服务无健康实例而被拒的请求数（客户端可见 `PROXY_ERROR`）；伴随一条 WARN 日志。持续增长且 gauge 为 0 即后端全灭 |
| `messageloop_proxy_service_key_fallback_total` | counter | `service` | `metadata:<name>` 路由 key 取不到（缺失或空串）而回退到 channel 的 RPC 次数（仅键策略）；持续增长通常意味着上游没有写入该 metadata 字段 |
| `messageloop_proxy_service_membership_events_total` | counter | `service`、`event`（`join`/`leave`） | 连接池边界的实例进出事件：`join` = 首次向该实例建连，`leave` = 实例离开快照后连接池剪除；每次事件伴随一条 Info 日志（实例 ID + endpoint） |

## 4. 日志

### 4.1 日志框架与级别

- 日志由 lynx 框架管理，后端为 zap（cmd/server/main.go）；
- 命令行参数 `--log-level` 控制日志级别，默认 `info`；
- 核心包使用 `github.com/lynxland/x/log` 输出结构化键值对日志；WebSocket 处理器会把 `client_id` 注入日志上下文（pkg/transport/ws/handler.go），单条连接的生命周期日志可据此串联。

### 4.2 常见日志事件

| 场景 | 日志语句（级别） | 位置 |
| --- | --- | --- |
| WebSocket 监听启动/停止 | `starting websocket server` / `stopping websocket server`（Info，含 `addr`） | pkg/transport/ws/server.go |
| gRPC 监听启动/停止 | `starting gRPC server` / `stopping gRPC server`（Info，含 `name`、`addr`） | pkg/transport/grpc/server.go |
| WebSocket 升级失败 | `websocket upgrade error`（Error） | pkg/transport/ws/handler.go |
| 客户端会话创建失败 | `create client error`（Error） | pkg/transport/ws/handler.go |
| WebSocket 正常关闭 | `websocket closed normally`（Info） | pkg/transport/ws/handler.go |
| WebSocket 读错误（非正常关闭） | `websocket read error`（Error） | pkg/transport/ws/handler.go |
| 帧解码失败 | `decode client message error`（Error） | pkg/transport/ws/handler.go |
| 消息处理错误（含 Disconnect 码语义） | `handle message error`（Error） | pkg/transport/ws/handler.go |
| 入站消息（调试） | `handling message`（Debug） | internal/session/client.go |
| 出站消息（调试） | `sending message`（Debug） | internal/session/session.go |
| 广播投递失败 | `send publication error`（Error） | internal/session/hub.go |
| RPC 超时 | `RPC request timeout`（Warn，含 `channel`、`method`、`timeout`、`duration`） | internal/session/client.go |
| 代理错误 | `RPC proxy error`（Warn） | internal/session/client.go |
| 调查请求发送失败/超时 | `failed to send survey request` / `survey request send timed out`（Warn） | internal/runtime/node.go |
| 调查注册表满载 | `survey registry full, rejecting survey registration`（Warn） | internal/runtime/node.go |
| 集群：Redis Pub/Sub 断线重连 | `redis pubsub disconnected, retrying`（Warn） | pkg/redisbroker/pubsub.go |
| 集群：节点租约续期失败 | `cluster node lease renewal failed`（Warn，失败连续时升级为 Error，含 `node_id`、`incarnation_id`） | internal/runtime/cluster_state.go |
| 集群：命令应答超时 | `cluster command timed out waiting for reply`（Warn） | pkg/redisbroker/cluster_command_bus.go |
| 集群：命令进入未知终态 | `cluster command entered unknown final state`（Warn） | pkg/redisbroker/cluster_command_bus.go |
| 集群：修复循环失败 | `cluster repair failed`（Warn） | internal/runtime/cluster_repair.go |
| 关停排空超时 | `shutdown: timed out draining client connections`（Warn） | internal/runtime/node.go |
| Server API 调用 | `server side API Publish/Disconnect/Subscribe/...`（Info） | internal/serverapi/api_handler.go |
| 服务发现 proxy：实例进出 | `service proxy membership event`（Info，含 `service`、`event`、`instance`、`endpoint`） | internal/proxy/service.go |
| 服务发现 proxy：无健康实例 | `service proxy has no healthy instance`（Warn，含 `service`） | internal/proxy/service.go |

观察建议：以 Debug 级别运行可获得完整的消息收发轨迹，但消息体全文会进入日志（含 payload），生产环境仅在排查时临时开启。

## 5. 断连码参考

`Disconnect` 是携带 `Code` 与 `Reason` 的结构体并实现 `error` 接口（internal/wire/disconnect.go）：核心代码以返回错误的方式表达"应断开此连接"，`Session.HandleMessage` 用 `errors.As` 识别后关闭连接，传输层把 Code 与 Reason 交给客户端（WebSocket 用 close 帧的 code/reason；gRPC 流先投递 `DISCONNECT_ERROR` 错误信封，数值码编码在信封 metadata 的 `disconnect_code` 条目中）。`Code` 为 0 表示正常关闭（WebSocket 端映射为 1000）。

下表列出全部内置断连码。"服务端是否触发"标注该码当前在源码中是否有实际触发点：

| Code | 名称 | Reason | 含义 | 服务端触发 | 客户端建议处理 |
| --- | --- | --- | --- | --- | --- |
| 3000 | `DisconnectConnectionClosed` | `connection closed` | 连接关闭且无服务端建议：可能是干净断开，也可能网络中断，服务端无法区分 | 是 | 按需重连；如反复出现，先排查网络稳定性 |
| 3500 | `DisconnectInvalidToken` | `invalid token` | token 无效、`require_auth` 下未携带 token、命名空间无法解析或跨命名空间 resume | 是 | 修复/刷新 token 后重连；不要无限重试 |
| 3501 | `DisconnectBadRequest` | `bad request` | 协议帧格式错误（如已鉴权再发 Connect） | 是 | 检查 SDK 版本与协议兼容性，属客户端 bug |
| 3502 | `DisconnectStale` | `stale` | 会话 fencing 失效：集群租约被其他节点抢占、恢复/接管失败回滚、或写路径检出本附件已陈旧 | 是（集群接管/恢复） | 携带 `SessionId` 重连到任意节点 |
| 3503 | `DisconnectForceNoReconnect` | `force disconnect` | 服务端要求不要重连（如关停排空） | 是 | 停止重连，等待外部恢复信号 |
| 3504 | `DisconnectConnectionLimit` | `connection limit` | 超过每用户连接数上限（`limits.max_connections_per_user`） | 是 | 先断开该用户的旧连接；检查客户端是否泄漏连接 |
| 3505 | `DisconnectChannelLimit` | `channel limit` | 超过每客户端订阅数上限（`limits.max_subscriptions_per_client`） | 是 | 收敛订阅数；检查订阅清理逻辑 |
| 3506 | `DisconnectInappropriateProtocol` | `inappropriate protocol` | 传输无法承载的数据 | 否（保留定义） | 频道数据格式与客户端编码不匹配，属集成错误 |
| 3507 | `DisconnectPermissionDenied` | `permission denied` | 权限不足 | 否（保留定义） | 检查 token 权限与授权规则 |
| 3508 | `DisconnectNotAvailable` | `not available` | 服务端无法处理该消息类型 | 否（保留定义） | 检查客户端使用的消息类型是否被支持 |
| 3509 | `DisconnectTooManyErrors` | `too many errors` | 客户端产生过多错误 | 否（保留定义） | 修复客户端侧持续报错的根本原因 |
| 3511 | `DisconnectIdleTimeout` | `idle timeout` | 心跳检测到超时未活动（`server.heartbeat.idle_timeout`，默认 300 秒） | 是 | 定期发送 Ping 保活（见[《客户端协议参考》](../protocol.md)的心跳小节） |
| 3512 | `DisconnectSlowConsumer` | `slow consumer` | 客户端消费速度跟不上，写失败或写队列满触发 | 是 | 加快消费；客户端能力与频道吞吐不匹配 |
| 3513 | `DisconnectInternal` | `internal error` | connect 路径内部错误（如集群状态同步失败），连接被强制关闭 | 是 | 不要在同一连接上重试；检查服务端日志与集群/Redis 状态后重新连接 |
| 3514 | `DisconnectUnsupportedVersion` | `unsupported version` | Connect 携带的协议版本低于服务端版本门（internal/wire/version.go） | 是 | 升级 SDK 到与服务端兼容的版本 |

说明：

- 3510 在代码中未定义；
- 收到 35xx 终态码时，除 3503 外均可在修正根因后重连；重连策略与错误展示的协议细节见 [../protocol.md](../protocol.md) 的 Error Codes 与 Disconnect Codes 章节；
- 服务端只有 3511 一个按码断连指标：`messageloop_heartbeat_idle_disconnects_total`（§3.5）。其余码的断连统计需要从客户端侧聚合断连事件（SDK 在收到断开通知时可上报，见[《Go SDK 指南》](07-sdk-go.md)、[《TypeScript SDK 指南》](08-sdk-ts.md)）。

## 6. 监控建议

### 6.1 关键告警项

| 告警项 | 依据指标/信号 | 建议阈值与说明 |
| --- | --- | --- |
| 连接数骤降 | `messageloop_connections_total` | 单节点 5 分钟内下降超过 50% 或归零：大概率是节点崩溃、网络分区或关停；配合该节点的 `/health` 与进程监控判定 |
| 投递失败率上升 | `messageloop_delivery_failures_total` 与 `messageloop_messages_delivered_total` 的速率比 | 比率持续 > 1%：慢消费者或传输写失败（参见日志 `send publication error`） |
| RPC 延迟劣化 | `messageloop_rpc_duration_seconds` 的 P99（`histogram_quantile`） | 与 `server.rpc_timeout`（默认 30s）对比；P99 接近超时值即应告警，同时观察 `RPC request timeout` 日志 |
| 发布延迟劣化 | `messageloop_message_publish_duration_seconds` 的 P99 | 内存 broker 下应远小于毫秒级；偏高说明广播扇出大或订阅者写阻塞 |
| 集群节点离线 | 外部探测：每个节点的 `/health`；集群节点数与租约状态见[《分布式集群指南》](04-cluster.md) | 节点 `/health` 连续 N 次 503 即告警；注意非集群模式下 `/health` 不探测 Redis，`redis` 字段为 `not applicable` |
| 集群命令健康 | `messageloop_cluster_command_timeouts_total`、`messageloop_cluster_command_unknown_final_state_total` | 两者速率 > 0 即排查：Redis 延迟、命令总线故障、节点租约丢失 |
| 节点租约续期失败 | `messageloop_cluster_node_lease_renew_failures_total` | 速率 > 0 即排查该节点到 Redis 的网络；持续失败意味着节点即将从集群视图消失 |
| 投影修复失败 | `messageloop_cluster_projection_repair_failures_total` | 速率 > 0 即告警：查询投影与真实状态不一致的风险 |
| 心跳超时断连 | `messageloop_heartbeat_idle_disconnects_total`（§3.5） | 速率 > 0 即排查：客户端未按时 Ping，或服务端 ping 未应答（配合 `ping_interval`/`ping_timeout` 配置）；辅以日志与客户端侧 3511 断连码计数 |

### 6.2 生产注意事项

- **绑定地址与鉴权**：`server.http.addr` 默认为 `127.0.0.1:8080`，仅暴露 `/health` 与 `/metrics`。该 HTTP 面默认无鉴权——绑定到非回环地址时必须置于私有网络或防火墙之后，或配置 `server.http.auth_token` 启用 Bearer 鉴权（未配置 token 且绑定非回环地址会被 Validate 拒绝启动，G5 fail-closed，参见 [../deployment.md](../deployment.md)）；
- **抓取间隔**：推荐 10–15 秒，不小于 5 秒。直方图桶为 Prometheus 默认桶，P99 类告警需要足够的历史样本；
- **registry 已注册 Go runtime / process 采集器**：`/metrics` 自带 `go_*`、`process_*` 系列指标（GC、协程数、内存等），无需外部 exporter；如需 pprof 剖析接口再另行挂载 `net/http/pprof`；
- **多节点部署**：每节点独立暴露指标；cluster 启用且配置 `node_id` 时，`messageloop_*` 指标自动带 `node_id` 标签（见 §3），可直接按该标签聚合与告警；未启用 cluster 时按实例标签区分。集群相关指标只在集群模式下有意义（见 §3.4）；
- 健康检查探针的 Redis 探测超时固定为 2 秒，请勿把 `/health` 用作 Redis 延迟的监控手段。

## 7. 故障排查指引

| 症状 | 检查步骤 | 可能根因 |
| --- | --- | --- |
| 客户端频繁断连 | 1) 客户端侧记录断连码（§5）；2) 以 Debug 级别查服务端日志；3) 检查 `messageloop_connections_total` 是否抖动 | 3511 心跳超时（客户端未 Ping）；3512 慢消费者（频道吞吐超客户端消费能力）；3504/3505 连接/订阅超限；3500 token 失效或 `require_auth`/命名空间配置问题；3514 SDK 协议版本过旧 |
| RPC 超时 | 1) 查 `messageloop_rpc_duration_seconds` P99 与 `RPC request timeout` 日志；2) 核对 `server.rpc_timeout` 与各代理 `proxy[].timeout`（三层超时见[《架构指南》](01-architecture.md)与[《配置参考》](02-configuration.md)）；3) 直接调用代理后端测量延迟 | 代理后端变慢或不可达；超时配置过短；路由未命中（此时表现为 `NO_PROXY` 软失败而非超时） |
| 集群不生效 | 1) 核对 `cluster.enabled`、`cluster.node_id`、`broker.type=redis`（集群要求 Redis broker，配置校验见[《配置参考》](02-configuration.md)）；2) 查 `messageloop_cluster_command_timeouts_total` 与 `cluster node lease renewal failed` 日志；3) 调 `/health` 看 `redis` 字段；4) 确认各节点 `node_id` 唯一、HMAC 密钥一致 | Redis 不可达/延迟高；`node_id` 冲突导致租约抖动；HMAC 密钥不一致（`cluster_command_hmac_reject_total` 上升）；命令总线故障（见[《分布式集群指南》](04-cluster.md) 与[《部署指南》](../deployment.md) 的多节点章节） |
| 消息丢失或延迟 | 1) 对比 `messageloop_messages_published_total` 与 `messageloop_messages_delivered_total` 速率；2) 查 `messageloop_delivery_failures_total` 与 `send publication error` 日志；3) 检查 `messageloop_active_channels` 是否符合预期；4) 看 `messageloop_live_drop_total` / `live_degraded_channels` 是否上升 | 慢消费者写阻塞（3512）；订阅未建立（查 `messageloop_subscriptions_total`）；pub/sub 缓冲溢出（见 §3.2 缓冲满语义）；通配订阅匹配问题（见[《架构指南》](01-architecture.md)的 topic matcher 章节） |
| `/health` 返回 503 | 1) 读响应体：`broker` 字段为 `not ready` 还是 `redis` 字段为 `unreachable`；2) 前者等 broker 就绪（启动早期正常），后者检查 Redis 连通性 | 启动阶段 broker 未就绪；集群模式下 Redis 不可达（探测 2 秒超时） |
| Server API 或监控端无响应 | 1) 确认 `server.http.addr` 端口可达（默认 `127.0.0.1:8080`，仅回环）；2) 配置了 `server.http.auth_token` 时确认请求带了正确的 Bearer 头；3) 确认与客户端监听端口区分开（见 [../deployment.md](../deployment.md) 的 Listener Model） | 端口未绑定或绑定到回环导致外部不可达；401（token 缺失/错误）；进程崩溃（配合 `messageloop_connections_total` 归零确认） |
