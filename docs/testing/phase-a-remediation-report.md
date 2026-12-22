# MessageLoop — Phase A Remediation Report

日期：2026-12-22

## 1. 结论

Phase A 确认的 4 个 P1 并发问题、Ownership Epoch 回退/延迟命令问题，以及 Redis Lua 可预见失败导致的 Seq Gap 问题均已修复。

- 旧 Owner 的 Persistent / Transient Publish 在 Redis 原子提交边界内被拒绝。
- Takeover 会取消旧 Session 的操作生命周期；可取消 RPC 不再继续执行，已调用后端的 RPC 保持结果未知语义。
- Broadcast 的 Fence 边界不再接受新写入；已进入旧 Transport 的单帧仍可能形成客户端重复投递，但不会被旧节点再次写入或污染新 Owner 的恢复游标。
- LeaseVersion 成为跨 Lease 生命周期永久单调的 fencing token；回滚、过期、删除、重建都分配更大的 Epoch。
- 权威集群模式拒绝缺少 LeaseVersion 的 Session 命令；延迟 Takeover 和无版本普通命令都不能重新作用于旧 Owner。
- Lua Publish 在可预见错误前完成 Key 类型校验，XADD 失败时补偿 Seq；PUBLISH 失败不否定已提交的 History。
- 内置 WebSocket、gRPC、QUIC、KCP Transport 的并发 Write/Close 均有确定性测试，不再依赖“Close 自动取消 Write”的假设。

未发现仍可通过真实 Redis 或并发测试复现的 Phase A P1/P2。Phase C 的完整 Gap Recovery 闭环、通用幂等/结果查询等仍属于后续阶段，不在本次范围内。

## 2. 基线与环境

| 项目 | 值 |
|---|---|
| 分支 | `main` |
| Phase A 基线 Commit | `9ef958fa9ff180b53175b663a70fdbbb5f4fe14b` |
| 父提交 | `0c008db84fe4db1403c8606eee979cb236df78d7` |
| 描述 | `v1.4.0-rc.2-18-g9ef958f` |
| 工作区 | Remediation 修改未包含在基线提交中 |
| 操作系统 | Windows 11 专业版 `10.0.26300` |
| Go | `go1.26.5 windows/amd64` |
| Redis | `7.4.12`，`redis:7-alpine` |
| Redis 地址 | `127.0.0.1:6379` |
| 测试环境变量 | `MESSAGELOOP_TEST_REDIS_ADDR=127.0.0.1:6379`、`MESSAGELOOP_TEST_REDIS_REQUIRED=1` |

## 3. 修复前问题、证据与根因

### 3.1 P1-1：Persistent Publish 在 Takeover 后仍提交

**修复前证据**

原始 `TestTakeoverRace_OldSessionPublish` 通过真实节点、真实 Redis Broker、Lease CAS、Cluster Takeover 和真实 Redis Stream 100/100 复现：

- Lease 已归 Node B；
- Node A 已进入的 Publish Handler 仍写入 Redis Stream；
- 旧客户端没有 `PublishAck`，最终返回 `session not attached`。

**根因**

1. `HandleMessage` 只在入口检查本地 Session 状态，没有 Operation Lifetime。
2. `Node.Publish` / `RedisBroker.Publish` 接口不携带 Session、Node、Incarnation 或 LeaseVersion。
3. “检查 Lease”和“写入 Stream”之间即使串行查询，也存在读后写竞态。

### 3.2 P1-2：Transient Publish 在 Takeover 后仍发布

**修复前证据**

原始 `TestTakeoverRace_OldSessionPublishTransient` 100/100 复现旧 Handler 在 Takeover 后继续向 Redis Pub/Sub 发布，且没有 History 可补偿。

**根因**

与 Persistent Publish 相同：Broker 入口没有 Ownership 身份，且 Fence 没有取消在途 Operation。

### 3.3 P1-3：Takeover 不取消旧 Epoch 的 RPC

**修复前证据**

原始 `TestTakeoverRace_OldSessionRPC_Cancellable` 100/100 复现：

