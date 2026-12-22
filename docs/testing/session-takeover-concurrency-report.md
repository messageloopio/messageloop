# MessageLoop — Session Takeover Concurrency & Fencing Verification

日期：2026-12-22

结论：实际测试确认存在 4 个稳定复现的 takeover/fencing 语义问题；未发现 Go race-detector 数据竞争。本任务只保留复现测试和证据，不修改生产语义。

## A. 环境与版本

- 分支：`main`
- Commit：`0c008db84fe4db1403c8606eee979cb236df78d7`
- 描述：`v1.4.0-rc.2-17-g0c008db`
- Go：`go1.26.5 windows/amd64`
- 操作系统：Windows 11 专业版 `10.0.26300`，64 位
- Docker：`29.10.1`
- Redis：`7.4.12`（`redis:7-alpine`）
- 开始前工作区：干净，位于上述 commit
- 结束时工作区：包含本报告、两个测试文件、两份日志和 `internal/session/session.go` 的测试观察钩子

Redis 使用两个隔离容器：

| 容器 | 地址 | 用途 |
|---|---|---|
| `messageloop-takeover-redis` | `127.0.0.1:6380` | 新增测试和环境变量驱动的集成测试 |
| `messageloop-full-redis` | `127.0.0.1:6379` | 兼容仓库中硬编码 `127.0.0.1:6379` 的既有测试 |

执行命令：

```powershell
$env:MESSAGELOOP_TEST_REDIS_ADDR='127.0.0.1:6380'
$env:MESSAGELOOP_TEST_REDIS_REQUIRED='1'
go test -race ./internal/runtime ./pkg/redisbroker -run '^TestTakeoverRace_|^TestRedisPublishScript_PartialFailureRetainsIncrement$' -count=1 -v

$env:MESSAGELOOP_TEST_REDIS_ADDR='127.0.0.1:6380'
$env:MESSAGELOOP_TEST_REDIS_REQUIRED='1'
go test ./...
```

输出：

- Race 定向测试：`docs/testing/session-takeover-concurrency-race.log`
- 全量测试：`docs/testing/session-takeover-concurrency-full-test.log`

全量测试中仅 `internal/runtime` 失败，失败项为 4 个有意保留的复现测试；其余包全部通过。定向 race 测试命令同样因这 4 个复现失败而返回非零，但没有 `WARNING: DATA RACE` 或 panic。

## B. 实际代码调用链

### B.1 Takeover / Lease CAS / Fence

测试从 Node B 发起带旧 Session ID 的真实连接，而不是直接调用内部 CAS：

```text
Node B connect
  -> Session.HandleMessage                          internal/session/client.go:199
  -> remote resume path
  -> Node.resumeRemoteSession                       internal/runtime/cluster_resume.go:32
  -> SessionDirectory.CompareAndSwapSessionLease    internal/runtime/cluster_resume.go:97
  -> Node.requestSessionTakeover                    internal/runtime/cluster_resume.go:177
  -> cluster command bus
  -> Node.handleClusterTakeoverCommand              internal/runtime/cluster_commands.go:296
  -> Session.Fence                                  internal/session/session.go:367
```

`Session.Fence` 将本地 session 置为 closed、停止 writer、移除本地订阅并关闭 attachment transport。该函数没有取消已经进入 handler 的业务 context，也没有撤销已经提交的 broker 副作用。

### B.2 Persistent Publish

```text
Session.HandleMessage
  -> Session.handlePublish                           internal/session/client.go:1127
  -> proxy PublishAcl                                internal/session/client.go:1196
  -> Node.Publish                                    internal/runtime/node.go:726
  -> RedisBroker.Publish                             pkg/redisbroker/redis.go:368
  -> publishScript                                   pkg/redisbroker/redis.go:351
  -> INCR / XADD / PEXPIRE / PUBLISH                 pkg/redisbroker/redis.go:352
  -> Session.Send / enqueueBytes                     internal/session/client.go:169
```

