# MessageLoop Phase A Final Review — Current Main Re-audit

本报告对 MessageLoop 当前 `main` 分支重新审计 Phase A 遗留可靠性问题。所有结论均基于当前源码与实际测试结果，不沿用历史审查结论。本阶段不修改生产代码，仅新增审计测试文件与本文档。

## 证据标签与状态定义

证据标签：

| 标签 | 含义 |
| --- | --- |
| `CONFIRMED` | 源码与测试均能证明。 |
| `CONDITIONAL` | 只在明确前提下成立，或仅在特定运维条件下成立。 |
| `NOT VERIFIED` | 源码给出风险/边界，但现有测试不足以证明。 |
| `NOT APPLICABLE` | 当前产品边界不要求支持。 |

状态枚举（每项审查问题只取一个）：

| 状态 | 含义 |
| --- | --- |
| `FIXED` | 当前源码已修复，并有有效测试证明。 |
| `PARTIALLY FIXED` | 部分修复，仍有明确缺口。 |
| `NOT FIXED` | 问题仍然存在。 |
| `NOT VERIFIED` | 缺少足够证据。 |
| `OPERATIONAL BOUNDARY` | 需要基础设施或运维保证。 |
| `NOT APPLICABLE` | 架构变化后不再适用。 |

> 注意：`pkg/redisbroker/phase_a_audit_test.go`、`internal/session/phase_a_audit_test.go`、`pkg/transport/grpc/handler_lifecycle_audit_test.go` 与 `internal/runtime/phase_a_audit_test.go` 中的 `TestAudit_*` 测试按**当前缺陷行为**断言。它们 `PASS` 表示“缺陷仍可确定性复现”，不是“问题已修复”。

---

## A. 审查基线

| 项目 | 值 |
| --- | --- |
| Branch | `main` |
| HEAD commit | `a2b333c88414598407c65e55a6010533055facfe`（`docs: add phase A final review`） |
| Version | `v1.4.0-rc.2-23-ga2b333c` |
| Working tree | 审查开始时仅有 4 个未跟踪审计测试文件；本轮新增 `internal/runtime/phase_a_audit_test.go` 与本报告；无生产代码修改 |
| 历史审查基线 | `cbfb4e635a47d62506a3e7b182fb92adea9041ac` |
| 历史审查报告 | `docs/testing/phase-a-final-review.md` |
| 审查范围 | PA-01 ~ PA-07、三项交叉审查（Ownership Token / UNKNOWN / Fence 与异步任务） |
| 非目标 | 修改生产代码、架构重构、新增功能、开始下一阶段修复 |

基线 `cbfb4e6..HEAD` 之间的提交：

```text
a2b333c docs: add phase A final review
67973bc docs: add session ownership reliability design
09da616 docs: define delivery offset semantics
2a72531 feat: support Redis Cluster
```

审查期间使用的运行时环境：

- Go `go1.26.5 windows/amd64`
- Docker `29.10.2`
- Redis standalone `7.4.12`：`phasea-redis-standalone`，`127.0.0.1:6379`
- Redis Cluster（3 主）：`phasea-redis-7000/7001/7002`，`192.168.100.163:7000-7002`，槽位 `0-5460`、`5461-10922`、`10923-16383`

---

## B. 总体结论

### 状态统计（七项审查问题）

| 状态 | 数量 | 对应项 |
| --- | ---: | --- |
| `FIXED` | 0 | — |
| `PARTIALLY FIXED` | 3 | PA-03、PA-04、PA-07 |
| `NOT FIXED` | 3 | PA-02、PA-05、PA-06 |
| `NOT VERIFIED` | 0 | —（作为子项/子路径存在，见各节） |
| `OPERATIONAL BOUNDARY` | 1 | PA-01 |
| `NOT APPLICABLE` | 0 | — |

本轮未发现 P0 问题。P1 未解决项：PA-01（数据恢复边界）、PA-02（same-owner 延迟删除）、PA-03（无 OperationID/幂等）、PA-04（gRPC handler Recv pump goroutine 泄漏）。P2 未解决项：PA-05（Presence/Occupancy fencing）、PA-06（Lua 补偿失败）、PA-07（Cluster 故障转移路径未验证）。

### 总表

| ID | 主题 | 最终状态 | 优先级 | 主要证据标签 | 结论摘要 |
| --- | --- | --- | ---: | --- | --- |
| PA-01 | Ownership Epoch 永久单调性 | `OPERATIONAL BOUNDARY` | P1 | `CONFIRMED` / `CONDITIONAL` | Redis 数据保留期间严格单调；故障转移写丢失、AOF/RDB 回退、旧备份恢复、数据集清空后无法保证永不复用，依赖运维流程。 |
| PA-02 | Delayed Same-Owner Delete | `NOT FIXED` | P1 | `CONFIRMED` | `DeleteSessionLeaseIfOwner` 仍只比较 `node_id`/`incarnation_id`，确定性测试证明旧 Epoch 的延迟删除会删掉同一 Node 新 Epoch 的 Lease。 |
| PA-03 | Publish Result Unknown | `PARTIALLY FIXED` | P1 | `CONFIRMED` / `NOT VERIFIED` | ACK 发送失败已有 `ErrPublishResultUnknown`；但 `IdempotencyKey` 被忽略，无稳定 OperationID 与服务端去重，Redis 响应丢失仍是普通错误。 |
| PA-04 | Real gRPC Worker Lifecycle | `PARTIALLY FIXED` | P1 | `CONFIRMED` | 历史“真实 gRPC Worker 退出”缺口已用真实 bufconn stream 证明修复；但 gRPC Handler 的 Recv pump 在服务端断开后阻塞在无缓冲 `recvCh` 发送上，确定性测试证明 goroutine 泄漏。 |
| PA-05 | Presence / Occupancy Fencing | `NOT FIXED` | P2 | `CONFIRMED` | Session 派生的 presence/occupancy 提交点不带 Ownership Token、不校验 Lease；确定性测试证明旧 owner 的延迟 leave 会删除新 owner 的 presence 并发布 occupancy。 |
| PA-06 | Redis Lua Compensation Failure | `NOT FIXED` | P2 | `CONFIRMED` | `XADD` 失败后若补偿命令自身失败，`INCR seq` 不会回滚；ACL 拒绝场景的确定性测试证明 seq 遗留递增、Stream 为空，且无修复/隔离策略。 |
| PA-07 | Redis Cluster Compatibility | `PARTIALLY FIXED` | P2 | `CONFIRMED` / `NOT VERIFIED` | 共享 `{messageloop}` hash tag + 单 Slot 设计成立，真实 3 主 Cluster 集成测试通过；真实故障转移、MOVED/ASK、Slot 迁移、连接池异常路径未验证。 |

---

## C. 七项问题逐项审查

### PA-01：Ownership Epoch 永久单调性

**最终状态：`OPERATIONAL BOUNDARY`　优先级：P1**

#### 1. 历史问题描述

Epoch Counter 持久化在 Redis 中。正常运行时 Lease 过期/删除/重建、Rollback、Node 重启、Snapshot 恢复均不复用 Epoch；但 Redis 主从切换、异步复制丢失、AOF/RDB 回退、旧备份恢复、数据集清空后是否仍能保证“生命周期内永不复用”，需要区分代码保证与运维保证。

#### 2. 当前实现位置

| 角色 | 位置 |
| --- | --- |
| Node Epoch key（无 TTL，位于 lease 扫描前缀之外） | `pkg/redisbroker/cluster_directory.go:45-51` |
| Node Epoch 分配（`INCR`） | `pkg/redisbroker/cluster_directory.go:53-65`（`NextNodeEpoch`） |
| Session Epoch key（无 TTL，位于 lease/snapshot 扫描前缀之外） | `pkg/redisbroker/cluster_directory.go:90-96` |
| Session Epoch 显式分配（`INCR`） | `pkg/redisbroker/cluster_directory.go:67-80`（`NextSessionEpoch`） |
| Lease CAS + Epoch 分配 Lua | `pkg/redisbroker/cluster_directory.go:183-231` |
| Lease+Snapshot CAS + Epoch 分配 Lua | `pkg/redisbroker/cluster_directory.go:255-306` |
| CAS 入口（lease-only / state） | `pkg/redisbroker/cluster_directory.go:131`、`:315-360` |
| 普通 Lease 删除（不改 Epoch） | `pkg/redisbroker/cluster_directory.go:381-395` |
| Rollback（分配新 Epoch 并重新激活旧 owner） | `internal/runtime/cluster_resume.go:170-204` |
| Takeover/Reactivate CommandID（每次随机） | `internal/runtime/cluster_resume.go:193`、`:208` |
| Node Incarnation 启动分配 | `cmd/server/main.go:218-232` |
| 设计文档：数据迁移 + 数据丢失边界 | `docs/design/session-ownership-reliability.md:603-647` |

#### 3. 实际调用链

Node Incarnation：

1. `cmd/server/main.go` 构造 Redis Session Directory，并检查其实现 `cluster.NodeEpochAllocator`。
2. 启动时调用 `NextNodeEpoch(ctx, nodeID)`。
3. Redis 执行 `INCR ml2:cluster:node_epoch:{nodeID}`（standalone）/ `ml2:{messageloop}:cluster:node_epoch:{nodeID}`（Cluster）。
4. 十进制 Epoch 通过 `cluster.FormatNodeEpoch` 成为本进程 `IncarnationID`。
5. 若 `INCR` 失败则拒绝启动，不回退到随机 ID。

Session Ownership 转换：

1. `syncClusterSessionState`（`internal/runtime/cluster_state.go:191-257`）读取当前 Lease。
2. 第一次注册：`CompareAndSwapSessionState(expected=nil, ...)`。
3. 刷新：`CompareAndSwapSessionState(expected=current, ...)`。
4. Lua 内比较 `session_id`、`node_id`、`incarnation_id`、`lease_version` 四字段。
5. 非 same-fence refresh 时执行 `INCR session_epoch:{sessionID}`，并以 `max(INCR 结果, current.lease_version+1, desired.lease_version)` 为下限（必要时 `SET` 抬升 Counter）。
6. 同一脚本内 `SET lease ... PX leaseTTL`，可选 `SET snapshot ... PX snapshotTTL`。
7. 返回实际分配的 Epoch，调用方 `AdoptLeaseVersion`。

Rollback：

1. 仅当 Takeover 结果是“显式失败”时调用 `rollbackSessionTakeover`（`cluster_resume.go:125-139`）。
2. Rollback 也是一次所有权变更：构造新版本 Lease，通过 CAS 分配新 Epoch（`cluster_resume.go:174-204`）。
3. 以新 Epoch 发送 `ReactivateLease` 命令。

#### 4. 当前实现行为与已确认保证

| 发现 | 标签 | 证据 |
| --- | --- | --- |
| Lease TTL 与 Epoch Counter 分离：脚本中 `PX` 只作用于 Lease/Snapshot key，Epoch key 无 TTL；Epoch key 不在 Lease/Snapshot 扫描前缀中 | `CONFIRMED` | `cluster_directory.go:94-96`、`:183-231`、`:255-306`；`TestLeaseDeleteRecreateEpochMonotonic`、`TestRedisBroker_Epoch_PersistedAcrossRestart` |
| 正常运行期间（Redis 数据保留）Lease 过期、删除、重建、Rollback、Snapshot CAS、同 Node 重连均严格递增 Epoch | `CONFIRMED` | 现有测试 `TestLeaseExpirationReclaimEpochMonotonic`、`TestLeaseDeleteRecreateEpochMonotonic`、`TestTakeoverRollbackEpochMonotonic`；本轮定向运行全部 PASS |
| Node Incarnation 在 Redis 数据保留时跨重启严格递增（`INCR`，不回退随机值） | `CONFIRMED` | `cmd/server/main.go:218-232` |
| 同一 Fence 刷新保持 `lease_version` 不变（有意设计，不是复用新所有权） | `CONFIRMED` | `cluster_directory.go:202-210`、`:274-282` |
| 旧 Epoch 的延迟 Takeover/普通命令被四字段校验拒绝 | `CONFIRMED` | `TestDelayedTakeoverCommandAfterRollback`、`TestDelayedOrdinaryCommandRejectedByDirectoryEpoch` |
| Snapshot 写入与 Epoch 分配在同一 Lua 脚本内原子完成，失败比较不写 Snapshot | `CONFIRMED` | `cluster_directory.go:255-306`；`TestRedisCluster_StateCASAndMonotonicEpoch` |