- RPC 已进入 Proxy 并阻塞；
- Takeover 完成后 RPC Context 仍 active；
- Proxy 放行后执行一次外部副作用。

`TestTakeoverRace_OldSessionRPC_NonCancelable` 同时确认：忽略 Context 的外部服务仍会执行副作用的场景必须保留 `UNKNOWN` 语义。

**根因**

`handleRPC` 只创建 Request Timeout Context，未绑定 Session Lifetime / Ownership Operation Lifetime；`Fence` 也未取消已进入 Handler 的 Context。

### 3.4 P1-4：Broadcast In-flight Write 跨越 Fence

**修复前证据**

原始 `TestTakeoverRace_OldSessionBroadcast_InFlightWrite` 100/100 复现：

- 旧 Transport 的 Write 已开始并阻塞；
- Takeover 调用 Close；
- 旧 Write 仍返回成功，旧 Transport 保留完整帧；
- 新 Owner 也收到同一 Publication。

**根因**

1. `Fence` 关闭队列会拒绝尚未出队的消息，但无法撤销已进入 Transport.Write 的帧。
2. Transport.Close 与 Write 缺少明确的并发中断契约。
3. WebSocket Close 可能等待 gorilla 的写锁；gRPC worker 可能停留在 `SendMsg`；QUIC/KCP 没有主动打断在途写 deadline。

本任务不要求端到端 exactly-once。已经完整送到旧 Transport 的帧仍可能形成客户端重复投递；修复目标是保证 Fence 后不再产生新的旧 Transport 写入，并确保新 Owner 正常恢复。

### 3.5 Ownership Epoch 回退与延迟命令

**问题**

- 显式 Takeover 失败回滚时直接复用原 LeaseVersion，形成 `A/10 -> B/11 -> A/10`。
- Pending、UnknownFinalState、传输错误也可能被盲目回滚，导致已经 Fence 的旧 Owner 被错误重新激活。
- 普通 Cluster Command 只比较本地版本，未对照 Directory 的权威 Owner/Epoch。
- Lease 过期或删除后重新认领可复用旧版本；延迟 Takeover Command 可能再次匹配。

**修复前静态/测试证据**

原始所有权测试与静态审计已确认回滚、过期、删除重领路径会复用版本；本次新增真实 Redis 测试固定了这些不变量。

### 3.6 Redis Lua 失败后的 Seq Gap

**修复前证据**

原始 `TestRedisPublishScript_PartialFailureRetainsIncrement` 复现：

1. 首次 Publish 得到 seq 1；
2. Stream Key 被置为 WRONGTYPE；
3. Lua 先 `INCR` 到 2，再 `XADD` 失败；
4. 修复 Stream 后下一次 Publish 得到 seq 3。

**根因**

Redis Lua 的原子执行不等于失败回滚；脚本内已经执行的 `INCR` 在后续运行时错误发生时仍然保留。原注释“INCR 与 XADD 要么同时成功或失败”不准确。

## 4. 修复方案与关键调用链

### 4.1 Ownership Epoch 永久单调

代码位置：

- `pkg/redisbroker/cluster_directory.go:131`
- `pkg/redisbroker/cluster_directory.go:183`
- `pkg/redisbroker/cluster_directory.go:255`
- `internal/cluster/sim/directory.go`

方案：

- 新增无 TTL 的持久计数 Key：`ml2:cluster:session_epoch:{sessionID}`。
- `CompareAndSwapSessionLease` 与 `CompareAndSwapSessionState` 改为 Lua，在同一个原子执行中完成四字段 CAS、Epoch 分配与租约写入。
- 同 Owner/Incarnation 且版本不变的刷新不递增；所有转移、回滚、过期重领、删除重建都分配严格更大的 Epoch。
- `DeleteSessionLease` 不删除 Epoch 计数。
- 内存模拟 Directory 实现相同语义。
- CAS 成功后把实际分配的版本写回 `desired.LeaseVersion`，上层通过 `AdoptLeaseVersion` 记录。

关键调用链：

