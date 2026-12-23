# MessageLoop Phase B — Session Ownership Reliability Design

日期：2026-12-22

状态：Stage 1 设计与影响分析，等待评审。本文不包含已实施的生产代码变更。

## 1. 基线与结论

当前基线：

| 项目 | 值 |
|---|---|
| 分支 | `main` |
| Commit | `2a72531ce8d13cdd2f2d231bcf499370f156824e` |
| 描述 | `v1.4.0-rc.2-20-g2a72531` |
| Phase A 修复 | `cbfb4e6`（takeover fencing remediation）、`2a72531`（Redis Cluster 支持） |
| 工作区 | 本 Stage 1 仅新增本文档 |

Phase A 已经把以下问题从设计缺口变成当前基线能力，Phase B 不应重复设计或重构：

1. `LeaseVersion` 已由无 TTL 的 `session_epoch:{sessionID}` 持久计数器保证跨 Lease 生命周期单调。
2. `CompareAndSwapSessionLease` / `CompareAndSwapSessionState` 已在同一 Lua 脚本内完成 CAS、Epoch 分配和 Lease/Snapshot 写入。
3. UNKNOWN / Pending 不会触发回滚；只有显式 Failed 才回滚，且回滚分配新 Epoch 并发送显式 Reactivate 命令。
4. `FenceForTakeover` 已关闭 Session、取消 Operation、先关闭 Transport，并且清理失败不恢复。
5. Client Publish 已携带 Session/Node/Incarnation/LeaseVersion，Persistent 与 Transient 的所有权校验和副作用提交均在 Redis Lua 内原子执行。
6. RPC 已组合 Session Operation Context 与 RPC Timeout；Fence 前未进入 Proxy 可判定未调用，已进入后保持结果未知。
7. WebSocket、gRPC、QUIC、KCP 已有并发 Write/Close 测试；`framing.Writer` 支持 `InterruptWrites`。
8. Redis Cluster 使用共享 `{messageloop}` hash tag 的单 Slot 兼容模式，多 Key Lua 可原子执行。

Phase B 剩余收敛点不是重建这些机制，而是：

1. Takeover UNKNOWN 需要同一 `CommandID` 的可重试协调，而不是每次随机新 ID。
2. Command Bus 终态需要由当前 claim owner 条件写入，且不能被旧执行者覆盖。
3. 同步 Operation 已绑定 Ownership Epoch，但异步 Survey / Presence 刷新 / Cluster 刷新仍使用 `contextSnapshot()`；在 KCP 等以 `context.Background()` 启动的读循环中，Fence 后仍可能继续执行。
4. Redis 脚本提交后客户端超时或响应丢失时，需要明确映射为 `ErrPublishResultUnknown`，不能把可能已提交的操作伪装成确定未执行。
5. 忽略 Context 或永久阻塞的 Proxy 不能让 `ProxyRPC` 无限期占用读循环；结果未知语义需要与调用边界分离。
6. 需要补齐 Node Restart、UNKNOWN 收敛、命令终态覆盖、异步 Operation Fence 的确定性测试。

## 2. 当前实现与 Phase A 证据

### 2.1 Ownership

当前实现：

- `internal/cluster/state.go` 定义 `SessionLeaseVersionAllocator` 与 Lease CAS 合同。
- `pkg/redisbroker/cluster_directory.go` 的 Lua 脚本使用 Lease Key 与无 TTL Epoch Counter Key 原子执行。
- `internal/session/runtime.go` 的 `AdoptLeaseVersion` 只采纳本 Session claim 的结果，`ReactivateLease` 只接受显式更大的回滚版本。
- `internal/cluster/sim/directory.go` 与内存模拟保持相同语义。

Phase A 证据：

- `TestTakeoverRollbackEpochMonotonic`
- `TestLeaseExpirationReclaimEpochMonotonic`
- `TestLeaseDeleteRecreateEpochMonotonic`
- `TestLeaseEpochRepeatedTransitionsMonotonic`
- `TestConcurrentLeaseClaimsOnlyOneWinner`

结论：Ownership Epoch 的核心生命周期设计已解决，Phase B 不需要新的 Epoch 服务、tombstone 或外部存储。

### 2.2 Takeover

当前实现：

- `internal/runtime/cluster_resume.go` 先 CAS 新 Lease，再向旧 Owner 发送 `ClusterCommandTakeover`。
- UNKNOWN / Pending / 传输错误返回 `ErrSessionTakeoverUnknown`，不回滚。
- 旧节点 Lease 不存在时视为死亡节点，保留新 Claim。
- 显式失败才调用 `rollbackSessionTakeover`；回滚 CAS 分配更大 Epoch，并发送 `ClusterCommandReactivateLease`。
- `internal/runtime/cluster_commands.go` 校验 Target Node/Incarnation、LeaseVersion 和 Directory 当前状态。

残余缺口：

- `requestSessionTakeover` 每次生成随机 `CommandID`。第一次 UNKNOWN 后，当前连接只返回错误；后续连接会生成另一个命令 ID，没有 same-command reconciliation。
- `pkg/redisbroker/cluster_command_bus.go` 的 `storeCommandResult` 使用无条件 `SET`。虽然当前 claim TTL、续租和 Handler Timeout 使旧执行者覆盖终态的概率很低，但协议本身没有“终态不可变、只有当前 claim owner 可写”的保护。
- Node Restart / 旧 Incarnation 命令缺少专门回归测试。

### 2.3 Operation Lifetime

当前实现：