#### 5. 保证成立的前提条件

- Redis 保留 `node_epoch`、`session_epoch` Counter key 的真实数据。
- 生产启用持久化（AOF/RDB）并经过实际恢复验证；复制链路不会在 failover 时丢失已确认的 Counter 写入。
- 运维不执行 `FLUSHDB`、手工删除 Counter、从旧备份恢复、或将 Counter 回退。
- 运维不在数据丢失后复用显式 Incarnation ID。
- 运维在从旧备份/Snapshot 恢复后校验并修复 `lease.lease_version <= epoch_counter`（文档要求，非运行时自动校验）。

#### 6. 与历史版本的差异

- 历史审查基线为 Standalone Redis；当前 `main` 新增 Redis Cluster 支持，Epoch key 在 Cluster 模式下位于共享 `{messageloop}` hash tag 前缀下（`pkg/redisbroker/options.go:19-31`、`:112-125`），继续与 Lease/Snapshot 同 Slot 原子执行。
- 当前 `main` 新增设计文档 `docs/design/session-ownership-reliability.md`，明确写出“数据丢失后不能声称全生命周期单调”与迁移/恢复校验要求（`:603-647`）。
- 未新增任何“外部持久化 Counter”或自动灾难恢复实现；保证边界仍由 Redis 持久化与运维流程承担。

#### 7. 失败路径分析

| 场景 | 当前行为 | 标签 |
| --- | --- | --- |
| 正常 Redis 进程重启（数据保留） | Counter 保留，继续递增 | `CONFIRMED` |
| Redis 主从 failover 且复制写已确认 | 取决于 Redis 复制与 `min-replicas`/AOF 配置；代码无额外保证 | `CONDITIONAL` |
| Redis 主从 failover 且异步复制丢失写入 | Counter 可能回退到旧值，Epoch 可能复用 | `CONDITIONAL`（运维边界） |
| AOF/RDB 回退、从旧备份恢复 | Counter 可能回退；`lease_version` 可能大于 Counter | `CONDITIONAL`（依赖恢复后校验） |
| `FLUSHDB` / 手工删除 Counter / 整个数据集丢失 | Counter 重置为 1，Epoch 复用；文档明确 Phase B 不引入外部 DB，不声称全生命周期单调 | `OPERATIONAL BOUNDARY` |
| Counter 丢失但当前 Lease 仍在 | 下一次新所有权 CAS 用 `current.lease_version+1` 抬升 Counter（自愈该次分配），但之前已观察过的 Epoch 仍可能被复用 | `CONDITIONAL` |
| Snapshot 恢复后未校验 `lease.lease_version <= epoch_counter` | 无运行时校验；文档只在 §12.2/§12.3 要求运维校验 | `NOT VERIFIED`（运维流程未在代码/测试中验证） |
| 灾难恢复流程是否实际可执行 | 文档给出操作要求与 Key 映射，但没有自动化工具或演练测试 | `CONDITIONAL` |

#### 8. 测试覆盖

已覆盖（本轮实际运行 PASS）：

- `TestTakeoverRollbackEpochMonotonic`
- `TestTakeoverUnknownFinalStateDoesNotRollback`
- `TestDelayedTakeoverCommandAfterRollback`
- `TestDelayedOrdinaryCommandRejectedByDirectoryEpoch`
- `TestLeaseExpirationReclaimEpochMonotonic`
- `TestLeaseDeleteRecreateEpochMonotonic`
- `TestTakeoverRace_OldSessionPublish` / `TestTakeoverRace_OldSessionPublishTransient`
- `TestRedisCluster_StateCASAndMonotonicEpoch`

未覆盖：

- Redis 重启且持久化关闭（数据集丢失）。
- Primary failover 丢失未复制写入。
- AOF/RDB 回退或从旧备份恢复。
- `FLUSHDB`、Counter key 删除、手工回退。
- Snapshot 恢复后的 `lease_version <= epoch_counter` 校验。
- 数据丢失后复用显式 Incarnation。

#### 9. 未解决风险

“生命周期内永不复用”不是纯代码可保证的属性：当前实现只保证 **Redis 保留 Counter 数据期间** 的严格单调。数据恢复后的单调性必须由运维流程（持久化、复制确认、恢复后校验与抬升）承担，属于明确的 `OPERATIONAL BOUNDARY`。文档已如实声明该边界，不应将代码保证扩展解读为“任何数据恢复场景都不会复用”。

---

### PA-02：Delayed Same-Owner Delete

**最终状态：`NOT FIXED`　优先级：P1**

#### 1. 历史问题描述

`DeleteSessionLeaseIfOwner` 只比较 `NodeID` 与 `IncarnationID`，不比较 `LeaseVersion`。旧生命周期的延迟 Delete 可能删除同一 Node 新 Epoch 的 Lease。

#### 2. 当前实现位置

| 角色 | 位置 |
| --- | --- |
| Compare-and-delete Lua（仅比较 `node_id`、`incarnation_id`） | `pkg/redisbroker/cluster_directory.go:405-425` |
| Go API（无 lease version 参数） | `pkg/redisbroker/cluster_directory.go:427-451` |
| 接口定义（无 lease version） | `internal/cluster/state.go:116-128` |
| 调用点：Session 删除 | `internal/runtime/cluster_state.go:278-319`（调用 `:310-313`） |
| 调用点：Repairer `onLeave` | `internal/runtime/cluster_repair.go:391-435`（调用 `:417-418`） |
| 模拟目录（同样只比较 node/incarnation） | `internal/cluster/sim/directory.go:218-236`（比较 `:227`） |
| 无 owner-deleter 时的普通删除回退 | `internal/runtime/cluster_state.go:314`、`internal/runtime/cluster_repair.go:430` |

#### 3. 实际调用链

Session 关闭路径：

1. `Session.Close` / 清理逻辑调用 `deleteClusterSessionState`。
2. `GetSessionLease` 预检：若 Lease 未过期且属于其它 `(node, incarnation)` 则直接返回（`:289-297`）。
3. 若目录实现 `SessionLeaseOwnerDeleter`，调用 `DeleteSessionLeaseIfOwner(ctx, sessionID, n.ClusterNodeID(), n.ClusterIncarnationID())`（`:310-313`）。
4. Redis 执行 `deleteSessionLeaseIfOwnerScript`：`GET` Lease → `cjson.decode` → 仅比较 `node_id` 与 `incarnation_id` → `DEL`（`:415-425`）。
5. 成功后清理 Snapshot、同步用户索引。

Repairer 路径：

1. `onLeave(nodeID, incarnationID)` 列出 Session Lease。
2. 过滤 `lease.NodeID == nodeID && lease.IncarnationID == incarnationID`。
3. 调用 `DeleteSessionLeaseIfOwner(ctx, lease.SessionID, lease.NodeID, lease.IncarnationID)`（`:418`）。

#### 4. 当前实现行为与已确认保证

| 发现 | 标签 | 证据 |
| --- | --- | --- |
| 跨 Node / 跨 Incarnation 的接管与 Delete 之间已原子比较，不会删除新 owner 的 Lease | `CONFIRMED` | `cluster_owner_delete_test.go` 等现有测试；本轮 `pkg/redisbroker` 全包 PASS |
| **同一 Node + 同一 Incarnation、但不同 LeaseVersion（新 Epoch）的 Lease 会被旧 Delete 删除** | `CONFIRMED` | 新增确定性测试 `TestAudit_DelayedSameOwnerDeleteDeletesNewerLease`（`pkg/redisbroker/phase_a_audit_test.go:18-56`） |
| 缺陷成立序列：Epoch 10 Lease → 新 Epoch 11 Lease → 旧 `DeleteSessionLeaseIfOwner(session, "node-a", "inc-a")` → 成功删除 Epoch 11 Lease，`GetSessionLease` 返回 `nil` | `CONFIRMED` | 同上；测试 PASS 表示缺陷可复现 |

确定性测试实际执行的关键断言：

```text
CompareAndSwapSessionLease(nil → lease v10)         -> ok
CompareAndSwapSessionLease(v10 → lease v11)         -> ok
DeleteSessionLeaseIfOwner(session, "node-a", "inc-a") -> deleted == true   (缺陷)
GetSessionLease(session)                             -> nil               (缺陷)
```

#### 5. 保证成立的前提条件

当前“不会删除其它 owner Lease”的保证只在 **`(node_id, incarnation_id)` 发生变化** 时成立。只要所有权变化发生在同一 Node 进程生命周期内（同一 NodeID + IncarnationID），该保护不成立。

#### 6. 与历史版本的差异

- 历史审查基线中该问题标为 `NOT VERIFIED`，因为没有延迟旧 Delete 与同 Node 新 Epoch Lease 并发的确定性测试。
- 当前 `main` 的 Lua 与接口签名均未变化（仍无 `lease_version`），但本轮新增测试把该风险从“推测”提升为 `CONFIRMED`，因此最终状态为 `NOT FIXED`（符合任务要求：“如果只比较 NodeID / IncarnationID，即使现有测试通过，也必须判定为未修复”）。

#### 7. 失败路径分析

1. Node A / Incarnation `inc-a` 在 Epoch 10 持有 Session。
2. 旧 Session 关闭/清理流程已读取或已生成删除请求，但请求被延迟（调度、网络、重试、Repairer 扫描快照滞后等）。
3. 同一 Node A 重新建立该 Session，CAS 将 Lease 分配到 Epoch 11（`node-a` / `inc-a`）。
4. 旧 Epoch 10 的删除请求到达：Lua 只看到 `node_id == node-a && incarnation_id == inc-a`，判定匹配并 `DEL`。
5. 结果：当前有效的 Epoch 11 Lease 被删除；后续其它 Node 可以对该 Session 进行首次 Claim/Takeover，出现双活或错误接管窗口。

触发场景不要求节点崩溃：同一进程内会话关闭与重新连接、或 Repairer 对同一 incarnation 的滞后扫描均可触发。

#### 8. 测试覆盖

已覆盖：

- 新增 `TestAudit_DelayedSameOwnerDeleteDeletesNewerLease`（确定性证明缺陷）。
- 既有跨 owner 删除保护测试。

未覆盖（修复后应补充）：

- 修复后的延迟同 owner 删除必须保留新 Lease。
- `clusterRepairer.onLeave` 与同一 incarnation 新 Lease 的并发测试。
- Sim Directory 与 Redis Directory 行为一致性回归测试。

#### 9. 未解决风险

`DeleteSessionLeaseIfOwner` 的 Ownership Token 不完整。删除路径是两个最敏感的副作用（释放所有权）之一，却比 CAS/Publish 少比较一个字段，属于 P1 正确性缺口。

---

### PA-03：Publish Result Unknown

**最终状态：`PARTIALLY FIXED`　优先级：P1**

#### 1. 历史问题描述

Redis Publish 脚本执行成功但响应丢失时，调用方只能收到普通错误；客户端无法区分“确定未提交 / 确定已提交 / 可能已提交但无法确认”。同时需要稳定 OperationID 与服务端去重，避免客户端重试造成重复消息。

#### 2. 当前实现位置

| 角色 | 位置 |
| --- | --- |
| Protocol `Publish.idempotency_key = 6` | `proto/messageloop/client/v2/service.proto:139-146` |
| 服务端构造 Publication（未读取 `idempotency_key`） | `internal/session/client.go:1247` |
| 平台缺口文档（v1.x 服务端忽略该字段） | `docs/design/v1.0-platform-gaps.md`（`Publish` / `idempotency_key` 条目） |
| `ErrPublishResultUnknown` 定义 | `internal/session/operation.go:16-19` |
| Operation Scope / 租约版本快照 | `internal/session/operation.go:25-95`、`:108-113` |
| Persistent / Transient Publish 处理 | `internal/session/client.go:1255-1304` |
| ACK 发送失败包装为 UNKNOWN | `internal/session/client.go:1284-1285`（transient）、`:1301-1302`（persistent） |
| Publish Fence 构造 | `internal/runtime/node.go:731-746` |
| Fenced dispatch（broker 不支持时 fail-closed） | `internal/runtime/node.go:748-782`、`:795-805` |
| Persistent 脚本与执行 | `pkg/redisbroker/redis.go:343-377`（unfenced）、`:394-438`（fenced）、`:471-563`（`PublishFenced`） |
| Transient 脚本与执行 | `pkg/redisbroker/redis.go:447-458`、`:608-648` |
| Broker 错误映射（普通错误直接返回） | `pkg/redisbroker/redis.go:531-536`、`:638-646` |
| Command Bus 去重（仅 CommandID 级） | `pkg/redisbroker/cluster_command_bus.go:454` |
| Takeover / Rollback 每次新随机 CommandID | `internal/runtime/cluster_resume.go:193`、`:208` |