测试的发布屏障位于真实 `handlePublish` 内的 proxy ACL 调用，屏障之后仍会走完整 `Node.Publish`、Lua、Redis Stream、Pub/Sub 和 ACK 发送路径。

### B.3 Transient Publish

```text
Session.HandleMessage
  -> Session.handlePublish                           internal/session/client.go:1127
  -> proxy PublishAcl                                internal/session/client.go:1196
  -> Node.PublishTransient                           internal/runtime/node.go:755
  -> RedisBroker.PublishTransient                    pkg/redisbroker/redis.go:478
  -> Redis PUBLISH                                   pkg/redisbroker/redis.go:500
```

### B.4 RPC

```text
Session.HandleRPC
  -> Session.handleRPC                               internal/session/runtime.go:319
  -> context.WithTimeout                             internal/session/client.go:1017
  -> Node.ProxyRPC                                   internal/runtime/node.go:864
  -> proxy.RPC                                       internal/runtime/node.go:869
  -> Session.Send / enqueueBytes                     internal/session/client.go:169
```

`Fence` 不传播到该 handler 创建的 `rpcCtx`。可取消 proxy 的测试在 takeover 完成后显式释放屏障，以验证 context 是否已被 takeover 取消。

### B.5 Broadcast / Transport Write

```text
RedisBroker publication handler
  -> Node publication handler                        internal/runtime/node.go:248
  -> Hub.BroadcastPublication                        internal/session/hub.go:376
  -> Hub.BroadcastPublications                       internal/session/hub.go:389
  -> Session.sendFrame / enqueueBytes                internal/session/session.go:745
  -> Transport.Write                                test transport
  -> Hub.recordDeliveredOffsets                     internal/session/hub.go:691
```

测试覆盖三个阶段：

1. marshal 之后、send queue 入队之前；
2. frame 已被 send queue 接收、write 尚未确认；
3. `Transport.Write` 已进入且阻塞。

第 2 阶段需要观察“已入队但尚未写完”的边界。现有公开路径没有这个 seam，因此 `internal/session/session.go:73` 增加了默认 nil 的 `SetBroadcastEnqueueHookForTest`，并在 `internal/session/session.go:776` 调用。hook 未安装时不改变任何行为。它是本任务唯一的生产代码改动。

## C. 测试矩阵

| Test | Iterations | Passed | Failed | Result |
|---|---:|---:|---:|---|
| Publish Race：`TestTakeoverRace_OldSessionPublish` | 100 | 0 | 100 | 旧 owner 在 lease 已归 Node B 后写入 Stream |
| Transient Publish Race：`TestTakeoverRace_OldSessionPublishTransient` | 100 | 0 | 100 | 旧 owner 在 takeover 后发出 transient 消息 |
| RPC Cancellable：`TestTakeoverRace_OldSessionRPC_Cancellable` | 100 | 0 | 100 | takeover 不取消在途 RPC，外部副作用执行 |
| RPC Non-cancellable：`TestTakeoverRace_OldSessionRPC_NonCancelable` | 100 | 100 | 0 | 状态 C：副作用一次，旧 caller 收错误 |
| RPC Timeout Concurrent：`TestTakeoverRace_OldSessionRPC_TimeoutConcurrent` | 100 | 100 | 0 | timeout 取消 context，副作用为 0 |
| Broadcast In-flight Write：`TestTakeoverRace_OldSessionBroadcast_InFlightWrite` | 100 | 0 | 100 | Fence 后旧 transport 收到已开始写入的消息 |
| Broadcast Before Enqueue：`TestTakeoverRace_OldSessionBroadcast_BeforeEnqueue` | 100 | 100 | 0 | Fence 阻止旧 transport 收到消息 |
| Broadcast Already Enqueued：`TestTakeoverRace_OldSessionBroadcast_AlreadyEnqueued` | 100 | 100 | 0 | send queue close 使 pending frame 失败 |
| Redis Lua Partial Failure：`TestRedisPublishScript_PartialFailureRetainsIncrement` | 1 | 1 | 0 | XADD 失败后 INCR 保留，下一次 seq 为 3 |