- `internal/session/operation.go` 的 `beginOperation` 在 Session Attached 状态下捕获当前 `clusterLeaseVersion`，并从当前 Ownership Root Context 派生 Operation Context。
- `HandleMessage` 对所有入站消息统一 admission。
- `FenceForTakeover` / `Close` / `Detach` / `ReactivateLease` 取消当前 Operation Root。

残余缺口：

- `runSurveyWorker` 使用 `contextSnapshot()`，而不是 Fence 会取消的 Ownership Root Context。
- `refreshPresence` 和 `throttledClusterRefresh` 的后台 goroutine 也使用 `contextSnapshot()`。
- KCP handler 的读循环父 Context 是 `context.Background()`。Fence 关闭 Transport 后，这些后台任务不会被 Context 取消，Survey 仍可能发送 Cluster Command，Presence 刷新仍可能写 Presence。
- 同步 Operation 的取消已经足够，不需要通用状态机；但异步任务需要一个轻量 handle，避免 `HandleMessage` 返回时清理函数取消本应继续运行的异步操作。

### 2.4 Publish

当前实现：

- `internal/stream/broker.go` 定义 `PublishFence` 和可选 `FencedBroker`。
- `pkg/redisbroker/redis.go` 的 `fencedPublishScript` 在同一 Lua 中校验 Lease 并提交 seq/Stream/PubSub。
- `fencedTransientPublishScript` 在同一 Lua 中校验 Lease 并执行 PUBLISH。
- `Node.Publish` / `Node.PublishTransient` / `PublishForAPI` 保持无 fence，用于可信服务端和系统路径。

残余缺口：

- Broker 脚本已经提交但客户端在 Redis 请求上超时、连接中断或收到模糊错误时，当前调用方得到普通错误，而不是 `ErrPublishResultUnknown`。
- `ErrPublishResultUnknown` 已覆盖 Broker 成功后 ACK 发送失败，但尚未覆盖“提交命令已发出、结果不确定”的 Redis 传输边界。

### 2.5 RPC

当前实现：

- `handleRPC` 从 Operation Context 派生 RPC Timeout Context。
- `Node.ProxyRPC` 在进入 Proxy 前检查 Context，并以 `proxy.ErrNotInvoked` 表示未调用。
- Fence 后已进入 Proxy 的调用返回 `ErrRPCResultUnknown`。

残余缺口：

- `Node.ProxyRPC` 同步调用 `p.RPC(ctx, req)`。Context 到期不会强制一个忽略 Context 且阻塞的 Proxy 返回。
- 对可返回但不可取消的 Proxy，需要避免读循环被占用；对永久阻塞的 Proxy，任何用户态包装都无法保证无 goroutine 泄漏，只能明确契约并测试“最终返回”的场景。

### 2.6 Broadcast / Transport

当前实现：

- `FenceForTakeover` 先将 Session 置 Closed，停止 writer，关闭发送队列，再关闭 Transport。
- 队列关闭后，未出队帧收到 `ErrSessionNotAttached`。
- 已出队且进入 Transport 的单帧可能完成，形成协议可接受重复；内置 Transport 的 Close 会尽量中断在途写。
- `DeliveredOffset` 只在成功写后记录，且旧 Session 的清理不会推进新 Owner 的游标。

结论：内置 Transport 的当前语义可复用。Phase B 只需要补齐针对 Fence 边界的明确测试和文档化契约，不应引入通用 exactly-once。

## 3. Ownership Epoch 完整生命周期设计

### 3.1 不变量

对同一逻辑 Session：

1. 任何已经分配的 Epoch 永不复用。
2. 只有 Ownership 变化分配新 Epoch；同一 Owner/Incarnation 的 TTL 或 LastActivity 刷新不递增。
3. 本地 Session 不能因 Directory 读到更大 Epoch 而自行提升；只能通过自己的 CAS 结果 `AdoptLeaseVersion`，或通过显式 Reactivate 协议安装。
4. Rollback、过期重领、删除重建、Node 崩溃后的重领都必须走持久 Counter。
5. Snapshot 的恢复不能复写 Lease 的 Ownership 身份；恢复只能读取当前 Lease 并采用其 Epoch。

目标序列保持：

```text
A/10 -> B/11 -> UNKNOWN -> (保持 B/11 或更高)
B/11 explicit failure -> A/12
B/12 -> B/13 -> lease expires -> A/14
delete/recreate -> new owner with strictly larger epoch
```

### 3.2 原子分配算法

保留当前 Redis Lua 方案：

1. 读取并比较 expected Lease 的 `(SessionID, NodeID, IncarnationID, LeaseVersion)`。
2. 若是同 Owner/Incarnation 且同版本的刷新，直接写 Lease，不分配新 Epoch。
3. 否则读取持久 `session_epoch:{sessionID}`。
4. 计算 `floor = max(counter + 1, current_lease_version + 1, desired_lease_version)`。
5. `INCR` Counter；若历史 Counter 低于 floor，则将 Counter 提升到 floor。
6. 将分配出的 Epoch 写入 desired Lease。
7. 写 Lease TTL；如为 State CAS，同时写 Snapshot TTL。
8. 只在 Lua 成功后把返回的 Epoch 写回 `desired.LeaseVersion`，调用方再 `AdoptLeaseVersion`。

`NextSessionEpoch` 继续只作为迁移/测试辅助，不作为生产 Ownership 转移路径；生产必须使用 CAS 内的原子分配。

### 3.3 Memory Directory

内存模拟 Directory 必须保持同一不变量：

- CAS 与 Counter 分配在同一互斥临界区内完成。
- 删除 Lease 不删除 Counter。
- 同 Fence 刷新不递增。
- 并发 CAS 只有一个 winner。