#### 3. 实际调用链

Persistent Publish：

1. `Session.handlePublish` 完成鉴权、限流、Namespace/Channel 校验与 ACL/Proxy 授权。
2. `PublicationFromPayloadV2(in.Id, nil, publish.Payload)` 构造 Publication；`publish.IdempotencyKey` 未被读取或传递。
3. 取 `leaseVersion`：优先 `operationLeaseVersion(ctx)`，否则 `SnapshotIdentity().LeaseVersion`。
4. 若 `context.Cause(ctx)` 已被 Fence 则直接返回 cause。
5. `PublishForSession` → `Node.publishFence(sessionID, leaseVersion)` 构造四字段 Fence → `PublishFenced`。
6. Redis 执行单个 Lua：`GET lease` → 四字段比较 → 类型预检 → `INCR seq` → `XADD` → `PEXPIRE` → `PUBLISH` → 返回 `{seq, streamID}`。
7. 成功后 `Session.Send` 发送 `PublishAck`；若发送失败，返回 `ErrPublishResultUnknown`。
8. 若第 6 步 Redis 命令本身超时/断连/响应丢失，`PublishFenced` 直接返回普通 `err`（`:531-536`），不是 UNKNOWN。

Transient Publish：

1. 同上直到第 4 步。
2. `PublishTransientForSession` → fenced transient 脚本：`GET lease` → 四字段比较 → `PUBLISH`。
3. `PublishAck` 发送失败返回 `ErrPublishResultUnknown`（`:1285`）。
4. Redis 命令超时/断连/响应丢失返回普通 `err`（`:642-646`）。

#### 4. 当前实现行为与已确认保证

| 发现 | 标签 | 证据 |
| --- | --- | --- |
| 提交已成功、仅 ACK 发送失败时，persistent 与 transient 均返回 `ErrPublishResultUnknown` | `CONFIRMED` | `internal/session/client.go:1284-1285`、`:1301-1302`；现有测试 `TestSession_PublishCommittedAckFailureIsUnknown`（`internal/session/operation_fence_test.go:194-220`） |
| Publish 的 Lease 校验与历史/实时副作用在同一 Redis Lua 中原子完成 | `CONFIRMED` | `pkg/redisbroker/redis.go:394-438`、`:447-458`；`TestRedisFencedPublish_ValidatesLeaseAtomically`、`TestTakeoverRace_OldSessionPublish*` |
| `IdempotencyKey` 被服务端忽略；相同 key 重试会再次发布，产生重复副作用 | `CONFIRMED` | 新增 `TestAudit_IdempotencyKeyIgnored_PublishTwice`（`internal/session/phase_a_audit_test.go:13-43`），persistent 与 transient 均发布 2 次 |
| 不存在稳定 OperationID、Publication/Seq/Stream 关联表或去重 TTL | `CONFIRMED` | 源码无相关实现；`in.Id` 仅用于 ACK 关联，未持久化 |
| Command Bus 的 CommandID 去重不能用于 Publish；且 Takeover/Rollback 每次生成新随机 CommandID，重试不具备命令级幂等 | `CONFIRMED` | `cluster_command_bus.go:454`、`cluster_resume.go:193`、`:208` |
| Redis 请求超时、连接断开、响应丢失被当作普通错误返回，未区分“确定未提交/可能已提交” | `CONFIRMED`（源码路径） / `NOT VERIFIED`（无响应丢失确定性测试） | `pkg/redisbroker/redis.go:531-536`、`:638-646` |
| Redis Cluster 模式下 fenced publish 的单 Slot 原子性 | `CONFIRMED` | `TestRedisCluster_FencedPublishAndTakeover`（真实 3 主 Cluster） |

#### 5. 保证成立的前提条件

- `ErrPublishResultUnknown` 语义成立的前提：`PublishForSession` / `PublishTransientForSession` 已返回成功，仅 ACK 未送达。
- 幂等性（若未来实现）需要稳定 OperationID、服务端去重记录、覆盖实际重试窗口的保留期，以及多 Node 并发的同 Slot 原子检查；当前三者均不存在。
- Redis 响应丢失路径下没有区分语义，客户端不能假定失败即未提交。

#### 6. 与历史版本的差异

- `git diff cbfb4e6..HEAD` 显示 `internal/session/client.go`、`internal/session/operation.go` 与 `proto/.../service.proto` 均未修改：`ErrPublishResultUnknown`、`ErrRPCResultUnknown`、Operation Scope 与 `idempotency_key` 字段在历史基线已存在，并非后续提交新增。
- 历史审查聚焦“Redis 响应丢失后调用方只收到普通错误”，因此当时 PA-03 标为 `NOT VERIFIED`；当前 `main` 在该路径上只做了 Redis Cluster 适配（`redis.Client` → `redis.UniversalClient`、共享 hash tag 前缀），错误分类与幂等缺失没有变化。
- 本轮确认 ACK 丢失分类（`ErrPublishResultUnknown`）与既有测试确实存在，属于该问题的一小部分缓解；但“无稳定 OperationID/服务端去重、broker 响应丢失仍为普通错误”的核心问题仍然存在，故最终状态为 `PARTIALLY FIXED`。

#### 7. 失败路径分析

| 场景 | 当前行为 |
| --- | --- |
| 提交确定未发生（如 lease 校验失败、类型预检失败、broker 未启动） | 返回普通错误或 `ErrSessionFenced` / `WRONGTYPE`，语义明确 |
| 提交已成功但 ACK 发送失败 | 返回 `ErrPublishResultUnknown`；客户端若重试会重复发布（无去重） |
| Redis 执行成功但响应丢失/超时/断连 | 返回普通错误，调用方无法判断是否已提交 |
| 客户端因超时重试 | 同一 `IdempotencyKey` 被忽略 → 第二次 `INCR seq`、第二次 `XADD`、第二次 `PUBLISH`，产生重复历史与实时消息 |
| 多 Node 并发重试 | 无 OperationID 去重记录，无法保证幂等 |
| 客户端取消/连接断开 | Publish 可能已在 Redis 提交；结果无法查询或按操作 ID 回放 |

#### 8. 测试覆盖

已覆盖：

- `TestAudit_IdempotencyKeyIgnored_PublishTwice`（persistent / transient，新增）。
- `TestSession_PublishCommittedAckFailureIsUnknown`（既有）。
- `TestRedisFencedPublish_ValidatesLeaseAtomically`、`TestRedisFencedPublish_FailClosedWhenRedisUnavailable`。
- `TestTakeoverRace_OldSessionPublish`、`TestTakeoverRace_OldSessionPublishTransient`。
- `TestRedisCluster_FencedPublishAndTakeover`（真实 Cluster）。

未覆盖：

- Redis 执行成功后响应丢失/超时的确定性测试（如代理切断响应）。
- 相同 OperationID 重试返回原结果、不产生重复副作用（当前功能不存在）。
- 去重记录 TTL 与重试窗口匹配；多 Node 并发重试；Cluster 模式下同 Slot 去重。

#### 9. 未解决风险

“把普通错误包装为 UNKNOWN”只能改善客户端语义，不能提供幂等。当前实现仅修复了 ACK 丢失这一小段；核心的服务端 OperationID 去重与“可能已提交”分类仍缺失。该问题与 PA-06 的响应丢失路径、PA-07 的 Cluster 原子性共享同一套提交边界设计。

---

### PA-04：Real gRPC Worker Lifecycle

**最终状态：`PARTIALLY FIXED`　优先级：P1**

#### 1. 历史问题描述

历史测试在 fake stream 上手动释放阻塞后才等待 `workerDone`，无法证明真实 gRPC stream 下 `Close` / RPC teardown 能让 Worker 退出。需要真实 gRPC 集成测试验证：

```text
Start real gRPC stream → Block SendMsg → Close/terminate RPC → Worker exits → no leaked goroutine
```

#### 2. 当前实现位置

| 角色 | 位置 |
| --- | --- |
| gRPC `WriteMany` / `sendWithBudget` | `pkg/transport/grpc/transport.go:68-142` |
| gRPC `Close` | `pkg/transport/grpc/transport.go:151-173` |
| gRPC Worker goroutine（`sendCh` / `closeCh` / `workerDone`） | `pkg/transport/grpc/transport.go:192-239` |
| gRPC Handler Recv pump（无缓冲 `recvCh`） | `pkg/transport/grpc/handler.go:54-82`（`recvCh := make(chan recvResult)` 在 `:69`，发送在 `:74`、`:77`） |
| gRPC Handler 主循环（`closeCh` 直接 return） | `pkg/transport/grpc/handler.go:84-115`（`:86-91`） |
| WebSocket Write/Close | `pkg/transport/ws/transport.go:47-120` |
| QUIC Write/Close | `pkg/transport/quic/transport.go:51-86` |
| KCP Write/Close | `pkg/transport/kcp/transport.go:49-83` |
| QUIC/KCP 共享 framing | `pkg/transport/framing/framing.go:70-142` |
| `DeliveredOffset` 更新 | `internal/session/hub.go:556-629`、`:684-720` |
| 新增真实 Worker 测试 | `pkg/transport/grpc/real_worker_lifecycle_test.go:53-145` |
| 新增 Handler 泄漏测试 | `pkg/transport/grpc/handler_lifecycle_audit_test.go:35-72` |

#### 3. 实际调用链

Write/Close（gRPC Transport）：

1. `Session.writerLoop` → `Transport.WriteMany(messages...)`。
2. 每条消息：锁内检查 `closed` → 复制字节 → `sendWithBudget`（先带超时投递 `sendCh`，再等待 `errCh` / `closeCh` / 超时）。
3. Worker 循环：`select` 收到 `sendCh` 请求 → 执行 `stream.SendMsg` → 将错误（`wrapPeerGone`）写回 `errCh`。
4. `Close`：`closeOnce` 内加锁置 `closed=true`；以 `disconnectFrameTimeout` 预算发送 disconnect 帧；`close(t.closeCh)`。
5. Worker 收到 `closeCh`：排空 `sendCh`，disconnect 帧尝试 `SendMsg`，其它请求返回 `ErrTransportClosed`，然后退出并 `close(workerDone)`。
6. 真实 RPC teardown 后，阻塞中的 `SendMsg` 返回；Worker 退出；等待中的 `WriteMany` 通过 `closeCh` 或 `errCh` 返回 `ErrTransportClosed`。

Handler（gRPC 服务端）：

1. `MessageLoop` 创建 Transport 与 Client，并在后台 goroutine 中循环 `stream.Recv()`，把结果发送到无缓冲 `recvCh`。
2. 主循环 `select`：`<-transport.closeCh` 或 `r := <-recvCh`。
3. 服务端主动断开（takeover / fence / slow consumer / idle heartbeat）时，`Transport.Close` 关闭 `closeCh`；主循环在 `:86-91` 直接 `return nil`。
4. 若此时 Recv pump 已有结果正在执行 `recvCh <- ...`（`:74`/`:77`），由于主循环已返回、`recvCh` 无缓冲且没有任何其它接收者，该 goroutine 永久阻塞在 `chan send`。
5. `stream.Recv()` 在 RPC teardown 后即使返回错误，pump 仍会在向 `recvCh` 发送时阻塞。

#### 4. 当前实现行为与已确认保证