```text
resumeRemoteSession
  -> SessionDirectory.CompareAndSwapSessionLease
  -> compareAndSwapSessionLeaseScript
       GET lease
       compare(session_id,node_id,incarnation_id,lease_version)
       INCR session_epoch
       max(counter, desired floor, current+1)
       SET lease JSON PX ttl
  -> desired.LeaseVersion = allocated
  -> client.AdoptIdentity(..., desired.LeaseVersion)
```

### 4.2 Takeover 结果、回滚与延迟命令

代码位置：

- `internal/runtime/cluster_resume.go:33`
- `internal/runtime/cluster_resume.go:174`
- `internal/runtime/cluster_commands.go:177`
- `internal/runtime/cluster_commands.go:352`
- `internal/runtime/cluster_commands.go:406`

方案：

- 只有明确的 `ClusterCommandStatusFailed` 才允许回滚；Pending、UnknownFinalState、传输错误在旧节点仍存活时返回 `ErrSessionTakeoverUnknown`，不回滚。
- 旧节点 Lease 不存在时视为死亡节点，保留新 Claim。
- 显式失败回滚本身是新的所有权变更，必须分配更大 Epoch，并发送显式 `ClusterCommandReactivateLease`；旧节点不能仅因看到更大版本就自动恢复执行资格。
- `ReactivateLease` 取消旧 Operation Context，更新 Epoch，再建立新 Operation Lifetime。
- 权威集群模式下所有带 SessionID 的命令必须携带 LeaseVersion，否则返回 `LEASE_VERSION_REQUIRED`。
- 普通 Cluster Command 对照 Directory 的 `(NodeID, IncarnationID, LeaseVersion)`，不再只信本地缓存。
- Takeover Command 只有在 Directory 存在严格更大 Epoch 且当前 Owner 不是本节点/本 Incarnation 时才执行 Fence；回滚到本节点更大 Epoch 时拒绝延迟旧命令。
- `FenceForTakeover` 在清理失败后也不恢复 Session。

回滚链路：

```text
Takeover explicit failure
  -> rollbackSessionTakeover
  -> CAS(claimed -> original with new monotonic epoch)
  -> ClusterCommandReactivateLease
  -> handleClusterReactivateLeaseCommand
       Directory must still equal target node/incarnation/epoch
  -> Session.ReactivateLease
       cancel old operations
       set new epoch
       reset operation lifetime
```

### 4.3 Operation Lifetime 与 RPC

代码位置：

- `internal/session/operation.go:56`
- `internal/session/session.go:389`
- `internal/session/client.go:1001`
- `internal/runtime/node.go:913`
- `internal/proxy/proxy.go`

方案：

- `Session` 持有 `opCtx/opCancel`；每个入站 Operation 从 Operation Context 派生并绑定 admission 时的 LeaseVersion。
- Fence、Close、Detach、显式 Lease Reactivate 都会取消当前 Operation Context。
- RPC Context 组合 Request Timeout 与 Operation Context，并传播到 Proxy。
- `Node.ProxyRPC` 在调用后端前再次检查 Context；未进入后端时返回 `proxy.ErrNotInvoked`，可明确归类为未执行。
- 后端已经调用但结果被 Fence 截断时返回 `ErrRPCResultUnknown`，不声称外部副作用已撤销。
- RPC Timeout、Session Fence、正常完成分别处理。

RPC 链路：

```text
Session.HandleMessage / HandleRPC
  -> beginOperation(parent)
       opCtx = cancel-once lifetime bound to session/epoch
  -> handleRPC
       rpcCtx = WithTimeout(opCtx, configured timeout)
  -> Node.ProxyRPC
       if ctx.Err() before Proxy.RPC -> proxy.ErrNotInvoked
       else Proxy.RPC(rpcCtx, req)
  -> Fence / Close / Detach / Reactivate
       cancel opCtx -> cancel rpcCtx
  -> post-call classification
       ErrNotInvoked + fence -> not executed
       invoked + fence       -> ErrRPCResultUnknown
       deadline              -> RPC_TIMEOUT
```