该语义用于测试和单进程模拟，不代表跨进程持久化；生产权威集群仍以 Redis Directory 为准。

## 4. Lease 删除、过期与重领

### 4.1 过期重领

Redis Lease Key 因 TTL 消失后，重领者以 expected=nil 调用 CAS：

1. Lua 确认 Lease Key 不存在。
2. 读取无 TTL Epoch Counter。
3. 分配 `counter+1` 或更大的值。
4. 写入新 Owner Lease。

多个 Node 并发重领时，Redis 单 Key Lua 串行执行；只有第一个 CAS 成功，其余看到新 Lease 后 compare mismatch 并失败。

### 4.2 删除与重建

`DeleteSessionLease` 只删除 Lease Key，不删除：

```text
ml2:cluster:session_epoch:{sessionID}
```

Cluster 模式对应：

```text
ml2:{messageloop}:cluster:session_epoch:{sessionID}
```

重建时 expected=nil 的 CAS 会从持久 Counter 继续分配。若 desired LeaseVersion 为 0，floor 至少为 1，但实际值仍由 Counter 决定，因此不会回退。

### 4.3 历史 Lease 兼容

存量部署中可能存在 Lease 但没有 Epoch Counter：

1. 第一次 Ownership 变化读到历史 LeaseVersion，例如 10。
2. `floor = max(0+1, 10+1, desired)`。
3. Counter 不存在时 `INCR` 返回 1，但 Lua 将其提升为 11。
4. 后续继续从 11 单调递增。

因此不需要停机迁移或回填全部 Counter。并发场景由 CAS compare 保护：第一个成功者改变 Lease，其他 expected 旧 Lease 的 CAS 失败。

### 4.4 Counter 清理

Epoch Counter 不设置 TTL。不能用普通 TTL 归档，否则会在延迟命令、Snapshot 恢复或极晚重试时重新引入复用风险。

若未来需要容量治理，只能设计显式归档协议，并证明所有旧命令结果、Snapshot、Stream 引用和延迟执行窗口都已失效。该工作不属于 Phase B，不应为了减少 Key 数量而弱化不变量。

## 5. Takeover UNKNOWN 协调设计

### 5.1 稳定 CommandID

Takeover CommandID 不再随机生成，而是由唯一转移事实派生：

```text
SHA-256(
  command_type,
  session_id,
  old_node_id,
  old_incarnation_id,
  old_lease_version,
  new_node_id,
  new_incarnation_id,
  allocated_lease_version
)
```

设计要点：

1. `allocated_lease_version` 必须是 CAS 实际返回值，因此一个 ID 唯一对应一次 Ownership 转移。
2. 字段使用长度前缀或 JSON canonical 序列化，避免分隔符歧义。
3. CommandID 只是幂等键，不是安全边界；HMAC 仍签名完整 Command。
4. Reactivate CommandID 可用同样方式由 `(sessionID, rollback epoch, target identity)` 派生。

UUID 库可用于格式化哈希结果，但不要求引入新的依赖。

### 5.2 UNKNOWN 处理流程

UNKNOWN 不代表成功，也不代表失败。处理流程：

```text
CAS B/new_epoch
  -> send takeover(command_id, old A/old_epoch)
  -> transport error / Pending / UnknownFinalState
  -> do not rollback
  -> verify node lease and directory state
  -> retry same command_id with bounded reconciliation
      -> terminal result: converge
      -> pending: keep UNKNOWN and wait/poll again
      -> target dead: keep new claim
      -> current lease no longer equals B/new_epoch: return stale, do not rollback
```

具体规则：

1. **Terminal Succeeded 或 Failed/SESSION_NOT_FOUND**：按当前逻辑收敛。
2. **Pending / InProgress**：不是终态，继续等待；不得触发回滚。
3. **UnknownFinalState / 传输错误**：保留新 Lease，只做 same-command 重试或查询。
4. **显式 Failed 且 Directory 仍精确等于本次 Claim**：走现有 Rollback，新 Epoch + Reactivate。
5. **显式 Failed 但 Directory 已变为更高 Epoch 或其他 Owner**：Claim 已被取代，不得尝试恢复旧 Owner；返回 `DisconnectStale` 或 `ErrSessionTakeoverUnknown` 类错误。
6. **目标 Node Lease 不存在**：视为死亡 Incarnation，保留新 Claim。

重试必须复用同一个 CommandID。`SendCommand` 现有 dedupe 语义已经支持：

- Terminal 已存储：直接返回签名验证后的结果。
- Pending：返回 InProgress，调用方继续等待。
- State 过期：重新发送同一命令；Takeover 的 Directory 校验保证重执行安全。

不建议在 `ClusterCommandBus` 接口上新增通用 `GetResult` 方法。same-command `SendCommand` 已能满足 Takeover 的幂等协调，并避免破坏现有 fake/noop 实现。

### 5.3 延迟命令与 Node Restart

命令必须继续满足：

1. Target NodeID 与 IncarnationID 必须匹配当前处理节点。
2. Session 命令必须携带 LeaseVersion。
3. 普通 Session 命令要求 Directory 当前 `(NodeID, IncarnationID, LeaseVersion)` 精确匹配。
4. Takeover 命令要求 Directory 存在严格更大 Epoch，且当前 Owner 不是命令目标节点/Incarnation。
5. Reactivate 命令要求 Directory 当前 Owner 是命令目标节点/Incarnation，且 Epoch 精确匹配。
6. 同一 NodeID 的新 Incarnation 不读取旧 Incarnation 的 command stream。
7. 旧 Incarnation 命令即使延迟到达，也不能因为本地旧 Session 还在而绕过 Directory 校验。