| 发现 | 标签 | 证据 |
| --- | --- | --- |
| **历史缺口已修复**：真实 gRPC（bufconn）stream 中 `SendMsg` 阻塞时，`Close` 在超时内返回（disconnect 帧预算），RPC teardown 后 Worker 退出，`WriteMany` 返回 `ErrTransportClosed` | `CONFIRMED` | 新增 `TestAudit_RealGRPCTransportWorkerExitsAfterClose`（`real_worker_lifecycle_test.go:53`）；`-count=20` 与 `-race -count=5` PASS |
| 关闭后新 Write 被拒绝；已开始但未完成的 Write 以 `ErrTransportClosed` 结束，不会在关闭后伪装成功 | `CONFIRMED` | `pkg/transport/grpc/transport.go:68-94`、`:129-141` |
| **新缺陷**：服务端主动断开导致 Handler 从 `closeCh` 返回时，Recv pump goroutine 可能永久阻塞在无缓冲 `recvCh` 的发送上 | `CONFIRMED` | 新增 `TestAudit_GRPCServerDisconnectLeavesRecvPumpBlocked`（`handler_lifecycle_audit_test.go:35`）通过 `runtime.Stack` 检测到 `(*gRPCHandler).MessageLoop.func*` 阻塞在 `chan send`；`-count=20` 与 `-race -count=5` PASS |
| WebSocket：`Close` 使用原子 closed 标志、不取 `writeMu`、中断在途写、发送有界 close 帧并关闭连接；迟到写返回 `ErrTransportClosed` | `CONFIRMED` | `pkg/transport/ws/transport.go:90-120`；既有测试 `pkg/transport/ws/transport_test.go` |
| QUIC / KCP：共享 `framing.Writer`，`MarkClosed` 后拒绝新写、`InterruptWrites` 唤醒在途写、有界 disconnect 帧后关闭连接 | `CONFIRMED` | `pkg/transport/framing/framing.go:70-142`；`pkg/transport/quic/transport.go:68-86`、`pkg/transport/kcp/transport.go:66-83`；既有测试 |
| `DeliveredOffset` 只在 Write 成功（`delivered[i]=true`）后推进，且有 max 保护不回退；transient（offset 0）与 wildcard 不更新 | `CONFIRMED` | `internal/session/hub.go:565-581`、`:620-627`、`:691-720`；既有 offset 测试 |

#### 5. 保证成立的前提条件

- gRPC 真实 `SendMsg` 在 RPC teardown 后会返回（由 gRPC 运行时保证；本轮真实集成测试已验证）。
- `Close` 发生前写入未通过 closed 检查的请求会被 Worker 在 `closeCh` 分支排空并快速失败（已实现）。
- QUIC/KCP 的截止时间能力依赖底层 `SetWriteDeadline`；WS 依赖 gorilla/websocket 并发 `WriteControl` 契约。

#### 6. 与历史版本的差异

- `git diff cbfb4e6..HEAD` 显示 `pkg/transport/grpc/` 下生产代码自历史基线以来未修改；历史审查中 PA-04 为 `NOT VERIFIED` 的原因是只有 fake stream 测试，而非实现缺失。
- 本轮新增真实 bufconn gRPC 测试，证明 Worker 在真实 `SendMsg` 阻塞与 RPC teardown 下确实退出、`WriteMany` 返回 `ErrTransportClosed`，关闭了历史测试证据缺口。
- 本轮同时发现并确定性证明 Handler 层 Recv pump goroutine 泄漏；该实现同样自历史基线已存在，只是此前未被识别，因此 PA-04 整体为 `PARTIALLY FIXED`。

#### 7. 失败路径分析

1. 服务端断开（takeover）：`Transport.Close` 发 disconnect 帧并 `close(closeCh)`；Handler 返回，RPC 结束。
2. Recv pump 正在 `recvCh <- ...`：主循环已返回，无接收者 → goroutine 永远阻塞。
3. 每次服务端主动断开都可能遗留 1 个 goroutine（及栈上的 `recvResult` / `InboundMessage` 引用），长期运行形成 goroutine 与内存泄漏。
4. 若主循环因 `recvCh` 错误路径返回，而 pump 同时再发送一次，也会出现同类泄漏（当前 pump 发送后检查 `err != nil` 才返回，因此错误路径同样可能阻塞在发送上）。
5. Worker 本身的阻塞写缓解：`sendWithBudget` 有超时，`Close` 关闭 `closeCh` 后 `WriteMany` 立即返回 `ErrTransportClosed`；真实测试证明当前无 Worker 泄漏。

#### 8. 测试覆盖

已覆盖（本轮运行）：

- `TestAudit_RealGRPCTransportWorkerExitsAfterClose`：真实 bufconn gRPC server，`sendMsgRecorder` 阻塞首次 `SendMsg` 直到 stream `Context().Done()`；验证 `Close` 不无限阻塞、Worker 退出、`WriteMany` 返回 `ErrTransportClosed`。`-count=20` 与 `-race -count=5` PASS。
- `TestAudit_GRPCServerDisconnectLeavesRecvPumpBlocked`：真实 gRPC server；服务端 `DisconnectSession` 后等待两条出站消息并确认 Recv 出错；`runtime.Stack` 统计阻塞在 `chan send` 的 Handler pump goroutine > 0。`-count=20` 与 `-race -count=5` PASS（测试断言缺陷存在）。
- 既有 WS/QUIC/KCP/gRPC 生命周期与 offset 测试（本轮 `go test ./... -p 1` 中这些包全部 PASS）。

未覆盖：

- 持续高频服务端断开下的 goroutine 数量增长/收敛测试（当前测试已证明每次断开可留下阻塞 goroutine）。
- 真实 WS/QUIC/KCP 传输与 Lease Fence 同时发生的端到端竞态。
- `runtime.NumGoroutine` 或 pprof 级别的长期泄漏验收。

#### 9. 未解决风险

Transport Worker 层已修复，但 Handler 层存在确定性 goroutine 泄漏；该发现与 PA-04“不存在 goroutine 泄漏”的目标直接冲突，因此 PA-04 只能是 `PARTIALLY FIXED`。修复点集中在 `handler.go` 的 pump 与主循环生命周期协作（例如 buffered/退出信号/主循环退出后 drain，但需保持最多一条在途 Recv 的 gRPC 契约，不得修改生产代码于本阶段）。

---

### PA-05：Presence / Occupancy Fencing

**最终状态：`NOT FIXED`　优先级：P2**

#### 1. 历史问题描述

由 Session 生命周期触发的 Presence / Occupancy 操作未携带完整 Ownership Token，副作用提交点没有原子 Fencing；Takeover/Fence 后旧 Session 的异步任务或延迟清理仍可能修改在线状态。

#### 2. 当前实现位置

| 角色 | 位置 |
| --- | --- |
| Session 级 Presence 写/清 | `internal/runtime/node.go:347-378` |
| `presenceJoin`（store Add + occupancy + legacy） | `internal/runtime/node.go:1471-1509` |
| `presenceLeave`（store Remove + occupancy + legacy） | `internal/runtime/node.go:1511-1544` |
| `publishOccupancy`（gen + broker 发布） | `internal/runtime/node.go:1550-1565` |
| Legacy presence join/leave（`PublishTransient`） | `internal/runtime/node.go:1425-1460` |
| Redis PresenceStore Add / Remove | `pkg/redisbroker/presence_redis.go:94-106`、`:110-123`（脚本 `:78-92`） |
| 异步 cluster refresh / presence refresh | `internal/session/client.go:1516-1538`、`:1922-1955` |
| Survey worker | `internal/session/client.go:1709-1741` |
| Session 上下文快照（不随 Fence 取消） | `internal/session/session.go:339-347` |
| Fence（取消 opCtx，不取消 `s.ctx`） | `internal/session/session.go:393-423` |
| Close 中 PresenceLeave 使用 `context.Background()` | `internal/session/session.go:492-544`（`pres: context.Background()` 在 `:523`，调用在 `:535`） |
| KCP 根上下文为 `context.Background()` | `pkg/transport/kcp/handler.go:43` |
| 新增确定性测试 | `internal/runtime/phase_a_audit_test.go:41-84` |

#### 3. 实际调用链

Join（订阅/连接）：

1. `Session` 处理订阅 → `s.rt.PresenceJoin(...)` → `nodeRuntime` → `Node.presenceJoin`。
2. `shouldTrackPresence` 过滤 ephemeral / wildcard / policy 关闭的频道。
3. `SetPresenceForSession` → `presence.Add`（Redis：`Pipeline SET member + SADD index + EXPIRE index`；无 Lease key、无 Ownership Token）。
4. `publishOccupancy` → `nextOccupancyGen`（每频道 `INCR`）→ `broker.PublishOccupancy`。
5. 若开启 `LegacyPresenceChannel`：`go n.publishPresenceJoin(...)` → `Node.PublishTransient`（无 Fence，无 Session 校验）。

Leave（退订/关闭）：

1. `Session.Close` 在状态置为 Closed 后，用 `context.Background()` 启动最多 16 个并发 worker。
2. 每个频道调用 `s.rt.PresenceLeave(presCtx, ch, sessionID, userID, ephemeral)`。
3. `Node.presenceLeave` → `presence.Remove`（Redis：`presenceRemoveScript` 只操作 index 与 member 两个 presence key，无 Lease key）→ `publishOccupancy(leave)`。
4. 若开启 `LegacyPresenceChannel`：`go n.publishPresenceLeave(...)` → `Node.PublishTransient`。

Refresh（Ping/Pong 触发的异步任务）：

1. `throttledClusterRefresh` 在 CAS 窗口成功后 `go c.refreshPresence()` 与 `go func(){ clusterCtx ... SyncClusterSessionState ... }()`。
2. `refreshPresence` 读取 `subscribedChannels`，构造 `PresenceInfo`，对每个频道调用 `c.rt.Presence().Add(c.contextSnapshot(), ch, info)`。
3. `contextSnapshot()` 返回 `s.ctx`；`Session.fence` 只取消 `opCtx`（通过 `cancelOperationsLocked`），不取消 `s.ctx`。

#### 4. 当前实现行为与已确认保证

| 发现 | 标签 | 证据 |
| --- | --- | --- |
| **Presence / Occupancy 提交点无 Ownership Token、无 Lease 校验**：即使目录中当前 Lease 已属于另一 Node/Incarnation/更高 Epoch，旧 owner 的 `presenceLeave` 仍删除 presence 条目并发布 occupancy | `CONFIRMED` | 新增 `TestAudit_StalePresenceLeaveIgnoresNewOwnerLease`（`internal/runtime/phase_a_audit_test.go:41-84`）；测试设置目录 Lease 为 `node-b/inc-b/epoch 2`，node-a 调用 `presenceLeave` 后 presence 被删除、occupancy 事件产生、目录查询次数为 0 |
| Redis presence store 的 Lua（`presenceRemoveScript`）只涉及 index/member，未包含 lease key 或 epoch 字段；Cluster 模式下这些 key 虽然共享 hash tag，但脚本不做所有权校验 | `CONFIRMED` | `pkg/redisbroker/presence_redis.go:78-123` |
| `presenceJoin` / `presenceLeave` / `publishOccupancy` / `publishPresenceJoin/Leave` 的签名均无 Ownership Token 参数 | `CONFIRMED` | `internal/runtime/node.go:1425-1565` |
| `Session.Close` 的 presence 清理使用 `context.Background()`，在目录解绑前执行；即使 Session 已被 Fence，只要清理已开始，外部副作用不会被取消撤销 | `CONFIRMED`（源码） | `internal/session/session.go:517-544` |
| `contextSnapshot()` 返回 `s.ctx`，Fence 不取消 `s.ctx`；KCP 的根 ctx 为 `context.Background()` | `CONFIRMED`（源码） | `internal/session/session.go:339-347`、`:393-423`；`pkg/transport/kcp/handler.go:43` |
| Fence 后异步 `refreshPresence` / `runSurveyWorker` / cluster refresh goroutine 可能继续运行，取决于父 ctx 是否取消（WS/gRPC 的 stream ctx 会取消，KCP 不会） | `CONFIRMED`（代码路径） / `NOT VERIFIED`（端到端时序未测） | 同上 |
| Legacy presence 事件通过无 Fence 的 `PublishTransient` 发送，且由 goroutine 异步执行，Fence 后仍可能发出旧 join/leave | `CONFIRMED`（源码） | `internal/runtime/node.go:1425-1460`、`:1506-1508`、`:1541-1543` |