测试拓扑见 `internal/runtime/session_takeover_concurrency_test.go:264`：两个真实 `runtime.Node`、真实 Redis broker、Redis session directory、lease CAS、cluster command bus、真实恢复/接管流程。fake 部分仅限测试 proxy 和 transport，用于确定性屏障，不替换 Redis 或 cluster 生产逻辑。

## D. 失败案例

### D.1 Persistent Publish：旧 owner 在 takeover 后写入 Redis Stream

复现步骤：

1. Node A 创建真实 session 并订阅 channel；
2. 旧 session 的 publish handler 进入 proxy ACL 屏障；
3. Node B 用同一 session ID 连接并完成 lease CAS 和 takeover；
4. 测试确认 lease 归属 Node B 的 NodeID 和 IncarnationID；
5. 释放旧 handler，让其继续调用 `Node.Publish`；
6. 检查 Redis Stream、seq、Node B transport 和旧 transport ACK。

第一轮定向 race 时间线：

```text
publishStart=2026-12-22T11:58:12.306646+08:00
takeoverStart=2026-12-22T11:58:12.306646+08:00
leaseCASAndTakeoverDone=2026-12-22T11:58:12.324613+08:00
handlerDone=2026-12-22T11:58:12.326613+08:00
streamLength=1
seq=1
newOwnerSeen=true
oldAckSeen=false
publishErr=session not attached
```

实际行为：

- lease owner 已经是 Node B；
- Node A 的旧 handler 仍成功执行 Redis Lua；
- Redis Stream 出现 1 条 entry，seq 为 1；
- Node B 观察到该 publication；
- 旧 transport 没有 `PublishAck`；
- handler 最终因发送 ACK 时 `session not attached` 返回错误。

预期差异：如果 lease ownership 是硬边界，旧 handler 应在持久化副作用之前被拒绝；当前拒绝发生在副作用之后、ACK 阶段。产生“已写入但旧 client 无确认”的不确定状态。测试中同一 logical session 的新旧 transport 未观察到同一条 entry 的重复投递；`duplicates=1` 字段表示新 owner 收到 1 条，不是两条重复。

稳定复现：100/100。评级：P1（旧 owner 越权写与调用方结果不确定）。

### D.2 Transient Publish：旧 owner 在 takeover 后发出实时消息

复现步骤与 D.1 相同，仅将 `Publish.Transient` 设为 true。

第一轮定向 race 时间线：

```text
publishStart=2026-12-22T11:58:16.573703+08:00
takeoverStart=2026-12-22T11:58:16.573703+08:00
leaseCASAndTakeoverDone=2026-12-22T11:58:16.592531+08:00
handlerDone=2026-12-22T11:58:16.593053+08:00
streamLength=0
seq=0
newOwnerSeen=true
oldAckSeen=false
publishErr=session not attached
```

实际行为：

- 旧 handler 在 takeover 完成后成功调用 transient publish；
- Node B transport 收到该消息；
- 没有 Redis Stream 和 seq 副作用；
- 旧 client 没有 `PublishAck`。

说明：测试同时创建直接 Redis Pub/Sub subscriber，但该观察经常为 false；Node B transport 观察为 true。因此以 Node B 真实 transport 作为更强证据，不把直接 subscriber 的 timing 结果当作未发布结论。

稳定复现：100/100。评级：P1（旧 owner 越权实时发布，且无历史可恢复）。

### D.3 RPC：takeover 未取消可取消的在途请求

复现步骤：

1. Node A 的旧 session 调用 RPC；
2. proxy 收到请求并阻塞，等待释放；
3. Node B 完成 lease CAS 和 takeover；
4. 立即检查 proxy context；
5. 释放 proxy；
6. 检查副作用、旧 caller 结果和旧 transport。