Node Restart 测试应构造：

```text
A/10 -> B/11 (UNKNOWN)
A process exits, A restarts as A/inc-new
delayed old command targets A/inc-old
=> TARGET_INCARNATION_MISMATCH or target not alive; no fence of A/inc-new
```

### 5.4 Command Result 终态一致性

`storeCommandResult` 从无条件 `SET` 改为条件 Lua：

1. Pending claim 记录当前执行者身份和 command fingerprint。
2. 只有当前 pending claim 的 owner 能把该记录替换为 Terminal。
3. 如果 key 已是 Terminal，直接返回已有结果，不覆盖。
4. 如果 pending claim 已过期并被新 owner 认领，旧执行者的写入必须失败。
5. Terminal TTL 保持现有 10 分钟；State 过期后的 same-command 重发只允许对幂等的 Ownership 命令产生安全重执行。

推荐 Lua 语义：

```text
if current value is our pending claim:
    write terminal, PX terminal_ttl
else if current value is terminal:
    return existing terminal
else:
    return claim lost
```

Pending claim 可以包含：

- CommandID
- NodeID / IncarnationID
- Claim owner identity
- Command fingerprint（type、session、target、lease version）

Terminal 继续由现有 HMAC 签名和验签。不要把 Pending 当成可信结果返回；它只表示执行中。

## 6. Operation Lifetime 设计

### 6.1 保持现有轻量模型

不引入通用分布式状态机或每个 Operation 的独立服务。当前分层保留：

```text
Attachment Lifetime
Session Lifetime
Ownership Epoch Operation Root
Synchronous Operation Context
Asynchronous Operation Handle
```

同步入站消息继续使用 `beginOperation`：

- Admission 时检查 Session Attached。
- 捕获当前 `clusterLeaseVersion`。
- 从当前 Ownership Root 派生 child context。
- Handler 返回时释放该 child context。

Fence / Close / Detach / Reactivate 取消 Ownership Root，从而取消所有 child。

### 6.2 Asynchronous Operation Registry

为 Survey、Presence 刷新、Cluster 刷新这类越过 `HandleMessage` 返回边界的任务增加内部 registry：

```go
type operationHandle struct {
    ID      string
    Epoch   uint64
    ctx     context.Context
    cancel  context.CancelCauseFunc
    done    chan struct{}
}
```

规则：

1. `beginAsyncOperation` 在同一把 Session 锁下捕获 Ownership Root 和 Epoch。
2. 从 Root 派生独立 child context；不能使用会被 `HandleMessage` defer cleanup 取消的同步 child。
3. Handle 注册到 map，worker defer 调用 finish 移除并 cancel。
4. Fence 取消 Root 后，所有 async child 收到 `ErrSessionOperationFenced`。
5. Registry 只保存句柄，不保存请求 payload，避免额外内存放大。
6. 锁内只做注册/移除/取消，不在锁内调用 Survey、Presence、Redis 或 Proxy。
7. `activeOperations` 使用 atomic counter，用于低基数指标。

该 registry 是 Session 内部实现，不新增公开 API。

### 6.3 需要绑定的异步路径

Phase B 最小范围：

- `runSurveyWorker`：接受 async operation context，不再使用 `contextSnapshot()`。
- `refreshPresence`：从 Ownership Root 派生或直接使用 root snapshot；每个 Presence Add 前检查 context。
- `throttledClusterRefresh` 的后台 goroutine：使用 Ownership Root，再叠加现有 10 秒 timeout。
- 后续新增 `go func` 必须声明它是 Ownership-bound、Session-owned cleanup，还是可信系统后台任务；不能默认使用 `context.Background()` 或 transport parent。

这不是重构 Session 职责，而是把现有 Ownership Root 补到异步路径。

### 6.4 操作边界

统一语义：

| 状态 | 含义 | Fence 行为 |
|---|---|---|
| REJECTED | Admission 或提交前校验失败 | 直接返回 fenced / rejected，无副作用 |
| ADMITTED | 已捕获 Epoch 并创建 context | 未开始外部调用则取消 |
| EXECUTING | 已进入业务执行 | 取消可取消调用 |
| COMMITTING | 已发出不可逆副作用请求 | 不能声称回滚 |
| COMMITTED | Redis/Proxy 已确认提交 | ACK/响应失败时返回 UNKNOWN |
| UNKNOWN | 提交后结果不可见 | 保留结果不确定性 |

Fence 不等待不合作的外部调用完成；它取消 context 并继续隔离本地 Session。外部副作用是否发生由对应子系统语义决定。

## 7. Publish 提交前 fencing 设计

### 7.1 保留原子提交

Client Session Publish 继续使用：

```text
Session operation epoch
  -> Node.publishFence(sessionID, epoch)
  -> FencedBroker.PublishFenced / PublishTransientFenced
  -> Redis Lua: validate lease + commit side effect
```

不得把 Lease 校验拆成独立 `GET` 后再写 Stream 或 PUBLISH。Redis Cluster 模式必须继续保证 Lease、seq、Stream 在同一 `{messageloop}` Slot。

### 7.2 结果不确定性分类

Redis Broker 需要区分：

1. **提交前明确拒绝**：incomplete fence、`ML_SESSION_FENCED`、Topic/Key 类型校验错误、连接在命令发出前失败。
2. **提交后结果不确定**：命令已发出但客户端超时、连接中断、服务端响应丢失、无法判断 Lua 是否执行。