#### 5. 保证成立的前提条件

当前存在保护的只有：

- Publish（用户消息）路径经过四字段 Fence 的 Redis Lua。
- Hub 会话移除使用了 `RemoveSessionIfMatches`（`session.go:474-480`），不会被 stale takeover 误删。

以下前提 **不成立**：presence/occupancy 写入带有 lease epoch 且提交点检查当前所有权。因此任何“Fence 后旧 Session 不再影响在线状态”的保证都不成立。

#### 6. 与历史版本的差异

- 当前 `main` 新增了 Redis Cluster 支持，Presence key 也使用共享 `{messageloop}` hash tag，但 Presence 脚本/操作仍未引入 Lease key 校验。
- 除 Cluster support 与文档外，session/presence 相关实现相对历史基线无功能变化；历史问题仍然存在，本轮新增确定性测试将其从 `NOT VERIFIED` 提升为 `CONFIRMED`。

#### 7. 失败路径分析

1. Node A 上的旧 Session 在 `Close` 或 `refreshPresence` 异步路径中。
2. Node B 完成 takeover（新 Epoch），在共享 presence store 中写入新的 presence（同一 sessionID）。
3. Node A 的延迟 `presenceLeave` 执行：`presence.Remove` 只按 `(channel, sessionID)` 删除 —— 删除新 owner 的在线记录；随后发布 leave occupancy。
4. 结果：在线用户被错误标记为离线，直到新 owner 再次刷新或 TTL 重新写入；occupancy leave 事件可能被下游按 gen 排序处理，但 store 已先被删除。
5. 若开启 Legacy presence：旧 owner 的异步 join/leave 通过无 Fence 的 `PublishTransient` 广播，可在 takeover 后发出过期事件。
6. Context Cancel 不能撤销已经发出的 `presence.Add/Remove` 或 `PublishOccupancy`；`refreshPresence` 在 KCP 上使用永不取消的 `context.Background()` 根 ctx。

#### 8. 测试覆盖

已覆盖：

- 新增 `TestAudit_StalePresenceLeaveIgnoresNewOwnerLease`（PASS 表示缺陷存在；`-race` PASS）。
- 既有 presence 正常 join/leave/refresh/snapshot 测试（`internal/runtime/presence_test.go`）。

未覆盖：

- 两 Node（真实 Redis / sim）takeover 与延迟 presence leave/refresh 的完整时序测试。
- Redis PresenceStore 层的 stale remove 测试（同一 sessionID 新 owner 写入后被旧 owner 删除）。
- KCP/WS/gRPC 下 Fence 后异步任务继续执行的端到端测试。
- 系统级管理操作与 Session 派生操作的权限边界测试。

#### 9. 未解决风险

Presence / Occupancy 属于 Session 派生状态变更，却完全没有 Ownership Fencing；在 takeover 高频或慢消费者断开场景可能产生错误的在线状态与历史遗留 presence 记录。该问题与 PA-02 同属 “Ownership Token 不完整” 的类别。系统级管理操作（如 Server API Disconnect）可使用独立授权，但不应与 Session 派生路径混用同一无 Fence 写接口。

---

### PA-06：Redis Lua Compensation Failure

**最终状态：`NOT FIXED`　优先级：P2**

#### 1. 历史问题描述

Lua 脚本执行原子性不等于失败回滚。`publishScript` / `fencedPublishScript` 在 `INCR seq` 之后 `XADD`；若 `XADD` 失败，脚本用补偿命令恢复 seq。需要验证补偿自身失败时的行为，以及 `XADD` 成功但后续 `PUBLISH` 失败、响应丢失等情况。

#### 2. 当前实现位置

| 角色 | 位置 |
| --- | --- |
| 非 fenced persistent 脚本 | `pkg/redisbroker/redis.go:343-377` |
| fenced persistent 脚本 | `pkg/redisbroker/redis.go:394-438` |
| fenced transient 脚本 | `pkg/redisbroker/redis.go:447-458` |
| fenced publish 执行/错误映射 | `pkg/redisbroker/redis.go:471-563`（`:519-536`） |
| transient 执行/错误映射 | `pkg/redisbroker/redis.go:608-648` |
| 既有 XADD 补偿测试 | `pkg/redisbroker/publish_script_failure_test.go`：`TestRedisPublishScript_XADDErrorRollsBackSeqIncrement`、`TestRedisPublishScript_PUBLISHErrorStillCommitsHistory` |
| 新增补偿失败测试 | `pkg/redisbroker/phase_a_audit_test.go:91-127`：`TestAudit_PublishCompensationFailureLeavesSeqIncremented` |

#### 3. 实际 Redis 命令 / Lua 执行顺序

`fencedPublishScript`（`redis.go:394-438`）：

```text
1. GET KEYS[1] (session lease)
2. cjson.decode(lease)
3. 比较 session_id / node_id / incarnation_id / lease_version
   不匹配或缺失 → return redis.error_reply('ML_SESSION_FENCED')
4. TYPE KEYS[2] (seq key) → 非法类型返回 WRONGTYPE（在 INCR 之前）
5. TYPE KEYS[3] (stream key) → 非法类型返回 WRONGTYPE（在 INCR 之前）
6. EXISTS/GET 前值 previous_seq
7. INCR KEYS[2]
8. redis.pcall('XADD', KEYS[3], ...)
9. 若 XADD 返回 err：
     seq 存在 → redis.call('SET', KEYS[2], previous_seq, 'KEEPTTL')
     seq 不存在 → redis.call('DEL', KEYS[2])
     return redis.error_reply(add.err)
10. redis.pcall('PEXPIRE', KEYS[2], ttl)    -- 错误被忽略
11. redis.pcall('PEXPIRE', KEYS[3], ttl)    -- 错误被忽略
12. redis.pcall('PUBLISH', channel, live)   -- 错误被忽略
13. return {seq, streamID}
```

`publishScript`（unfenced，`redis.go:343-377`）缺少第 1–3 步，其余相同。

`fencedTransientPublishScript`（`redis.go:447-458`）：

```text
1. GET lease → 四字段比较 → 不匹配返回 ML_SESSION_FENCED
2. redis.call('PUBLISH', channel, payload)
```

关键点：补偿命令使用的是 `redis.call`（失败会中止脚本），而不是 `pcall`；一旦第 9 步的 `SET`/`DEL` 本身失败，脚本立刻中止，第 7 步已经执行的 `INCR` 不会回滚，调用方收到的是补偿错误而不是原始 `XADD` 错误。

#### 4. 当前实现行为与已确认保证

| 场景 | 当前行为 | 标签 | 证据 |
| --- | --- | --- | --- |
| `XADD` 失败且补偿成功 | seq 恢复到前值（原本存在）或删除（原本不存在）；Stream 无新条目；返回 `XADD` 错误 | `CONFIRMED` | 既有 `TestRedisPublishScript_XADDErrorRollsBackSeqIncrement`（本轮 PASS） |
| `XADD` 失败且补偿失败（ACL 拒绝 `xadd set del`，原有 seq=1） | seq 遗留为 2；Stream 长度 0；返回错误 | `CONFIRMED` | 新增 `TestAudit_PublishCompensationFailureLeavesSeqIncremented/existing_seq`（本轮 PASS） |
| `XADD` 失败且补偿失败（原有 seq 不存在） | seq 遗留为 1；Stream 长度 0；返回错误 | `CONFIRMED` | 新增 `TestAudit_PublishCompensationFailureLeavesSeqIncremented/absent_seq`（本轮 PASS） |
| `XADD` 成功但后续 `PUBLISH` 失败 | 脚本仍返回成功（history 已提交；实时消息未送达，`pcall` 忽略 PUBLISH 错误） | `CONFIRMED` | 既有 `TestRedisPublishScript_PUBLISHErrorStillCommitsHistory`（本轮 PASS） |
| `PEXPIRE` 失败 | 被 `pcall` 忽略；TTL 未设置/未刷新 | `CONFIRMED`（源码） | `redis.go:372-375`、`:433-436` |
| Lua 中 `INCR` 之后发生 `redis.call` 错误时不会自动回滚 | Redis Lua 语义：脚本中止不会撤销已执行命令 | `CONFIRMED` | 新增补偿失败测试的 seq 结果 |
| 补偿失败后的修复、一致性检查或隔离 | 不存在：下一次 Publish 继续从递增后的 seq 分配，seq 与 Stream 永久不一致，直到人工修复 | `CONFIRMED`（源码） | 源码无 repair/quarantine 路径 |
| 脚本执行成功但响应丢失 | 调用方收到错误（可能来自连接层）；实际 seq/XADD/PUBLISH 可能都已生效；无去重 | `NOT VERIFIED`（无确定性测试） | 源码同 PA-03 |

#### 5. 保证成立的前提条件

- “`XADD` 失败不会消耗 seq” 仅在补偿命令（`SET`/`DEL`）能够成功执行时成立。
- `XADD` 成功之后，脚本把 history 提交视为权威：TTL/PUBLISH 失败不改变返回值（产品契约），实时订阅者可能漏收但历史可恢复。
- 所有脚本 key 位于同一 Slot（Cluster 模式下由共享 hash tag 保证）。

#### 6. 与历史版本的差异

- 历史审查基线中该问题标为 `NOT VERIFIED`：只有补偿成功与 PUBLISH 失败测试，没有补偿失败测试。
- 当前 `main` 的脚本实现未变化；本轮新增 ACL 拒绝 `xadd set del` 的确定性测试，证明补偿失败会使 seq 遗留递增，因此最终状态为 `NOT FIXED`。

#### 7. 失败路径分析

1. `INCR seq` 成功，`XADD` 失败（例如 Stream 写入瞬间出错、内存/持久化错误、ACL 拒绝）。
2. 补偿 `SET previous KEEPTTL` 或 `DEL` 失败（ACL、OOM、key 类型/权限变化等）。
3. 脚本中止；`seq` 保持递增后的值；Stream 没有对应条目。
4. 调用方收到错误（且可能是补偿错误，原始 `XADD` 原因被覆盖）。
5. 后续正常 Publish 继续从更大的 seq 分配：seq 出现空洞，History `s` 字段与 seq 计数器不再连续；依赖 seq 连续性做恢复/校验的路径会看到不一致。
6. 无后台修复、无告警指标专门区分该状态，也没有隔离该频道；需要人工发现与修复。

#### 8. 测试覆盖

已覆盖：

- `TestRedisPublishScript_XADDErrorRollsBackSeqIncrement`（补偿成功）。
- `TestRedisPublishScript_PUBLISHErrorStillCommitsHistory`（PUBLISH 失败仍提交 history）。
- `TestAudit_PublishCompensationFailureLeavesSeqIncremented`（补偿失败，existing/absent seq 两个子用例；新增）。

未覆盖：

- OOM、`WRONGTYPE`、连接中断等其它补偿失败原因。
- 补偿失败后的运维修复/一致性校验/隔离流程。
- Redis 响应丢失矩阵（同 PA-03）。
- Cluster 模式下脚本中途失败/重定向的行为。

#### 9. 未解决风险

当前实现依赖“补偿命令一定成功”的隐含假设。由于补偿命令自身使用 `redis.call`，补偿失败会让错误从 `XADD` 失败升级为 `INCR` 泄漏。由于 Lua 不会回滚已执行命令，可靠方案需要重新设计 seq 分配与提交顺序，或显式 pcall 补偿 + 失败上报/隔离/修复策略；不能仅以“脚本原子执行”作为正确性论据。

---

### PA-07：Redis Cluster Compatibility

**最终状态：`PARTIALLY FIXED`　优先级：P2**

#### 1. 历史问题描述

历史基线仅支持 Standalone Redis；若误配置为 Redis Cluster，会把跨 Slot 的多 Key Lua 报 `CROSSSLOT`。需要审计所有多 Key Lua、Key Hash Tag、同 Slot 保证、真实 Cluster 集成测试、重定向/节点切换/连接池/脚本异常路径，以及单 Slot 对水平分片的限制。

#### 2. 当前实现位置