第一轮定向 race 时间线：

```text
rpcStart=2026-12-22T11:58:20.877414+08:00
takeoverStart=2026-12-22T11:58:20.877414+08:00
leaseCASAndTakeoverDone=2026-12-22T11:58:20.886970+08:00
contextCanceledAfterTakeover=false
handlerDone=2026-12-22T11:58:20.886970+08:00
sideEffects=1
handlerErr=session not attached
replySeen=false
```

实际行为：

- takeover 完成后 RPC context 仍然 active；
- proxy 释放后外部副作用执行一次；
- 旧 caller 没有成功 reply，最终收到 `session not attached` 错误；
- 副作用没有重复执行。

这是任务中要求区分的状态 C：RPC 已执行，但调用方收到错误。并发 timeout 测试通过，说明当 timeout 先取消 context 时可以进入状态 A：副作用为 0，旧 caller 观察到失败。

稳定复现：100/100。评级：P1（takeover 未取消可取消外部副作用；非幂等业务会产生不可见的已执行副作用）。

补充语义：`TestTakeoverRace_OldSessionRPC_NonCancelable` 100/100 通过，确认忽略 context 的外部服务也会执行一次副作用且旧 caller 收错误。这不是测试环境问题，而是外部服务不可取消时的既有语义限制；如果没有业务级幂等，应按 P2 风险记录。

### D.4 Broadcast：Fence 无法停止已经开始的 Transport.Write

复现步骤：

1. Node A 的旧 session 订阅 channel；
2. Node A 发布 publication；
3. 测试 transport 的 `Write` 记录 frame 后阻塞；
4. Node B 完成 lease CAS、takeover 和 `Fence`；
5. 旧 transport 已被 close；
6. 释放阻塞的 `Write`；
7. 检查旧 transport payload、新 owner 和 delivered offset。

第一轮定向 race 时间线：

```text
broadcastStart=2026-12-22T11:58:43.336838+08:00
writeStarted=2026-12-22T11:58:43.337521+08:00
takeoverStart=2026-12-22T11:58:43.337521+08:00
leaseCASAndTakeoverDone=2026-12-22T11:58:43.356305+08:00
broadcastDone=2026-12-22T11:58:43.356305+08:00
oldPublications=1
newOwnerSeen=true
newDelivered=0
broadcastErr=nil
oldTransportClosed=true
```

实际行为：

- `Transport.Write` 在 Fence 前开始；
- Fence 关闭 transport 并移除本地订阅；
- 阻塞的 write 释放后返回 nil；
- 旧 transport 在 close 后仍保留完整 publication frame；
- 新 owner 也观察到同一 publication；
- 同一 logical session 的新旧 transport 出现一次重复投递；
- 测试 checkpoint 时新 owner 的 `DeliveredOffset` 为 0。该值是在 transport observation 后立即读取，测试没有等待或断言 offset 的最终收敛，因此不能据此单独判定 offset 损坏。

预期差异：Fence 后旧 transport 不应收到已关闭后的新 frame。当前 session 层无法协调“已经进入 Transport.Write”的路径；是否实际透出还取决于具体 transport 对 close 后 write 的处理。

稳定复现：100/100（在测试 transport contract 下）。评级：P1（旧 owner 交付和 logical-session 重复投递风险）。

通过的两个对照：

- `Broadcast_BeforeEnqueue`：Fence 发生在 marshal 后、入队前，旧 transport 收到 0 条，新 owner 收到 1 条；
- `Broadcast_AlreadyEnqueued`：Fence 发生在 send queue 接受 frame 后，旧 transport 收到 0 条；该测试未请求 history recovery，因此不能将 `newOwnerSeen=false` 直接解释为永久消息丢失。

### D.5 Redis Lua：失败不回滚，INCR 保留并产生 seq gap

复现步骤：