第 2 类必须包装为 `ErrPublishResultUnknown`。调用方不得将其当作未提交。Persistent Publish 可通过 History/Offset 恢复；Transient Publish 无法从 History 恢复，只能保持未知。

判定原则：

- `ML_SESSION_FENCED` 在脚本副作用前返回，映射为 `ErrSessionFenced`。
- `WRONGTYPE` 等脚本前置校验错误映射为确定失败。
- `context.DeadlineExceeded`、网络超时、连接中断、Redis 返回模糊错误时映射为 UNKNOWN。
- XADD 失败且 seq 已补偿的脚本错误映射为确定失败。
- PUBLISH 失败但 XADD 已提交时，History 已提交；当前脚本忽略 PUBLISH 错误并返回成功，语义保持“History committed，live best-effort”。

### 7.3 信任边界

不把所有 Publish 绑定 Session Lease：

| 调用方 | Fence | 理由 |
|---|---|---|
| Client Session Publish | 必须 | 受 Ownership Epoch 约束 |
| Internal System Publish | 不使用 | Node 内可信系统路径 |
| Server API Publish | 不使用 | 由 Server API Principal/ACL 授权 |
| Cluster-generated Publish | 不使用 | 由集群控制面信任边界约束 |

无 fence 的路径不得伪造 Session 身份。`FencedBroker` 继续作为可选能力；Memory Broker 在收到非空 fence 时 fail-closed。

## 8. RPC Context 与 UNKNOWN 语义

### 8.1 调用链

保留：

```text
Session.HandleMessage
  -> beginOperation (epoch + ownership root)
  -> handleRPC
  -> context.WithTimeout(operationCtx, rpc_timeout)
  -> Node.ProxyRPC
  -> Proxy.RPC
```

新增边界规则：

1. Proxy 调用前 Context 已取消：返回 `proxy.ErrNotInvoked`，状态为 NOT_STARTED。
2. Proxy 已调用且 Context 因 Fence/Close 取消：返回 `ErrRPCResultUnknown`，不得声称外部回滚。
3. Proxy 自己确认未进入业务执行并返回 `ErrNotInvoked`：可视为 CANCELLED_BEFORE_COMMIT。
4. Proxy 返回成功/业务失败：按现有协议响应。
5. Proxy 忽略 Context：结果保持 UNKNOWN，MessageLoop 不替外部系统判断。

### 8.2 阻塞 Proxy 处理

`Node.ProxyRPC` 将 Proxy 调用放入 goroutine，并 select：

```text
case proxy result:
    return result
case ctx.Done():
    return ErrRPCResultUnknown / ErrNotInvoked according to invocation boundary
```

收益：

- Fence 不被永久阻塞的 Proxy 卡住。
- RPC Timeout 到期后读循环可以继续处理后续生命周期。
- Proxy 最终返回时结果被丢弃，不写回旧 Session。

限制：

- 如果 Proxy 永久不返回，包装 goroutine 无法被用户态强制回收。这不能被伪装成无泄漏。
- 契约应明确 Proxy 必须尊重 Context，或在有界时间内返回。测试覆盖“忽略 Context 但最终返回”的无泄漏场景；永久阻塞场景记录为外部实现违约，不作为 MessageLoop 可修复缺陷。

## 9. Broadcast 与 Transport Write 同步设计

### 9.1 Fence 边界

`FenceForTakeover` 的目标顺序保持：

1. Session 置 Closed。
2. 停止 heartbeat。
3. 停止 writer 并关闭 send queue。
4. 取消 Ownership Root。
5. 关闭 Transport。
6. 清理本地订阅与 Hub 映射；清理失败不恢复。

写入状态语义：

| 状态 | Fence 后结果 |
|---|---|
| 尚未调用 Send | 拒绝，状态 Closed |
| 已入队未出队 | 队列 close 返回 `ErrSessionNotAttached` |
| 已出队并进入 Write | 可能被 Transport Close 打断；若已完整写出，形成可接受重复 |
| Write 成功返回 | 旧连接可能收到消息；新 Owner 恢复 History 可能重复 |
| Write 失败 | 不记录 DeliveredOffset；Fence 不恢复 Session |

Fence 不等待任意 Transport Write。内置 Transport 的 Close 通过 deadline、fd close、stream close 或 KCP/QUIC 生命周期打断写。

### 9.2 DeliveredOffset

不变量：

1. 只有成功 Write 才可能记录 offset。
2. 旧 Session 的 offset 属于旧本地订阅，不得写入新 Session。
3. Fence 清理订阅时，不推进新 Owner 的 offset。
4. 新 Owner 从 Snapshot/History 恢复，可能重放旧连接已收到的消息。

重复处理：

- History 消息有稳定 offset；建议客户端以 `(stream epoch, offset)` 作为幂等边界。
- Publication 自带 Id 时可作为应用级去重辅助。
- 不通过修改 offset 掩盖重复。
- MessageLoop 内部错误是旧节点在 Fence 完成后又启动新 Write；协议可接受行为是同一消息在旧/新连接上重复。

### 9.3 Transport 契约

内置 Transport 必须满足：

1. `Close` 尽量打断在途 `Write`。
2. `Close` 返回后后续 `Write` 失败。
3. `Close` 不因普通写入失败死锁。
4. `Close` 有界；不能永久阻塞。

自定义 Transport 若无法满足上述契约，Session 层无法既保证无泄漏又强制回收。该限制必须写入开发文档，不能用后台 goroutine 掩盖。

## 10. API 兼容性分析