### 4.4 Persistent / Transient Publish Fencing

代码位置：

- `internal/stream/broker.go:106`
- `internal/stream/broker_memory.go:455`
- `internal/session/client.go:1145`
- `internal/runtime/node.go:731`
- `pkg/redisbroker/redis.go:394`
- `pkg/redisbroker/redis.go:447`

方案：

- 新增可选 `stream.FencedBroker` 能力，接口保持服务端/系统 Publish 不受 Session Lease 约束。
- Client Session Publish 传递 `SessionID + NodeID + IncarnationID + LeaseVersion`。
- Redis Persistent Fenced Script 在同一个 Lua 中校验 Lease Owner/Epoch、检查 Key 类型、分配 Seq、XADD Stream、PEXPIRE、PUBLISH。
- Redis Transient Fenced Script 在同一个 Lua 中校验 Lease 后执行 PUBLISH。
- Lease 不存在、Owner/Incarnation/Epoch 不匹配、Lease 过期、脚本错误或 Redis 不可用都会在副作用之前返回错误（fail-closed）。
- 内存 Broker 明确返回 `ErrFencedPublishUnsupported`，防止集群误配置时静默放行。
- Server-side / System Publish 继续使用无 Fence 的 `Publish` / `PublishTransient`。
- Broker 已接受但 ACK 写入失败时返回 `ErrPublishResultUnknown`，调用方必须通过 History/Offset 恢复，不能假定未提交。

Publish 链路：

```text
Session.HandleMessage
  -> beginOperation (captures leaseVersion)
  -> handlePublish
       proxy ACL barrier
       cause check
  -> Node.publishForSession / publishTransientForSession
  -> PublishFence
  -> Redis PublishFenced / PublishTransientFenced
       Lua: validate lease -> commit side effect
  -> Session.Send(PublishAck)
       failure -> ErrPublishResultUnknown
```

### 4.5 Broadcast 与 Transport 生命周期

代码位置：

- `internal/session/session.go:389`
- `pkg/transport/framing/framing.go:117`
- `pkg/transport/ws/transport.go:90`
- `pkg/transport/grpc/transport.go:151`
- `pkg/transport/kcp/transport.go:66`
- `pkg/transport/quic/transport.go:68`

方案：

- 新增 `FenceForTakeover`：置 Closed、停 Heartbeat、关闭发送队列、取消全部 Operation、**先关闭 Transport**、移除订阅/Hub 映射；清理失败也不恢复 Session。
- 旧 `Fence` 仅保留给既有本地 Eviction 清理回滚测试；所有生产所有权丢失路径均使用 `FenceForTakeover`。
- `sendQueue.close` 使尚未出队的 Frame 返回 `ErrSessionNotAttached`。
- `framing.Writer` 的 closed 改为 atomic；Close 通过 `InterruptWrites` 设置即时写 deadline，并给 disconnect frame 的写锁等待设置 100ms 上界。
- WebSocket Close 显式设置底层 socket deadline 打断 gorilla 当前 WriteMessage，再尽力发送 Close Control。
- gRPC Close 关闭 `closeCh`，使等待中的 Write 返回 `ErrTransportClosed`；worker 退出有 `workerDone` 测试观察点。
- QUIC/KCP Close 调用 `InterruptWrites`。
- 所有实际 Transport 在关闭后拒绝后续 Write；已开始的 Write 有明确错误返回。

Broadcast/Fence 链路：

```text
Hub.BroadcastPublications
  -> merge subscribers
  -> Session.sendFrame
  -> sendQueue (pending frame)
  -> writerLoop
  -> Transport.Write
  -> frame.done confirmation
  -> Hub.recordDeliveredOffsets only if subscription still exists

Takeover / Lease loss
  -> Session.FenceForTakeover
       state=Closed
       stop heartbeat + writer
       cancel operations
       Transport.Close (interrupt in-flight I/O)
       best-effort remove local subscriptions
       Hub.RemoveSessionIfMatches
```