| 角色 | 位置 |
| --- | --- |
| Redis Cluster 配置字段与 `ClusterMode()` | `internal/config/config.go:503-560`、`:760-780`（DB 必须为 0；`addr`/`addrs` 互斥） |
| Registry 继承 Cluster 模式与 DB 校验 | `internal/config/config.go:943-990` |
| 共享 `{messageloop}` hash tag 前缀 | `pkg/redisbroker/options.go:19-31`、`:80-125` |
| ClusterClient 构造 | `pkg/redisbroker/client.go:5-32` |
| 多 Key Lua：Lease + Epoch | `pkg/redisbroker/cluster_directory.go:183-231` |
| 多 Key Lua：Lease + Snapshot + Epoch | `pkg/redisbroker/cluster_directory.go:255-306` |
| 单 Key Lua：Owner Delete | `pkg/redisbroker/cluster_directory.go:415-425` |
| 多 Key Lua：Seq + Stream（unfenced） | `pkg/redisbroker/redis.go:343-377` |
| 多 Key Lua：Lease + Seq + Stream（fenced） | `pkg/redisbroker/redis.go:394-438` |
| 单 Key Lua：Lease（transient） | `pkg/redisbroker/redis.go:447-458` |
| 多 Key Lua：Presence index + member | `pkg/redisbroker/presence_redis.go:78-92`（两项均走 `PresencePrefix`，Cluster 模式带 hash tag） |
| 单 Key Lua：Owner channel hash | `pkg/redisbroker/cluster_query_store.go:25-41`（`ClusterChannelPrefix` 带 hash tag） |
| 跨 master SCAN（控制面） | `pkg/redisbroker/cluster_query_store.go:187-210` |
| 真实 Cluster 集成测试（broker） | `pkg/redisbroker/cluster_mode_test.go:21-401` |
| 真实 Cluster 集成测试（runtime） | `internal/runtime/cluster_redis_cluster_integration_test.go:17-60` |
| 文档 | `README.md:102-127`、`config-example.yaml:129-138`、`docs/design/session-ownership-reliability.md:580-647` |

#### 3. 所有多 Key Lua 与 Key 哈希标签核对

Cluster 模式下所有 MessageLoop key 前缀统一来自 `pkg/redisbroker/options.go:19-31`，均包含 `{messageloop}`：

```text
stream, stream:seq, pubsub, presence, cluster:*, cluster:node:*, cluster:session:lease:*,
cluster:session:snapshot:*, cluster:channel:*, cluster:cmd:stream:*, cluster:cmd:reply:*,
cluster:cmd:state:*, broker:epoch
```

逐脚本核对：

| Lua 脚本 | 参与 Key | Cluster 下同 Slot |
| --- | --- | --- |
| `compareAndSwapSessionLeaseScript` | lease + session_epoch | 是（共享 hash tag） |
| `compareAndSwapSessionStateScript` | lease + snapshot + session_epoch | 是 |
| `deleteSessionLeaseIfOwnerScript` | lease（单 key） | 是 |
| `publishScript` | seq + stream | 是 |
| `fencedPublishScript` | lease + seq + stream | 是 |
| `fencedTransientPublishScript` | lease（单 key） | 是 |
| `presenceRemoveScript` | index + member（均来自 `PresencePrefix`） | 是 |
| `adjustChannelSubscriptionsScript` | owner channel hash（单 key） | 是 |

#### 4. 实际调用链与已确认保证

| 发现 | 标签 | 证据 |
| --- | --- | --- |
| 配置强制：`addrs` 非空或 `cluster: true` 进入 Cluster 模式；Cluster 模式 `db` 必须为 0；`addr` 与 `addrs` 不能同时设置 | `CONFIRMED` | `internal/config/config.go:526-560`、`:765-780`、`:980-990` |
| 所有多 Key Lua 的 Key 在 Cluster 模式下都位于同一 Slot（`{messageloop}`） | `CONFIRMED` | 源码（上表）+ `TestRedisClusterOptions_ShareOneHashTag` |
| 真实 3 主 Redis Cluster（`192.168.100.163:7000-7002`）上 fenced publish/takeover、state CAS/epoch、presence/user index、broker live delivery、command bus/跨 master SCAN 均通过 | `CONFIRMED` | 本轮实际运行 `TestRedisCluster_*` 全部 PASS（见 E 节） |
| runtime 节点在真实 Cluster 上可启动并发布 | `CONFIRMED` | `TestRedisCluster_NodeStartsAndPublishes` PASS（2.221s） |
| 文档与运行时行为一致：明确为“单 Slot 兼容模式”，不支持水平 Slot 分片；Standalone ↔ Cluster 不自动迁移 | `CONFIRMED` | `README.md:102-127`、`config-example.yaml:129-138`、`docs/design/session-ownership-reliability.md:580-647` |
| `CROSSSLOT` 在当前配置下不可达（所有脚本 Key 同 Slot）；Cluster 模式配置错误（如 db≠0）在启动校验 fail-closed | `CONFIRMED` | 配置校验代码 + 真实 Cluster 测试 |
| 脚本/网络异常时错误回传调用方（go-redis 错误直接返回；敏感操作在脚本执行前完成 Key/参数校验或由 Redis 拒绝，无部分副作用） | `CONFIRMED`（源码） | `pkg/redisbroker/redis.go:531-536`、`:642-646`；`cluster_directory.go` 脚本前置比较 |
| 真实 primary failover、MOVED/ASK 重定向、Slot 迁移期间、连接池耗尽/重建、脚本执行异常路径 | `NOT VERIFIED` | 现有测试只覆盖静态 3 主 Cluster 的正常路径与跨 master SCAN |

#### 5. 保证成立的前提条件

- 使用 `redis.ClusterClient` 且所有 MessageLoop 前缀保持统一 `{messageloop}` hash tag；不得为单个功能引入未带 tag 的 key。
- Cluster 所有 master 可被 `ForEachMaster` 枚举（控制面 SCAN 依赖此机制）。
- 不在运行中执行 Slot 迁移；或确认 go-redis ClusterClient 能处理迁移期间的重定向（未验证）。
- 单 Slot 布局意味着所有数据落在一个 Slot/一个 master；这是已声明的容量与可用性边界。

#### 6. 与历史版本的差异

- 历史基线为 Standalone only，PA-07 为 `NOT APPLICABLE`/`CONDITIONAL` 级问题。
- 当前 `main` 新增完整 Redis Cluster 支持（配置、Client、hash tag、Cluster 测试、文档），历史“误配置 CROSSSLOT” 问题被单 Slot 设计消除，核心兼容性已验证。
- 由于真实故障转移/重定向/Slot 迁移等异常路径没有测试，按“不得将 `NOT VERIFIED` 视为 `FIXED`”的规则，整体状态定为 `PARTIALLY FIXED`。

#### 7. 失败路径分析

1. **Cluster 配置错误**：`db != 0`、`addr` 与 `addrs` 同时设置 → 启动配置校验直接拒绝（fail-closed）。
2. **遗漏 hash tag 的新 Key**：当前所有已知 key 都带 tag；若未来新增未带 tag 的多 Key 脚本，会触发 Redis `CROSSSLOT`，脚本不会产生部分副作用，但错误是通用 Redis 错误（无专用 sentinel）。
3. **Primary failover**：go-redis ClusterClient 通常会自动刷新拓扑并重试；重试对非幂等脚本（`INCR`/`XADD`/`PUBLISH`）可能导致重复执行或结果未知；当前无测试证明行为。
4. **Slot 迁移 / MOVED / ASK**：所有 key 同一 Slot，但迁移期间可能返回 ASK；go-redis 是否透明处理以及脚本重试语义未验证。
5. **跨 master SCAN**：`ForEachMaster` 逐个 master 扫描并按字典序排序；节点上下线/迁移期间扫描结果可能不一致，测试只覆盖静态拓扑。
6. **单 Slot 容量限制**：所有频道数据集中在一个 master，无法水平扩展到多个 Slot；文档已明确声明，属于产品边界而非缺陷。

#### 8. 测试覆盖

已覆盖（本轮在真实 3 主 Cluster 运行 PASS）：

- `TestRedisClusterOptions_ShareOneHashTag`
- `TestRedisCluster_FencedPublishAndTakeover`
- `TestRedisCluster_StateCASAndMonotonicEpoch`
- `TestRedisCluster_PresenceAndUserIndex`
- `TestRedisCluster_BrokerStartLiveDelivery`
- `TestRedisCluster_CommandBusAndControlPlaneScans`
- `TestRedisCluster_NodeStartsAndPublishes`

未覆盖：

- 真实 master failover（杀主、选举、旧主恢复）后的会话 fencing 与发布行为。
- MOVED/ASK 重定向、Slot 迁移期间脚本执行、连接池异常。
- `CROSSSLOT` 的显式失败测试（当前设计下不可达；可作为防御性单元测试）。
- 大量并行发布/命令下的 Cluster 连接池稳定性。

#### 9. 未解决风险

单 Slot 设计消除了跨 Slot 原子性问题并保持 standalone 语义，但把容量/可用性集中在一个 Slot；故障转移期间的脚本重试语义（尤其对 `INCR`/`XADD`）与连接池行为仍未验证，且可能与 PA-03（响应丢失/重试幂等）叠加放大。

---

## D. 交叉审查

### 4.1 Ownership Token 一致性

| 操作 | 携带的 Token / 校验 | 提交点原子性 | 标签 |
| --- | --- | --- | --- |
| Create / 首次 Claim（Session） | `session_id + node_id + incarnation_id + lease_version`（CAS expected=nil） | Redis Lua 原子 CAS + Epoch + Snapshot | `CONFIRMED` |
| Acquire / Resume Takeover | CAS 使用四字段；Takeover Command 携带目标 `node/incarnation/lease_version`；被接管方本地校验 `cmd.LeaseVersion` 与目录 Lease 四字段 | CAS 原子；命令处理前校验目录/本地 Epoch；UNKNOWN 不回滚 | `CONFIRMED` |
| Renew（同 Fence Refresh） | 四字段比较，保持 version 不变；Lease TTL 刷新在同一 Lua | `CONFIRMED` |
| CAS（lease-only / state） | Lua 比较 `session_id/node_id/incarnation_id/lease_version` | `CONFIRMED` |
| **Delete（owner 条件删除）** | 仅 `node_id + incarnation_id`，**缺 `lease_version`** | Lua 原子比较但 Token 不完整 | `CONFIRMED` 缺陷（PA-02） |
| Rollback | 以 CAS（四字段 expected）写入新 version；新 version 由 Counter 分配；Reactivate 携带新 version | `CONFIRMED` |
| Publish（Persistent） | 四字段 Fence；Redis Lua 内 GET Lease + 四字段比较后才 `INCR/XADD/PUBLISH` | `CONFIRMED` |
| Publish（Transient） | 四字段 Fence；Redis Lua 内 GET Lease + 四字段比较后才 `PUBLISH` | `CONFIRMED` |
| RPC | 本地 `opCtx` 取消 + 调用前检查 `isOperationFenced`；不向外部 backend 传递 ownership token | 外部副作用是否发生取决于 proxy 是否遵守 ctx；无原子 Fence | `CONDITIONAL` / `NOT VERIFIED`（无专门测试覆盖“proxy 忽略 ctx”场景） |
| Presence / Occupancy | **无 Ownership Token、无 Lease 校验** | 提交点无原子 Fence | `CONFIRMED` 缺陷（PA-05） |
| Snapshot | 与 Lease CAS 同一 Lua；四字段比较；Snapshot 本身无独立 fencing 字段，删除时无条件删（`cluster_state.go:317-318`） | 写入原子；删除无所有权校验但仅删除快照不释放 Lease | `CONFIRMED`（写入）/ `CONDITIONAL`（删除语义） |
| Async Task（survey/presence refresh/cluster refresh） | 使用 `contextSnapshot()` / `context.Background()`；不携带 Epoch；不经过 Operation Registry 的 opCtx | 无提交点原子校验 | `CONFIRMED` 风险（PA-05 / 4.3） |
| Node Lease / Incarnation | `(node_id, incarnation_id)` + TTL；incarnation 来自 `INCR node_epoch` | `CONFIRMED`（数据保留前提） |