| API | Phase B 变更 | 兼容性 |
|---|---|---|
| Protobuf client protocol | 不新增字段、不改 wire format | 完全兼容 |
| SDK | 不修改；UNKNOWN 语义继续由现有错误/错误信封表达 | 兼容 |
| `Node.Publish` / `PublishTransient` | 保持签名，服务端路径不 fence | 兼容 |
| `PublishForAPI` | 保持签名与 Principal/ACL 语义 | 兼容 |
| `stream.FencedBroker` | 保持现有接口，不新增方法 | 兼容 |
| `Session.FenceForTakeover` | 保持签名，内部异步 context 修复 | 兼容 |
| `Session.AdoptLeaseVersion` / `ReactivateLease` | 保持语义和签名 | 兼容 |
| `ClusterCommandBus.SendCommand` | 不改接口；调用方传入稳定 CommandID | 兼容 |
| `ClusterCommand` | 不新增字段；继续使用现有 CommandID、Target Incarnation、LeaseVersion | 兼容 |
| Redis key layout | 不新增生产 Key；命令状态值格式内部增强 | 数据兼容 |

内部行为变化：

1. Takeover CommandID 由随机改为确定性派生。
2. Command state 的 pending 值可能增加 claim identity/fingerprint；旧 reader 只在升级窗口内遇到 pending 时可按 InProgress 处理。
3. Redis 模糊传输错误从普通 error 变为 `ErrPublishResultUnknown`；调用方应已按错误处理，不需要协议变更。
4. Async Survey / Presence / Cluster refresh 在 Fence 后会取消，属于可靠性修复。

混合版本滚动升级：

- Phase B 的内部命令状态增强由新版 bus 自解释。
- 旧版节点写入的 pending 可被新版读取为 InProgress；新版 terminal 仍带 HMAC。
- 不要求 Protobuf 或 SDK 同步升级。

## 11. Redis Cluster 兼容性

Cluster 模式继续使用共享 hash tag：

```text
ml2:{messageloop}:stream:{channel}
ml2:{messageloop}:stream:seq:{channel}
ml2:{messageloop}:pubsub:{channel}
ml2:{messageloop}:cluster:session:lease:{sessionID}
ml2:{messageloop}:cluster:session:snapshot:{sessionID}
ml2:{messageloop}:cluster:session_epoch:{sessionID}
ml2:{messageloop}:cluster:cmd:state:{commandID}
```

约束：

1. 所有多 Key Lua 参与方必须保持同一 hash tag。
2. 不将 Lease 校验拆到独立请求。
3. 不引入跨 Slot Lua。
4. 命令 state、reply、stream key 同样位于单 Slot，保证 dedupe/claim/result 的一致性。

该设计是单 Slot 兼容模式，不是数据水平分片。它支持 Redis Cluster 的运行与故障转移，但所有 MessageLoop Key 位于同一 Slot。水平分片需要重新设计 Lease 与 Stream 的原子提交边界，属于独立阶段。

## 12. 数据迁移与历史 Lease 兼容

### 12.1 同一 Redis 实例原地升级

无需迁移：

1. 旧 Lease 继续存在。
2. 第一次 Ownership CAS 时按 `current_lease_version+1` 初始化 Epoch Counter。
3. 后续从 Counter 单调分配。

### 12.2 Standalone 切换 Redis Cluster

standalone 与 Cluster 使用不同 Key/频道布局，且不支持自动迁移。切换必须作为独立运维变更处理：

1. 停止或只读旧集群写入。
2. 导出并导入 Lease、Snapshot、无 TTL Epoch Counter、Stream/seq/retained、Presence、命令状态等必要状态。
3. 保留 TTL 和 no-TTL 语义。
4. 校验每个 Session 的 `lease.lease_version <= epoch_counter`。
5. 校验 Stream offset/seq 连续性与 Broker epoch。
6. 在新 Cluster 上运行 Phase B 回归测试后再放流量。

关键映射示例：

```text
ml2:cluster:session:lease:{id}
  -> ml2:{messageloop}:cluster:session:lease:{id}

ml2:cluster:session:snapshot:{id}
  -> ml2:{messageloop}:cluster:session:snapshot:{id}

ml2:cluster:session_epoch:{id}
  -> ml2:{messageloop}:cluster:session_epoch:{id}
```

不允许只复制 Lease 而漏掉 Epoch Counter，否则切换后可能复用 fencing token。

### 12.3 Redis 数据丢失

Epoch Counter 存在 Redis 中。如果 Redis 数据集被清空且没有恢复，Counter 会重置。Phase B 不引入外部数据库；因此该场景不能声称保持全生命周期单调。运维要求：

- 生产启用持久化并验证恢复。
- 数据恢复后必须校验 `lease.lease_version <= epoch_counter`。
- 若 Counter 丢失且无法恢复，需要以已知最大 LeaseVersion 手动提升 Counter，且必须确认所有旧命令/延迟结果已过期。

这是明确限制，不是可通过代码内内存计数器解决的问题。

## 13. 测试矩阵

所有核心竞态至少 100 次循环，使用确定性 barrier/channel/atomic，不以 sleep 作为主要同步。