### 4.6 Redis Publish Lua 失败语义

代码位置：

- `pkg/redisbroker/redis.go:343`
- `pkg/redisbroker/redis.go:394`

方案：

- INCR 前检查 Sequence Key 与 Stream Key 类型，可预见的 WRONGTYPE 不消耗 Seq。
- XADD 使用 `redis.pcall`；失败时恢复原 Seq（`SET ... KEEPTTL`）或删除首次创建的 Seq Key。
- XADD 成功后 History 即为权威提交；PEXPIRE 与 PUBLISH 使用 best-effort，PUBLISH 失败不回滚 Stream。
- Fenced Publish 使用同样规则，并把 Lease 校验放在最前面。
- 已删除“INCR 与 XADD 自动同时成功/失败”的错误注释。

## 5. 兼容性与 Key / Lua 语义

### 5.1 Redis Key

现有 Key 前缀保持不变：

- `ml2:stream:{channel}`
- `ml2:stream:seq:{channel}`
- `ml2:pubsub:{channel}`
- `ml2:cluster:session:lease:{sessionID}`
- `ml2:cluster:session:snapshot:{sessionID}`

新增无 TTL Key：

- `ml2:cluster:session_epoch:{sessionID}`

该 Key 不参与 Lease/Snapshot SCAN 前缀，删除或过期 Lease 不会删除它。存量部署升级后首次 CAS 会以当前 LeaseVersion 与实际 `current+1` 的较大值初始化计数器，不需要数据迁移。

### 5.2 Redis Cluster / Hash Slot

Phase A 原始修复保持 standalone Redis 的既有 Key 名，不改变：

- `compareAndSwapSessionLeaseScript` 使用 lease + epoch 两个 Key。
- `compareAndSwapSessionStateScript` 使用 lease + snapshot + epoch 三个 Key。
- `fencedPublishScript` 使用 lease + seq + stream 三个 Key。
- `fencedTransientPublishScript` 只使用 lease Key。

后续 Redis Cluster 支持已加入显式 `broker.redis.cluster` / `addrs` 配置。Cluster 模式使用独立的 `ml2:{messageloop}:*` Key/频道命名空间，lease、seq、stream、snapshot、epoch 以及命令总线 Key 全部共享 `{messageloop}` hash tag，因此上述多 Key Script 仍在同一个 Slot 内原子执行，不会退回“先读 Lease 再单独写 Stream”。

该方案是**单 Slot 兼容模式**：它保持既有 Phase A fencing 语义并支持 Redis Cluster 运维/故障转移，但不提供跨 Slot 的频道数据分片；水平分片需要另行设计所有权与数据面协议。standalone 模式仍保持原有 `ml2:*` 布局，Cluster 模式不会自动迁移旧数据。

### 5.3 Go / 协议 API

- 无 Protobuf / 客户端公开协议字段变更。
- `Node.Publish`、`Node.PublishTransient`、`Session.Fence` 签名不变。
- 新增可选内部接口 `stream.FencedBroker`。
- 新增 `Session.FenceForTakeover`、`AdoptLeaseVersion`、`ReactivateLease`。
- 新增 `ClusterCommandReactivateLease` 与 `ErrSessionTakeoverUnknown`。
- 新增 `ErrPublishResultUnknown`、`ErrRPCResultUnknown`、`proxy.ErrNotInvoked`。
- `SessionDirectory` 通过可选 `SessionLeaseVersionAllocator` 扩展，不破坏现有 fake/noop 实现。
- 权威集群模式现在要求 Session Command 携带 LeaseVersion；混合版本滚动升级必须先启用发送端字段，再启用严格校验。

## 6. 验证结果

### 6.1 执行命令

```powershell
$env:MESSAGELOOP_TEST_REDIS_ADDR='127.0.0.1:6379'
$env:MESSAGELOOP_TEST_REDIS_REQUIRED='1'

go vet ./...
go test -timeout 30m ./... -count=1
go test -race -timeout 30m ./internal/cluster ./internal/runtime ./internal/session ./pkg/redisbroker ./internal/proxy -count=1
```