结论：CAS/Snapshot/Publish/Command 主路径的四字段 Token 一致；`DeleteSessionLeaseIfOwner`（PA-02）与 Presence/Occupancy（PA-05）是两处明确的不一致点，旧 Epoch 的延迟操作可影响新 Epoch/新 owner。

### 4.2 UNKNOWN 语义一致性

| 操作 | 超时 / 断连 / 响应丢失时的语义 | 是否可能被错误当作 Failed / Success | 标签 |
| --- | --- | --- | --- |
| Lease CAS | Redis 错误直接返回 error；调用方视为失败；若 CAS 实际已生效，下一次同步会重新读取当前 Lease | 不会自动回滚或伪造成功；但无法区分“确定失败/可能已生效” | `CONDITIONAL` / `NOT VERIFIED`（无响应丢失测试） |
| Takeover Command | Pending / `UnknownFinalState` / 超时 → `ErrSessionTakeoverUnknown`；**不执行 Rollback**；仅显式失败才 rollback | 不会把 UNKNOWN 当成功；不会不安全 rollback | `CONFIRMED`（`TestTakeoverUnknownFinalStateDoesNotRollback`） |
| Command Bus 终端写入失败 / 超时 | 返回 `UNKNOWN_FINAL_STATE`（`cluster_command_bus.go:831-840`、`:1065-1085`） | 不会伪造 `SUCCEEDED` | `CONFIRMED` |
| Persistent Publish（ACK 丢失） | `ErrPublishResultUnknown`（包含 offset） | 不会当成功；但客户端重试会重复 | `CONFIRMED` |
| Persistent Publish（Redis 超时/断连/响应丢失） | 普通 error（`redis.go:531-536`） | 可能被调用方当作“未提交”而重试 → 重复 | `NOT VERIFIED`（无响应丢失测试；源码行为确定） |
| Transient Publish（ACK 丢失） | `ErrPublishResultUnknown` | 不会当成功；重试会重复 | `CONFIRMED` |
| Transient Publish（Redis 超时/断连/响应丢失） | 普通 error（`redis.go:642-646`） | 同上 | `NOT VERIFIED` |
| RPC | Fence 发生在调用中 → `ErrRPCResultUnknown`（`client.go:1056-1064`）；超时 → 返回 `RPC_TIMEOUT` 错误响应；proxy 错误 → `PROXY_ERROR` | 超时/错误对外呈现为失败，但外部副作用可能已经发生；未区分 UNKNOWN | `CONFIRMED`（源码）；`NOT VERIFIED`（`ErrRPCResultUnknown` 无专门测试；超时语义未测试） |
| Presence / Occupancy | 仅 warn 日志 + 失败计数；无 UNKNOWN 语义；不阻塞订阅/发布 | 失败被当作 best-effort 忽略；旧 owner 的成功副作用无法撤销 | `CONFIRMED` |

结论：

- Takeover 与 Command Bus 对 UNKNOWN 的处理是安全方向（不 rollback、不伪造成功）。
- Publish 的错误分类只在“已提交但 ACK 未送达”这一小段明确；broker 响应丢失仍与普通错误混同，是 PA-03 的核心缺口。
- RPC 超时/错误对外表现为失败，但并未标记结果未知；这是否可接受取决于产品对 RPC 幂等的定义，当前无测试证明。
- Presence/Occupancy 无 UNKNOWN 概念，只能 best-effort。

### 4.3 Fence 与异步任务

| 任务/路径 | 上下文来源 | Fence 后是否继续 | 副作用提交点 | 标签 |
| --- | --- | --- | --- | --- |
| 同步 Operation（HandleMessage 内的发布、RPC） | `beginOperation` 派生 `opCtx`；`fence`/`Detach`/`Close` 调用 `cancelOperationsLocked` | 取消后返回 `ErrSessionOperationFenced`/`ErrSessionFenced`；`handlePublish` 在提交前检查 `context.Cause` | Redis Lua 四字段校验；RPC 无原子 Fence | `CONFIRMED`（Publish）/ `CONDITIONAL`（RPC） |
| `contextSnapshot()` | 返回 `s.ctx`（Session 生命周期 ctx） | `fence` 不取消 `s.ctx`；只有父 ctx 取消（WS/gRPC stream ctx 会取消；KCP 根为 `context.Background()`） | 见下 | `CONFIRMED`（源码） |
| Presence Refresh | `go c.refreshPresence()`；使用 `c.contextSnapshot()` | 父 ctx 未取消时可继续；KCP 上永不取消 | `Presence().Add(...)`，无 Lease 校验 | `CONFIRMED`（源码）/ `NOT VERIFIED`（端到端时序） |
| Occupancy Update | `presenceJoin/Leave` → `publishOccupancy`（同步）；legacy 用 goroutine | Fence 后延迟执行可发布旧 leave/join | `broker.PublishOccupancy` / `PublishTransient`，无 Fence | `CONFIRMED`（源码 + 新增测试覆盖 presenceLeave） |
| Cluster Refresh | `throttledClusterRefresh` 的 goroutine 使用 10s 超时的 `c.contextSnapshot()` | 旧 owner 刷新会收到 `ErrSessionFenced` 并 `disconnectFenced()`；但请求已到达 Redis 才失败 | `CompareAndSwapSessionState` 四字段校验 | `CONFIRMED` |
| Survey Worker | `runSurveyWorker` goroutine 使用 `c.contextSnapshot()` | 父 ctx 未取消时可继续（KCP 不取消）；Survey 为临时操作 | `CountMatchingSubscribers` / `Survey` / Send | `CONFIRMED`（源码） |
| Delayed Cleanup（Hub 移除） | `RemoveSessionIfMatches` | 不会误删新 Session | 本地原子比较 | `CONFIRMED` |
| Delayed Cleanup（Directory 解绑） | `deleteClusterSessionState` → `DeleteSessionLeaseIfOwner` | 跨 owner 时被保护；同 owner 新 Epoch 时被误删（PA-02） | Lua 仅比较 node/incarnation | `CONFIRMED` 缺陷 |
| Close 的 Presence Leave | `context.Background()`，最多 16 并发 worker | 已开始则继续；无 ctx 取消；无 Lease 校验 | `presence.Remove` + occupancy | `CONFIRMED` |

结论：

- Fence 会取消 opCtx 并阻断 Publish/同步 Operation 提交，但 **不会取消 `s.ctx`**。
- KCP 的 session 根上下文是 `context.Background()`，因此 `contextSnapshot()` 不会因 Fence 或连接关闭而取消；所有依赖 `contextSnapshot()` 的异步任务在该传输上缺少取消信号。
- 即使 ctx 被取消，也无法撤销已发出的外部副作用（Presence Add/Remove、Occupancy/Transient 发布、RPC backend 调用）；判断 Fence 是否安全必须看实际提交点，而不是 ctx 状态。当前 Presence/Occupancy 提交点无 Fence（PA-05）。

---

## E. 测试执行结果

### 环境

- Windows PowerShell；`GOWORK=off`
- Go `go1.26.5 windows/amd64`
- Redis standalone：`127.0.0.1:6379`（容器 `phasea-redis-standalone`，Redis 7.4.12）
- Redis Cluster：`192.168.100.163:7000,192.168.100.163:7001,192.168.100.163:7002`（容器 `phasea-redis-7000/7001/7002`，3 主，槽位完整覆盖 0–16383）

### 新增测试文件

| 文件 | 测试 | 验证内容 | 没有验证的内容 |
| --- | --- | --- | --- |
| `pkg/redisbroker/phase_a_audit_test.go` | `TestAudit_DelayedSameOwnerDeleteDeletesNewerLease` | PA-02：Epoch 10 → 11 后，旧 `(node-a, inc-a)` 删除请求会删除 Epoch 11 Lease（PASS = 缺陷存在） | 修复后的行为（尚不存在） |
| `pkg/redisbroker/phase_a_audit_test.go` | `TestAudit_PublishCompensationFailureLeavesSeqIncremented`（`existing_seq` / `absent_seq`） | PA-06：ACL 拒绝 `xadd set del` 时，XADD 失败 + 补偿失败导致 seq 遗留递增（2 或 1），Stream 长度 0（PASS = 缺陷存在） | 补偿失败后的修复/隔离；OOM/WRONGTYPE；响应丢失 |
| `internal/session/phase_a_audit_test.go` | `TestAudit_IdempotencyKeyIgnored_PublishTwice`（`persistent` / `transient`） | PA-03：相同 `idempotency_key` 连续发布两次，broker 被调用 2 次（PASS = 缺陷存在） | Redis 响应丢失；多 Node 重试；去重 TTL |
| `pkg/transport/grpc/handler_lifecycle_audit_test.go` | `TestAudit_GRPCServerDisconnectLeavesRecvPumpBlocked` | PA-04：真实 gRPC server 主动 Disconnect 后，`runtime.Stack` 检出 Handler Recv pump 阻塞在 `chan send`（PASS = 缺陷存在） | 长时 goroutine 增长统计；其它 transport |
| `pkg/transport/grpc/real_worker_lifecycle_test.go` | `TestAudit_RealGRPCTransportWorkerExitsAfterClose` | PA-04 历史缺口：真实 bufconn gRPC stream 首次 `SendMsg` 阻塞到 stream `Context().Done()`；`Close` 在预算内返回错误、RPC teardown 后 Worker 退出、`WriteMany` 返回 `ErrTransportClosed`（PASS = 修复有效） | WS/QUIC/KCP（由既有测试覆盖）；与 Lease Fence 的并发组合 |
| `internal/runtime/phase_a_audit_test.go` | `TestAudit_StalePresenceLeaveIgnoresNewOwnerLease` | PA-05：目录 Lease 属于 `node-b/inc-b/epoch 2` 时，`node-a` 的 `presenceLeave` 仍删除 presence 并发布 occupancy，目录查询次数 0（PASS = 缺陷存在） | 真实 Redis presence store；两 Node 端到端时序；KCP 异步任务 |

### 执行的命令与结果