| 领域 | 测试 | 不变量 | 状态 |
|---|---|---|---|
| Epoch | `A/10 -> B/11 -> UNKNOWN -> B/11` | UNKNOWN 不改变 Epoch | 新增 |
| Epoch | `A/10 -> B/11 -> A/12 -> B/13 -> expiry -> A/14` | 严格单调 | 新增/扩展 |
| Epoch | Delete/recreate | Counter 保留，新 Epoch 更大 | 保留/扩展 |
| Epoch | Concurrent reclaim | 只有一个有效 Owner | 保留/扩展 |
| Takeover | Same CommandID retry resolves terminal | UNKNOWN 可收敛，不回滚 | 新增 |
| Takeover | Pending to terminal polling | Pending 不被当作失败 | 新增 |
| Takeover | Claim superseded before rollback | 不恢复旧 Owner | 新增 |
| Takeover | Delayed old command after newer epoch | 旧命令拒绝 | 保留/扩展 |
| Takeover | Node restart / old incarnation | 旧 Incarnation 命令不生效 | 新增 |
| Command Bus | Old executor cannot overwrite terminal | 终态不可变 | 新增 |
| Command Bus | Claim expired, new owner writes | 旧执行者写入失败 | 新增 |
| Operation | Fence cancels async survey before cluster command | 无旧 Owner 业务副作用 | 新增 |
| Operation | Fence cancels presence refresh | 无旧 Presence 写入 | 新增 |
| Operation | Async operation cleanup | 无泄漏、in-flight 清零 | 新增 |
| Publish | Old persistent publish after takeover | Redis Stream 无旧 Epoch 写入 | 保留 |
| Publish | Old transient publish after takeover | Pub/Sub 无旧 Epoch 发布 | 保留 |
| Publish | Redis unavailable before commit | fail-closed / UNKNOWN，不伪称提交 | 新增 |
| Publish | Script committed, response dropped | `ErrPublishResultUnknown` | 新增 |
| Publish | Lease takeover during verification | Lua 原子拒绝或提交前有效 | 保留 |
| Publish | Server-side / system publish | 不受 Session Lease 影响 | 保留 |
| RPC | Fence before proxy invocation | `ErrNotInvoked` | 保留 |
| RPC | Fence while proxy executing | `ErrRPCResultUnknown` | 保留 |
| RPC | Non-cancellable proxy eventually returns | 无泄漏，结果未知 | 新增 |
| RPC | Timeout concurrent with fence | 语义不混淆 | 新增 |
| Broadcast | Before enqueue | Fence 后拒绝 | 保留 |
| Broadcast | Already enqueued | 队列 close 丢弃并返回错误 | 保留 |
| Broadcast | In-flight write each transport | Close 打断或有界完成 | 保留/扩展 |
| Broadcast | Fence after write completes | 可接受重复，不污染 offset | 保留 |
| Transport | Concurrent Fence/Close | 不死锁、不泄漏 | 保留 |
| Cluster | Key hash-tag layout | 所有多 Key Lua 同 Slot | 保留 |
| Cluster | Command state / result in one slot | claim/result 一致 | 保留 |

Redis 响应丢失测试应通过真实 Redis 加确定性 TCP proxy 实现：proxy 转发 Lua 请求，确认 Redis 返回后丢弃响应并关闭连接。不得用 Mock 结果冒充真实 Redis 结论。

执行命令：

```powershell
$env:MESSAGELOOP_TEST_REDIS_ADDR='127.0.0.1:6379'
$env:MESSAGELOOP_TEST_REDIS_REQUIRED='1'

go test ./internal/cluster ./internal/runtime ./internal/session ./pkg/redisbroker ./internal/proxy
go test -race ./internal/cluster ./internal/runtime ./internal/session ./pkg/redisbroker ./internal/proxy
go test ./...
go vet ./...
```

如需 Redis Cluster 测试，使用独立三主 Cluster 环境，不复用开发 standalone Redis。

## 14. 可观测性设计

新增低基数指标：

| 指标 | 用途 |
|---|---|
| `session_takeover_unknown_total{outcome}` | UNKNOWN 后收敛结果：resolved / pending / stale / target_dead |
| `session_takeover_command_dedupe_total{stage}` | send / owner / timeout dedupe 命中 |
| `cluster_command_result_conflict_total{kind}` | claim lost / terminal exists / stale writer |
| `session_operation_fenced_total{kind}` | synchronous / survey / presence / cluster_refresh |
| `session_async_operations_inflight` | 当前异步 Operation 数 |
| `session_publish_result_unknown_total{kind}` | persistent / transient |
| `session_rpc_result_unknown_total` | Fence 截断的外部调用 |
| `transport_write_interrupted_total{transport}` | Close/Fence 打断在途写 |
| `session_fence_duration_seconds` | Fence 耗时直方图 |

禁止：

- 将 SessionID、NodeID、IncarnationID、Channel 作为 Prometheus label。
- 在高频 Publish/RPC 路径输出 debug 日志。
- 为每个 Operation 输出结构化日志。

Warn/Error 日志可包含 command ID、session ID、epoch 与 target incarnation，但必须限制在异常路径。

## 15. 风险与未解决问题

| 风险 | 影响 | 处理 |
|---|---|---|
| Redis 数据清空且无备份 | Epoch Counter 重置，可能复用 fencing token | 运维持久化/恢复；无法在无外部存储约束内完全消除 |
| Redis Cluster 单 Slot | 不提供数据水平分片 | 记录为容量边界，不在 Phase B 扩大架构 |
| 永久阻塞 Proxy | 包装 goroutine 无法强制回收 | 文档化 Proxy 契约；测试最终返回场景 |
| 自定义 Transport Close 永久阻塞 | Session 层无法无泄漏强制回收 | 文档化 Transport 契约；内置四 Transport 必须测试 |
| Command result TTL 过期 | same-command 重试可能重执行 | 仅对 Directory 校验的幂等 Ownership 命令安全；普通命令不自动重试 |
| Epoch Counter 永久增长 | Redis Key 数量增长 | Phase B 不清理；归档需独立协议 |
| 外部 RPC 业务幂等 | 无法提供 exactly-once | 保留 UNKNOWN，不引入通用幂等存储 |
| Cluster failover / network partition | 未完成真实故障注入 | Stage 2 后仍可能列为未覆盖，不虚报结论 |
| Phase C Gap Recovery | 与本阶段边界重叠 | 明确排除，不做 offset gap 修复 |