日志：

- `docs/testing/phase-a-remediation-full-test.log`
- `docs/testing/phase-a-remediation-race.log`

结果：

| 检查 | 结果 |
|---|---|
| `go vet ./...` | 通过 |
| 全量测试 `go test ./...` | 全部包通过，`exit_code=0` |
| Race Detector 指定包 | 全部通过，无 `WARNING: DATA RACE`、无 panic |
| 真实 Redis 测试 | `MESSAGELOOP_TEST_REDIS_REQUIRED=1` 下通过，无跳过 |

全量测试耗时摘要：

- `internal/runtime`：226.904s
- `pkg/redisbroker`：69.253s
- 其余包全部通过

Race 测试耗时摘要：

- `internal/runtime`：232.611s
- `pkg/redisbroker`：67.932s
- `internal/cluster`、`internal/session`、`internal/proxy` 全部通过

### 6.2 原始 Phase A 竞态测试（每个内部循环 100 次）

| 测试 | 结果 | 关键观察 |
|---|---|---|
| `TestTakeoverRace_OldSessionPublish` | PASS 100/100 | Stream=0、Seq=0、无 Pub/Sub、无新 Owner 副作用 |
| `TestTakeoverRace_OldSessionPublishTransient` | PASS 100/100 | 无 Redis Pub/Sub 副作用 |
| `TestTakeoverRace_OldSessionRPC_Cancellable` | PASS 100/100 | Fence 取消 Context，副作用 0 |
| `TestTakeoverRace_OldSessionRPC_NonCancelable` | PASS 100/100 | 外部副作用最多一次，旧调用方得到错误，不谎称已取消 |
| `TestTakeoverRace_OldSessionRPC_TimeoutConcurrent` | PASS 100/100 | Timeout/Fence 并发下无 reply，副作用 0，错误语义明确 |
| `TestTakeoverRace_OldSessionRPC_MultipleInFlight` | PASS 100/100 | 4 个并发 RPC 全部取消，副作用 0 |
| `TestTakeoverRace_OldSessionBroadcast_BeforeEnqueue` | PASS 100/100 | 旧 Transport 0 条消息 |
| `TestTakeoverRace_OldSessionBroadcast_AlreadyEnqueued` | PASS 100/100 | 队列内消息在 Fence 时失败，旧 Transport 0 条 publication |
| `TestTakeoverRace_OldSessionBroadcast_InFlightWrite` | PASS 100/100 | 仅保留 Fence 前已交给旧 Transport 的 1 帧；Fence 后新增写入 0 |

`InFlightWrite` 的测试替身会先记录 Frame 再阻塞，因此“已经开始的旧 Write 仍有一帧可观察”是物理现实，不是断言放宽。测试额外验证：

- 旧 Transport 已关闭；
- Fence 后对旧 Session 的新发送立即失败且 Frame 数不增加；
- 新 Owner 能恢复该 Publication；
- 旧节点不会推进新 Owner 的 `DeliveredOffset`。

### 6.3 新增与回归测试