| # | 命令 / 环境 | 结果 |
| ---: | --- | --- |
| 1 | `go vet ./...` | PASS（无输出，exit 0；写入报告前再次执行 PASS） |
| 2 | `go test ./... -count=1 -p 1`（串行全量，`GOWORK=off`） | **FAIL**：仅 `internal/runtime` 的既有 `TestBatcher_WindowFlush` 失败（`broadcast_batcher_test.go:226`，期望 `batch:[1 2]`，实际 `batch:[1]`）；其余包全部 `ok`（`pkg/redisbroker` 66.612s、`internal/runtime` 237.510s、各 transport 包 PASS） |
| 3 | `go test ./internal/runtime -run '^TestBatcher_WindowFlush$' -count=20` | PASS（0.587s，20 次全过；确认是负载相关的时序脆弱测试，不是确定性失败） |
| 4 | 并行全量（前一轮，带 `MESSAGELOOP_TEST_REDIS_REQUIRED=1`、`MESSAGELOOP_TEST_REDIS_CLUSTER_ADDRS=...`）`go test ./... -count=1` | **FAIL（仅既有测试时序问题）**：`pkg/redisbroker.TestRedisFencedPublish_ValidatesLeaseAtomically` 在 `fenced_publish_test.go:86-95` 等待 Pub/Sub marker 1s 超时；原因是 `admin.Subscribe(...)` 后未等待 SUBSCRIBE 确认即发布。单独 `-count=5` PASS；`pkg/redisbroker` 单包全量 PASS（72s） |
| 5 | `MESSAGELOOP_TEST_REDIS_REQUIRED=1` + Cluster 地址：`go test -count=1 ./pkg/redisbroker -run 'TestAudit_\|TestRedisCluster' -v` | PASS（2.524s）：`TestRedisClusterOptions_ShareOneHashTag`、`TestRedisCluster_FencedPublishAndTakeover`、`TestRedisCluster_StateCASAndMonotonicEpoch`、`TestRedisCluster_PresenceAndUserIndex`、`TestRedisCluster_BrokerStartLiveDelivery`、`TestRedisCluster_CommandBusAndControlPlaneScans`、`TestAudit_DelayedSameOwnerDeleteDeletesNewerLease`、`TestAudit_PublishCompensationFailureLeavesSeqIncremented`（两个子用例）全部 PASS |
| 6 | `MESSAGELOOP_TEST_REDIS_REQUIRED=1` + Cluster 地址：`go test -count=1 ./internal/runtime -run 'TestRedisCluster_NodeStartsAndPublishes' -v` | PASS（2.221s） |
| 7 | `go test -count=1 ./internal/session -run 'TestAudit_' -v` | PASS（0.232s）：persistent/transient 两个子用例 PASS |
| 8 | `go test -count=1 ./pkg/transport/grpc -run 'TestAudit_' -count=20` | PASS（20.340s） |
| 9 | `go test -race -count=5 ./pkg/transport/grpc -run 'TestAudit_'` | PASS（6.299s） |
| 10 | `go test -race -count=5 ./internal/session -run 'TestAudit_'` | PASS（1.218s） |
| 11 | `go test -race -count=1 ./internal/runtime -run '^TestAudit_StalePresenceLeaveIgnoresNewOwnerLease$'` | PASS（3.183s） |
| 12 | `MESSAGELOOP_TEST_REDIS_REQUIRED=1`：`go test -count=1 ./internal/runtime -run 'TestTakeoverRollbackEpochMonotonic\|TestDelayedTakeoverCommandAfterRollback\|TestLeaseExpirationReclaimEpochMonotonic\|TestLeaseDeleteRecreateEpochMonotonic\|TestTakeoverRace_OldSessionPublish\|TestTakeoverUnknownFinalStateDoesNotRollback\|TestDelayedOrdinaryCommandRejectedByDirectoryEpoch' -v` | PASS（94.707s；含 `TestTakeoverRace_OldSessionPublish` 45.70s、`TestTakeoverRace_OldSessionPublishTransient` 48.46s） |
| 13 | `MESSAGELOOP_TEST_REDIS_REQUIRED=1`：`go test -count=1 ./pkg/redisbroker -run 'TestRedisFencedPublish_ValidatesLeaseAtomically\|TestRedisFencedPublish_FailClosedWhenRedisUnavailable\|TestRedisPublishScript_XADDErrorRollsBackSeqIncrement\|TestRedisPublishScript_PUBLISHErrorStillCommitsHistory' -v` | PASS（0.426s） |
| 14 | 早前（新增 Handler/Worker 审计测试之前）的 `go test ./...` 与 `go test -race ./...` | PASS（生产代码此后未修改；本轮新增测试另行以定向 + race 验证） |

### 失败原因说明

两个全量测试失败都来自**既有测试的时序假设**，与本轮新增审计测试无关（本轮未修改任何生产代码或既有测试）：

1. `TestRedisFencedPublish_ValidatesLeaseAtomically`：`admin.Subscribe(...)` 返回后未等待 `SUBSCRIBE` 确认即发布，并行全量负载下 1s 内未收到 marker。单独重复 5 次及 `pkg/redisbroker` 单包全量均通过。
2. `TestBatcher_WindowFlush`：`MaxDelay=20ms`，测试在两次 `Deliver` 之间 `Sleep(5ms)` 并期望两条消息合并为一个 batch；串行全量高负载时第一条消息的窗口先到期并按单条 flush。孤立 `-count=20` 全部通过。

按任务要求：这两项失败不能视为 PASS；但也不能归因于审计改动。报告如实记录并保留为后续测试稳定性修复项（不在本阶段修改）。

---

## F. 后续工作建议

### 必须修复（Correctness）

| 优先级 | 项 | 建议 | 依赖 |
| ---: | --- | --- | --- |
| P1 | PA-02 Delayed Same-Owner Delete | 将 `lease_version` 纳入 `SessionLeaseOwnerDeleter` 接口与 `deleteSessionLeaseIfOwnerScript` 的比较字段（四字段完整 Token）；同步更新 `cluster_state.go`、`cluster_repair.go`、Sim Directory；把 `TestAudit_DelayedSameOwnerDeleteDeletesNewerLease` 反转为“旧 Delete 必须失败且 Epoch 11 Lease 保留” | 无前置依赖 |
| P1 | PA-04 gRPC Handler Recv pump 泄漏 | 让 Recv pump 在 Handler 退出后不会阻塞在 `recvCh` 发送（例如 Handler 退出信号/可取消发送/关闭后的 drain 设计，同时保持 grpc-go “单 goroutine Recv、最多一条在途消息” 契约）；把 `TestAudit_GRPCServerDisconnectLeavesRecvPumpBlocked` 反转为“断开后无残留阻塞 goroutine” | 无前置依赖 |
| P1 | PA-03 Publish Result Unknown | 为 Publish 引入稳定 OperationID（可复用/明确协议 `idempotency_key`）与服务端去重记录：记录 OperationID → 结果（seq/stream/offset）及 TTL（覆盖实际重试窗口），在同一 Slot 的 Lua 中完成检查与提交；区分“确定未提交/已提交/可能已提交（UNKNOWN）”，broker 层对 Redis 超时/断连/响应丢失返回 UNKNOWN 语义；多 Node 并发重试保持幂等 | 与 PA-07 的 Cluster 单 Slot 布局兼容；需要协议/产品确认 `idempotency_key` 语义 |
| P2 | PA-05 Presence / Occupancy Fencing | Session 派生的 presence/occupancy 操作携带 `(session_id, node_id, incarnation_id, lease_version)`，在提交点（Redis Lua / 同 Slot）原子比较 Lease；延迟清理与 refresh 在提交前校验所有权；把 `TestAudit_StalePresenceLeaveIgnoresNewOwnerLease` 反转为“旧 owner leave 不删除新 owner presence”；系统级管理操作保留独立授权接口，不复用 Session 派生路径 | 可复用 PA-02 的完整 Token 定义；Presence key 已带共享 hash tag，便于同 Slot 校验 |
| P2 | PA-06 Lua 补偿失败 | 不能依赖 Lua 自动回滚：评估把 seq 分配后移/改为可幂等恢复的设计，或对补偿命令使用 `pcall` 并在失败时返回可识别错误、打点、隔离/修复策略；补充 seq 与 Stream 一致性校验与运维修复说明 | 与 PA-03 的提交/重试语义相关；修复前需架构评审选择方案 |

### 必须补测试（Verification）

| 优先级 | 项 | 测试 |
| ---: | --- | --- |
| P1 | PA-01 数据恢复边界 | Redis 重启（持久化开/关）、primary failover 丢失未复制写入、AOF/RDB 回退、旧备份恢复、`FLUSHDB`/Counter 删除、Snapshot 恢复后 `lease_version <= epoch_counter` 校验；把手动 DR 流程演练为可重复脚本 |
| P1 | PA-02 | 延迟同 owner Delete vs 同 Node 新 Epoch Lease 的确定性测试（修复后断言保留新 Lease）；Repairer 场景同样覆盖 |
| P1 | PA-03 | Redis 执行成功后切断响应的 UNKNOWN 测试；同 OperationID 重试返回原结果且不重复；去重 TTL 覆盖重试窗口；多 Node 并发重试；Cluster 模式下同 Slot 去重 |
| P1 | PA-04 | 持续服务端断开下 goroutine 计数不增长；真实 WS/QUIC/KCP 与 Lease Fence 并发竞态；gRPC Handler 在 Recv 错误/关闭两条路径都不泄漏 |
| P2 | PA-05 | 两 Node（sim + 真实 Redis）takeover 后延迟 presence leave/refresh 竞态；Legacy presence join/leave 的 stale 广播；KCP 上 Fence 后异步任务行为 |
| P2 | PA-06 | 补偿失败的其它原因（OOM/WRONGTYPE/权限）、PUBLISH/PEXPIRE 失败矩阵、响应丢失、失败后修复/一致性校验 |
| P2 | PA-07 | 真实 Redis Cluster master failover、Slot 迁移/MOVED/ASK、连接池耗尽与重建、脚本异常路径；`CROSSSLOT` 防御性测试（即使当前不可达） |
| P2 | 测试稳定性 | 修复 `TestRedisFencedPublish_ValidatesLeaseAtomically`（等待 SUBSCRIBE 确认）与 `TestBatcher_WindowFlush`（避免固定 5ms 睡眠假设）的时序脆弱性 |

### 运维边界（Operational）

- **PA-01 持久化与灾备**：生产 Redis 必须启用持久化并验证恢复流程；使用足够副本确认（如 `WAIT`/`min-replicas` 等部署约束）避免 failover 丢失已确认的 Epoch Counter 写入。
- **PA-01 恢复后校验**：从快照/旧备份恢复后必须校验并修复 `lease.lease_version <= epoch_counter`；若 Counter 丢失且无法恢复，需要按已知最大 LeaseVersion 手动抬升，并确认所有旧命令/延迟结果已过期。
- **PA-01 Standalone ↔ Cluster 迁移**：必须同时迁移 Lease、Snapshot、无 TTL Epoch Counter、Stream/seq/retained、Presence、命令状态等（文档 §12.2）；不得只迁移 Lease 而遗漏 Counter。
- **PA-07 单 Slot 边界**：当前是单 Slot 兼容模式，所有 MessageLoop Key 位于同一 Slot/同一 master；容量与可用性不随 Cluster 节点数水平扩展。若需要水平分片，必须重新设计 Lease/Stream 的原子提交边界（独立阶段）。
- **PA-07 运维文档一致性**：README/示例配置/设计文档已明确上述边界；需在部署模板中禁用 Cluster 模式 `db != 0` 与 `addr`+`addrs` 混用（代码启动校验也会拒绝）。

### 可接受风险（Accepted Risk）

- **系统级发布路径不携带 Session Fence**：`Node.Publish` / `Node.PublishTransient`（`internal/runtime/node.go:727-729`、`:787-789`）为系统/Server API 路径，按设计使用独立授权；前提是不得被 Session 派生路径复用。当前 Presence 派生路径部分使用了 `PublishTransient`（PA-05），不属于可接受范围。
- **Presence / Occupancy 失败不阻塞订阅/发布**：store 失败仅 warn + 计数，不回滚订阅（KD-K14 的产品决策）；但“失败 best-effort”与“旧 owner 可写入”是两件事，后者仍需 PA-05 修复。
- **Legacy presence channel 默认关闭**：开启时走无 Fence 的 transient 发布；在 PA-05 修复前应保持默认关闭并提示风险。
- **Sim/Fake Directory 的两步 CAS + Snapshot 非原子回退**：仅用于 fake/noop 目录；生产 Redis 目录使用单 Lua，已由源码与 Cluster 测试确认。
- **gRPC Close 在 SendMsg 阻塞时返回 disconnect 帧发送错误**：这是有界行为（不无限阻塞），`WriteMany` 仍以 `ErrTransportClosed` 失败；真实测试已确认。可接受，但需注意调用方日志会看到 Close 错误。
- **RPC 外部副作用不可撤销**：ctx 取消不能撤回已发出的 backend 调用；是否可接受取决于 proxy/backend 的幂等与 ctx 语义，当前未验证。
- **Redis Cluster 单 Slot 容量限制**：已明确声明为设计取舍（非缺陷），在容量规划中作为已知风险接受。

---

## 结论

当前 `main` 在 Phase A 主路径（四字段 Ownership Token 的 CAS/Snapshot/Publish、Lua 单 Slot 原子性、真实 gRPC Worker 退出、DeliverOffset 仅在成功后推进、Redis Cluster 单 Slot 兼容）上已有扎实的源码与测试证据；但仍存在：

- **P1 `NOT FIXED`**：PA-02 同 owner 延迟删除；
- **P1 `PARTIALLY FIXED`**：PA-03 无 OperationID/幂等与响应丢失分类；PA-04 gRPC Handler Recv pump goroutine 泄漏；
- **P1 `OPERATIONAL BOUNDARY`**：PA-01 数据恢复后的 Epoch 单调性依赖 Redis 持久化与运维流程；
- **P2 `NOT FIXED`**：PA-05 Presence/Occupancy 无 Ownership Fencing；PA-06 补偿失败导致 seq 泄漏且无修复/隔离；
- **P2 `PARTIALLY FIXED`**：PA-07 核心单 Slot 兼容已实现并验证，故障转移/重定向/Slot 迁移路径未验证。

以上发现等待架构评审确认；本阶段不修改生产代码，不开始后续修复。