待评审问题：

1. Same-command reconciliation 的 bounded 等待预算建议使用现有 `defaultCommandTimeout`，是否需要在配置层暴露上限。
2. Command pending state 是否必须包含 command fingerprint，还是仅包含 claim identity 已足够；安全上建议包含 fingerprint。
3. `ErrPublishResultUnknown` 是否需要在客户端错误信封中使用专用 code；建议 Phase B 不改公开协议，先保留内部错误语义。
4. Epoch Counter 归档策略是否放入 Phase C 后的容量治理，Phase B 仅记录增长风险。

## 16. 最小代码修改清单

Stage 2 通过评审后，按以下顺序实施；每个子阶段先写测试，再改生产代码。

### 16.1 Ownership Epoch 与 Directory

预期生产代码修改：

- 无。当前 Directory 已满足 Phase B 不变量。

新增/扩展测试：

- 完整 Epoch 序列、过期、删除重建、并发 claim、Node Restart。

### 16.2 Takeover Coordination

生产代码：

- `internal/runtime/cluster_resume.go`
  - 派生稳定 Takeover/Reactivate CommandID。
  - UNKNOWN 后 bounded same-command retry。
  - Rollback 前重新验证 Directory 仍等于本次 Claim。
- `pkg/redisbroker/cluster_command_bus.go`
  - Pending claim 增加执行者/fingerprint。
  - Terminal result 条件写入且不可覆盖。

测试：

- same-command terminal/pending/stale/target-dead。
- Node Restart。
- 旧执行者不能覆盖 terminal。

### 16.3 Operation Lifetime

生产代码：

- `internal/session/operation.go`
  - 增加 internal async operation handle/registry 与 active count。
- `internal/session/client.go`
  - `runSurveyWorker` 接受 async context。
  - `refreshPresence`、`throttledClusterRefresh` 使用 Ownership Root。
- `internal/session/session.go`
  - 提供 root snapshot/async admission helper，锁语义保持不变。

测试：

- Fence cancels async survey/presence/cluster refresh。
- Async handle cleanup 与 100 次 Close/Fence 并发。

### 16.4 Publish Fencing

生产代码：

- `pkg/redisbroker/redis.go`
  - 将已发出提交命令后的超时/连接中断/模糊 Redis 错误映射为 `ErrPublishResultUnknown`。
- `internal/session/client.go`
  - 保留现有 ACK 丢失 UNKNOWN 包装，确保上游错误类型不被吞掉。

测试：

- 真实 Redis + TCP proxy 丢弃已提交响应。
- Persistent/Transient、Redis 不可用、服务端发布兼容。

### 16.5 RPC Cancellation

生产代码：

- `internal/runtime/node.go`
  - Proxy 调用改为 bounded select，不等待忽略 Context 的阻塞调用。

测试：

- 未调用、执行中、已提交、Timeout、Fence/Close 并发、最终返回的非可取消 Proxy。

### 16.6 Broadcast / Transport

生产代码：

- 预期无核心修改；仅在测试发现内置 Transport 边界缺口时做最小修复。
- 如需修改，必须按 Transport 分别提交，不引入新抽象层。

测试：

- WS/gRPC/QUIC/KCP 的 before-enqueue、already-enqueued、in-flight、Fence/Close 并发。

### 16.7 Observability 与文档

生产代码：

- `internal/metrics/metrics.go` 增加低基数指标。
- 对应调用点只计数，不打高基数 label。

交付：

- `docs/testing/phase-b-session-ownership-report.md`
- `docs/testing/phase-b-session-ownership-race.log`
- `docs/testing/phase-b-session-ownership-full-test.log`

## 17. Stage 2 实施顺序与停止条件

1. Epoch/Directory 回归测试：确认现有实现仍满足不变量。
2. Takeover CommandID、same-command reconciliation、终态条件写入。
3. Async Operation Registry 与 Survey/Presence/Cluster refresh 绑定。
4. Publish result UNKNOWN 分类。
5. Proxy bounded invocation。
6. Broadcast/Transport 矩阵补齐。
7. Metrics、100 次竞态循环、Race Detector、全量测试和报告。

停止条件：

- 任一核心不变量无法在不引入新外部服务或新架构层级的情况下满足时，停止实现，更新本文档风险与设计选项，等待再次评审。
- 发现需要 Phase C Gap Recovery 才能解决的 offset/gap 语义时，不混入 Phase B。
- Redis Cluster failover 或网络分区测试无法执行时，如实列为未覆盖，不得用 standalone Mock 结果替代结论。

## 18. 评审结论区

待评审：

| 项目 | 评审结果 |
|---|---|
| Ownership Epoch 复用现有 Directory 方案 | 待评审 |
| 稳定 CommandID 与 same-command retry | 待评审 |
| Command terminal 条件写入 | 待评审 |
| Async Operation Registry 范围 | 待评审 |
| Publish UNKNOWN 分类 | 待评审 |
| Proxy bounded invocation 契约 | 待评审 |
| 测试矩阵与 100 次循环预算 | 待评审 |

评审通过后进入 Stage 2；Stage 1 到此停止。