1. 正常 publish，得到 seq 1 和 1 条 stream entry；
2. 将 stream key 设置为错误类型 `string`；
3. 再次 publish，Lua 中 `INCR` 成功后 `XADD` 返回 `WRONGTYPE`；
4. 删除错误 key 后再次 publish。

实际状态：

- 第一次：seq 1，stream length 1；
- 失败调用：返回包含 `WRONGTYPE` 的错误，seq counter 已变为 2；
- 恢复后：seq 3，stream 中只有 1 条 entry，entry 的 `s` 字段为 `"3"`。

结论：Redis script 是原子执行，不是失败回滚。`INCR` 在 `XADD` 失败后保留。代码注释中“both succeed or both fail”的说法与实测行为不一致。失败发布会留下 dense seq gap，后续 history 相邻 seq 检测可能将其视为历史缺口。

评级：P2（局部恢复/序列语义问题）。证据：`pkg/redisbroker/publish_script_failure_test.go:15`。

## E. 风险评级

| 风险 | 级别 | 证据 |
|---|---|---|
| 旧 owner 在 lease 已转移后提交 persistent publish | P1 | 100/100，Redis Stream entry 和 seq 均出现 |
| 旧 owner 在 takeover 后提交 transient publish | P1 | 100/100，新 owner transport 收到 |
| takeover 不取消可取消 RPC 的 context | P1 | 100/100，context active 且副作用执行 |
| Fence 后已完成入队的 write 可继续向旧 transport 交付 | P1 | 100/100，旧/新 transport 都收到 |
| Redis Lua 失败后 dense seq gap 与注释/语义不一致 | P2 | WRONGTYPE 后 seq 2 保留，恢复后 seq 3 |
| 不可取消外部 RPC 的状态 C 语义 | P2 | 100/100，副作用一次、调用方错误 |

未确认项不提升风险等级：

- Go race detector 没有报告数据竞争；
- Broadcast before-enqueue 和 already-enqueued 阶段的 session 级保护有效；
- RPC concurrent timeout 场景未观察到副作用。

## F. 最终结论

### 已确认的问题

1. Lease CAS 和 takeover 没有成为旧 handler 的持久化副作用边界；
2. 可取消 RPC 的 context 不随 takeover 取消；
3. Fence 只关闭 session/queue/transport，不等待或终止已经进入 `Transport.Write` 的调用；
4. Redis publish Lua 失败后不回滚 `INCR`。

### 未能复现的静态风险

- 没有观察到 Go 数据竞争；
- 没有观察到 send queue 中 pending frame 在 queue close 后成功交付；
- 没有观察到 marshal 前的旧 broadcast 被旧 transport 收到；
- 没有观察到 RPC 副作用重复执行。

### 覆盖不足

- 未执行全量 `go test -race ./...`；已执行新增测试和相关 `pkg/redisbroker` 的定向 `-race`；
- 未执行 1000 次循环；核心场景均执行 100 次；
- Broadcast write 场景使用任务允许的 fake transport，未逐个验证 WebSocket/gRPC/QUIC/KCP 生产 transport 的 close/write 行为；
- 直接 Redis Pub/Sub 观察存在 timing 差异，报告以 Node B transport 为准；
- `DeliveredOffset` 只记录 immediate checkpoint 值，未断言最终收敛；
- Lua 只注入 `XADD` 的 `WRONGTYPE` 失败，未注入 `PEXPIRE` 或 `PUBLISH` 失败；
- 未覆盖进程崩溃、Redis 网络分区、多 namespace 并发接管。

### 是否建议进入修复阶段

建议进入修复阶段。建议优先级：

1. 为 takeover 后仍在运行的 publish/RPC handler 增加 lease/owner/fencing-token 检查，且检查必须发生在 broker/proxy 副作用之前；
2. 在 `Fence` 时取消可取消 RPC context，并明确不可取消外部服务的业务幂等要求；
3. 协调 transport close 与已开始 write 的生命周期，防止 logical session 新旧 attachment 重复交付。

按要求，本任务未实施上述修复。