| 领域 | 测试 | 结果 |
|---|---|---|
| Ownership | `TestTakeoverRollbackEpochMonotonic` | PASS |
| Ownership | `TestTakeoverUnknownFinalStateDoesNotRollback` | PASS |
| Ownership | `TestDelayedTakeoverCommandAfterRollback` | PASS |
| Ownership | `TestDelayedOrdinaryCommandRejectedByDirectoryEpoch` | PASS |
| Ownership | `TestLeaseExpirationReclaimEpochMonotonic` | PASS |
| Ownership | `TestLeaseDeleteRecreateEpochMonotonic` | PASS |
| Ownership | `TestLeaseEpochRepeatedTransitionsMonotonic` | PASS |
| Publish | `TestSessionPublishFencing_NewOwnerAndServerPublishContinue` | PASS |
| Publish | `TestRedisFencedPublish_ValidatesLeaseAtomically` | PASS |
| Publish | `TestRedisFencedPublish_FailClosedWhenRedisUnavailable` | PASS |
| Publish | `TestMemoryBrokerFencedPublishFailsClosed` | PASS |
| Publish ACK | `TestSession_PublishCommittedAckFailureIsUnknown` | PASS |
| RPC | `TestProxyRPC_CanceledBeforeProxyInvocation` | PASS |
| Session | `TestSession_CloseAndFenceConcurrent_NoLeak` | PASS（100 次循环 + goroutine 基线检查） |
| Session | `TestSession_FenceForTakeover_CleanupFailureNeverReopens` | PASS |
| Lua | `TestRedisPublishScript_PartialFailureRetainsIncrement` | PASS，修复后失败尝试不消耗 Seq |
| Lua | `TestRedisPublishScript_WrongSeqTypeDoesNotWriteStream` | PASS |
| Lua | `TestRedisPublishScript_XADDErrorRollsBackSeqIncrement` | PASS |
| Lua | `TestRedisPublishScript_PUBLISHErrorStillCommitsHistory` | PASS |
| Lua | `TestRedisPublishScript_ConsecutivePublishHistoryConsistency` | PASS |
| Transport | `TestWriterCloseInterruptsInFlightWrite` | PASS |
| Transport | `TestWriterCloseDoesNotWaitForeverForUncooperativeWrite` | PASS，锁等待有界 |
| Transport | `TestTransport_CloseInterruptsInFlightWrite`（KCP） | PASS |
| Transport | `TestTransport_CloseUnblocksWriteManyWhileSendMsgBlocked`（gRPC） | PASS，worker 可退出 |
| Transport | `TestTransport_CloseRejectsConcurrentLargeWrite`（QUIC） | PASS |
| Transport | `TestTransport_CloseInterruptsInFlightWrite`（WebSocket） | PASS，fd 关闭且后续写入被拒绝 |

## 7. 修改文件

### 生产代码

- `internal/cluster/contracts.go`
- `internal/cluster/state.go`
- `internal/cluster/sim/directory.go`
- `internal/proxy/proxy.go`
- `internal/runtime/aliases_local.go`
- `internal/runtime/cluster_commands.go`
- `internal/runtime/cluster_resume.go`
- `internal/runtime/cluster_state.go`
- `internal/runtime/node.go`
- `internal/runtime/session_runtime.go`
- `internal/session/client.go`
- `internal/session/operation.go`（新增）
- `internal/session/runtime.go`
- `internal/session/session.go`
- `internal/stream/broker.go`
- `internal/stream/broker_memory.go`
- `pkg/redisbroker/cluster_directory.go`
- `pkg/redisbroker/redis.go`
- `pkg/transport/framing/framing.go`
- `pkg/transport/grpc/transport.go`
- `pkg/transport/kcp/transport.go`
- `pkg/transport/quic/transport.go`
- `pkg/transport/ws/transport.go`

### 测试与交付物

- `internal/runtime/session_takeover_concurrency_test.go`
- `internal/runtime/phase_a_ownership_test.go`（新增）
- `internal/runtime/phase_a_remediation_test.go`（新增）
- `internal/runtime/cluster_resume_test.go`
- `internal/runtime/cluster_sim_test.go`
- `internal/session/operation_fence_test.go`（新增）
- `internal/session/fake_runtime_test.go`
- `internal/stream/broker_memory_test.go`
- `pkg/redisbroker/publish_script_failure_test.go`
- `pkg/redisbroker/fenced_publish_test.go`（新增）
- `pkg/transport/framing/framing_test.go`
- `pkg/transport/grpc/transport_test.go`
- `pkg/transport/kcp/transport_test.go`（新增）
- `pkg/transport/quic/transport_test.go`
- `pkg/transport/ws/transport_test.go`
- `docs/testing/phase-a-remediation-report.md`
- `docs/testing/phase-a-remediation-race.log`
- `docs/testing/phase-a-remediation-full-test.log`

## 8. 未覆盖场景

- Phase A 原始测试只验证 standalone Redis；后续 Redis Cluster 支持已增加三主真实 Cluster 的 Broker、Fenced Publish/Ownership Epoch、Presence、命令总线、全 Master SCAN 与 Runtime 启动测试。Cluster 主从切换、Slot 迁移和网络分区故障注入仍未执行。
- Redis 重启、主从切换、网络半开连接、脚本执行期间连接中断等基础设施故障未做真实故障注入。
- 外部 RPC 服务的业务级幂等键、执行状态查询、结果恢复未实现；本次只区分“未进入 Proxy”和“已进入后结果未知”。
- Phase C 的 Node-level/Session-level Gap Detection、Stream Catch-up、连续 Offset 协调未实现。
- 未验证多节点时钟偏移、Lease TTL 边界抖动和长时间 GC pause 下的 Takeover 竞争。
- Windows 环境验证；未在 Linux/macOS 运行同一组 Race/Transport 测试。
- 未使用第三方自定义 Transport 做兼容测试；内置四个 Transport 均已覆盖。

## 9. 仍存在的风险

1. **Redis 超时的提交不确定性**
   Redis 请求在客户端超时后，服务端可能已经执行 Lua。`ErrPublishResultUnknown` 覆盖 Broker 已返回后 ACK 丢失，但网络超时仍需要客户端通过 History/Offset 进行恢复。

2. **外部 RPC 副作用**
   即使 Fence 取消 Context，外部服务仍可能已提交业务事务。MessageLoop 目前只能返回 `ErrRPCResultUnknown`，不能替外部系统回滚。

3. **Redis Cluster 单 Slot 兼容模式**
   Cluster 模式依赖统一 `{messageloop}` hash tag 保持多 Key Lua 原子性，因此所有 MessageLoop Key 位于同一个 Slot；它支持 Cluster 运行与故障转移，但不提供水平数据分片。standalone 与 Cluster 使用不同的 Key 布局，切换模式需要独立的数据迁移方案。

4. **自定义 Transport.Close 契约**
   内置 Transport Close 均有界并能打断在途写；若第三方 Transport 的 `Close` 自身永久阻塞，Session 层无法在无 goroutine 泄漏的前提下强制回收。Transport 实现必须遵守有界 Close 契约。

5. **WebSocket 被中断写的 Close 帧**
   已开始的 WebSocket 写被底层 deadline 打断后，gorilla 会把该连接标记为 write-fatal，best-effort Close Control 可能发送失败并让 `Close` 返回错误；fd 仍会关闭，Session 仍保持 Fenced。该错误只影响关闭原因帧，不影响隔离语义。

6. **持久 Epoch Key 的存储增长**
   `session_epoch:{sessionID}` 为安全不变量必须不设 TTL，因此不同 SessionID 会留下永久计数器。需要在后续容量治理中设计安全归档策略，但不能通过普通 TTL 重新引入版本复用。

7. **兼容旧内部调用**
   `Session.Fence` 保留旧的清理失败回滚行为以兼容既有本地 Eviction 测试；所有生产所有权转移路径已改用 `FenceForTakeover`。后续代码不得在 Ownership 丢失路径调用旧 `Fence`。

## 10. Phase A 验收状态

| 验收项 | 状态 |
|---|---|
| Persistent Publish 竞态修复 | 通过 |
| Transient Publish 竞态修复 | 通过 |
| Cancellable RPC 竞态修复 | 通过 |
| Broadcast In-flight Write 竞态修复 | 通过 |
| Ownership Epoch 不因 Rollback 回退 | 通过 |
| 延迟 Takeover Command 不能重新激活旧 Owner | 通过 |
| Redis Lua Partial Failure 行为与文档语义 | 通过 |
| 原有 Phase A 测试保留并通过 | 通过 |
| 真实 Redis 测试通过且未跳过 | 通过 |
| Race Detector 无新增数据竞争 | 通过 |
| 正常 Publish、RPC、Broadcast、Session Resume 回归 | 通过 |
| 已确认但未处理的 Phase A P1 | 无 |

Phase A 可以进入评审；未授权的代码推送未执行。
