# MessageLoop Phase B1 — Delivery Offset Semantics Design

日期：2026-12-22

状态：设计评审稿。本文只定义语义、状态转换、最小调整建议和测试矩阵；不修改生产代码，不实现 Gap Recovery、周期性 Reconciliation 或恢复调度。

## 1. 基线

| 项目 | 值 |
|---|---|
| 分支 | `main` |
| Commit | `2a72531ce8d13cdd2f2d231bcf499370f156824e` |
| 描述 | `v1.4.0-rc.2-20-g2a72531` |
| Go | `go1.26.5 windows/amd64` |
| 工作区 | 另有 Phase B Stage 1 文档 `docs/design/session-ownership-reliability.md`；本文为新增设计文档 |

本设计以当前 HEAD 的实际代码为准，不假设历史 commit 中的行号或行为仍然成立。

## 2. 范围与结论

B1 只解决 Delivery Offset Semantics：

1. Offset 的精确定义、分配域和连续性判据。
2. 观察、写入和确认的分层术语。
3. Channel、Node、Session、Attachment 的状态边界。
4. 现有并发和失败语义。
5. 恢复检查点的更新规则。

明确排除：

- Gap Recovery 算法和修复流程（B2）。
- 周期性 Reconciliation（B3）。
- 完整恢复调度、自动分页重试和跨层状态收敛（B4）。
- 新增客户端 ACK 协议。
- exactly-once 投递承诺。

核心结论：

1. 当前 `Subscriber.DeliveredOffset` 实际是 **per Session、per exact channel 的 Max Confirmed Written Offset**，不是“客户端已收到/已处理”，也不是连续游标。
2. Redis broker 的 `lastOffsets` 是 **per Node、per exact channel 的 Max Observed Offset**，只用于去重和本地 catch-up 基线，不能当作任何 Session 的写入检查点。
3. 当前协议没有客户端投递 ACK；`PublishAck` 是发布请求的 ACK，不是订阅端接收确认。因此 **Client Acknowledged Offset 未定义**。
4. 正常 live 路径在同 channel 上通过 broker worker、batcher 锁和 Session 单 writer 保持顺序；并行 fanout 只并行不同 Session，不会对同一 Session 的同 channel data 帧交错。
5. `DeliveredOffset` 可以跨越已失败、已丢弃或结果未确认的更早消息，因此不能称为连续游标。
6. 恢复回放当前只更新局部 `ChannelRecovery.Offset`，不更新 Hub 的 Session 偏移检查点。跨节点 resume 后再发生 takeover 时，快照可能缺失或过期，导致应恢复的历史被跳过。
7. History 出现 gap 时，当前 `RecoverComplete.position` 仍可能回显最后一条已写出的消息。SDK 会写入该位置并暴露 gap，但下一次恢复可能从 gap 之后开始。B1 应将恢复检查点保守化：gap 时不得越过未证明覆盖的位置。

## 3. 术语与精确定义

### 3.1 基础对象

**Offset** 是持久化 Publication 在一个分配域内的日志位置：

```text
(exact channel, broker stream epoch) -> monotonically assigned uint64 offset
```

规则：

- Offset 只对持久化 Publication 有语义；transient Publication 固定为 `0`，不进入 History，不参与任何 Offset 状态。
- Offset 的比较只在同一个 `StreamEpoch` 内有效。任一侧 epoch 为空时不能证明同代；两侧都非空且不同则视为代际重置。
- `offset + 1` 在恢复路径中是 History 的 **inclusive read floor**（`History(ch, sinceOffset, ...)` 会返回 `offset >= sinceOffset` 的条目），不表示下一个 Offset 一定是 `checkpoint + 1`。
- Redis 的 `Offset` 从 Stream ID 解码；它单调但不是稠密序列。连续性证明使用同脚本分配的 `Publication.Seq`。内存 broker 的 `Offset` 本身就是 1 起的稠密序列，`Seq` 为 0。

**Visible Publication** 是在某个接收者视角下已通过当前可见性条件的持久化 Publication：

- Session 必须已订阅 exact channel 或匹配 wildcard pattern。
- 订阅入口已通过 namespace、Authorizer/ACL 和 topic/pattern 校验。
- 对恢复路径，还要求 exact channel、`recover=true`、channel policy 允许 History/Recover，且不是 transient-only。

因此，不能假设 Channel 的所有历史消息对每个 Session 都可见。连续性只对一个明确的起点之后、且接收者可见的条目序列有意义。

### 3.2 四类 Offset 状态

| 术语 | 精确定义 | 当前物化状态 |
|---|---|---|
| **Max Observed Offset** | 某个接收组件在一个 exact channel、同一 epoch 内观察到的最大 `Publication.Offset`。观察发生在过滤和去重之后、Transport.Write 之前。 | Redis broker 的 `lastOffsets` 是 Node/Channel 级 Max Observed Offset；Node 与 Session 没有独立物化该值 |
| **Contiguous Observed Offset** | 在接收者可见条目的日志序列域中，能证明无缺失的最高前缀位置。Redis 用 dense `Seq` 判断，内存用 dense `Offset` 判断；`Seq=0` 的 legacy entry 只能证明“未知”，不能证明连续。 | 未物化。Redis `lastSeqs` 是最大观察 seq，不是连续前缀；`HistoryPage.Gap` 只描述本页证据 |
| **Max Written Offset** | 某个 Session 在一个 exact channel 上，某个 outbound frame 中的最大 Offset，且该 frame 的 `Transport.Write` 向调用方返回 `nil`。多消息批共享一个 frame，因此成功后记录批内最大 Offset。 | `Subscriber.DeliveredOffset`；快照投影为 `ClusterSessionSnapshot.ChannelOffsets` |
| **Contiguous Written Offset** | 在 Max Written Offset 的基础上，还要求该 Session 可见条目的此前前缀无缺失。 | 未物化。B1 不新增该状态；gap 修复留给 B2 |

`Max Written Offset` 需要补充两个边界：

1. `Transport.Write` 返回 `nil` 只证明服务端 transport 接受了写入，不证明客户端收到、解码或处理该消息。
2. 当广播共享预算超时，`enqueueBytes` 会先返回 `context.DeadlineExceeded`；frame 仍在队列中，之后可能实际写成功，但当前不会记录为 Written。因此现有字段是 **Max Confirmed Written Offset**，可能低于实际最大写入值。这是保守方向：后续恢复可能重复，不会因此跳过该消息。

### 3.3 Client Acknowledged Offset

当前 v2 客户端协议没有订阅端对 Publication 的接收/处理 ACK：

- `proto/messageloop/client/v2/service.proto:18` 定义的 `InboundMessage` oneof 没有 publication/delivery ACK。
- `proto/messageloop/client/v2/service.proto:148` 定义的 `PublishAck` 只回给发布请求，携带发布落 History 后的 Position。
- SDK 内部的 `channelOffsets` 是客户端本地游标，不是服务端可验证的确认。

因此：

```text
Client Acknowledged Offset = undefined in B1
```

不得把 `Transport.Write == nil`、`RecoverComplete`、SDK 本地 cursor 或 `PublishAck` 伪装成客户端确认。

## 4. 状态作用域

| 层级 | 必须维护的状态 | 可以共享的状态 | 不应维护的状态 |
|---|---|---|---|
| Channel / Broker log | Offset 分配、History、dense Seq、StreamEpoch | Redis Node 内 `lastOffsets` 可作为 channel 级去重/观察基线 | 不保存 per Session 写入结果 |
| Node | broker dispatch/batching 的 per-channel 顺序；Redis `lastOffsets`/`lastSeqs` | Node 级 channel 观察基线对本地所有 Session 共享，但不能当成任一 Session 的写入结果 | 不需要 per Node 的 Session offset 副本；不需要统一 offset 服务 |
| Session | per exact channel 的 Max Confirmed Written Offset；wildcard 不建立 per-session offset | Session 状态是快照和恢复的权威投影 | 不需要 per Session 的 Max Observed Offset |
| Attachment | 无 Offset 语义；只负责 frame 写入和关闭 | send queue/writer 属于当前 attachment，但 Offset 状态属于 Session | 不需要 per Attachment 独立 offset；否则 Detach/Attach 后无法表达同一 Session 的连续恢复 |
| Cluster snapshot | `ChannelOffsets`（Max Written 投影）与 `BrokerEpoch` | 快照是跨 Node 的 Session 状态投影 | 不把 Node broker `lastOffsets` 写入 Session 快照 |

Redis broker 的 `lastOffsets` 虽然可覆盖 wildcard 命中的 concrete channel，但那是 Node 级观察/去重基线；Hub 仍只对 exact subscription 记录 per Session offset，wildcard pattern 不记录 per-session offset。

## 5. 当前实现审查

### 5.1 Offset 分配

**Redis broker**

- `pkg/redisbroker/redis.go:327` 的 Lua publish script 原子执行 dense seq `INCR`、`XADD` 和 live `PUBLISH`。
- `pkg/redisbroker/redis.go:343` 到 `pkg/redisbroker/redis.go:374` 展示 `INCR`、`XADD`、TTL 和 live envelope 生成顺序。脚本对 `XADD` 失败会恢复 seq counter；`XADD` 成功后 History 提交成立，TTL/PUBLISH 失败不回滚。
- `pkg/redisbroker/redis.go:550` 到 `pkg/redisbroker/redis.go:554` 从 Stream ID 解析 Offset，并写回 `Publication.Offset/Seq`。

结论：Offset 分配在持久化提交时成立；后续投递失败不会撤销 Offset。Redis Offset 单调但不稠密，连续性必须看 `Seq`。

**Memory broker**

- `internal/stream/broker_memory.go:83` 到 `internal/stream/broker_memory.go:90` 定义 `channelHistory.nextOff`，从 1 开始。
- `internal/stream/broker_memory.go:347` 到 `internal/stream/broker_memory.go:371` 在 channel history mutex 下递增 Offset、写入 ring 并入队，保证同 channel offset 分配和 dispatch 顺序一致。
- `internal/stream/broker_memory.go:417` 到 `internal/stream/broker_memory.go:447` 中 transient Offset 固定为 0，并与持久化消息共享同 channel dispatch shard。

结论：内存 broker 的 Offset 是 dense，但仍不能与 Redis Stream ID 的 Offset 混用作连续性判据。

### 5.2 Node 观察与排序

**Redis delivery worker**

- `pkg/redisbroker/pubsub.go:292` 到 `pkg/redisbroker/pubsub.go:327` 启动固定 worker 池，`deliveryWorkerIndex` 将同一个 channel hash 到同一个 worker。
- `pkg/redisbroker/pubsub.go:819` 到 `pkg/redisbroker/pubsub.go:868` 的 `deliverOnce` 在 `deliverMu` 内检查并更新 `lastOffsets`，再 dispatch 到 worker。它去重 `offset <= lastOffsets` 的消息，并把 `lastOffsets` 更新为当前 Offset。

结论：

1. 同 channel 的 handler 调用按 worker 串行。
2. `lastOffsets` 在 handler 执行前推进，因此它是 Max Observed，不是写入确认。
3. 更低 Offset 到达会被当作 reorder/dedupe 丢弃；这不代表任何 Session 已写入。

**Memory dispatch**

- `internal/stream/broker_memory.go:27` 的 dispatch shard 按 channel hash，将同 channel 持久化与 transient 消息交给同一 worker。
- `internal/stream/broker_memory.go:347` 到 `internal/stream/broker_memory.go:371` 在 Offset 分配同一锁内入队，保证同 channel 进入 worker 的顺序。

**Broadcast batching**

- `internal/runtime/node.go:249` 到 `internal/runtime/node.go:255` 将 broker handler 接到 hub；batcher 开启时替换为 `publicationBatcher.Deliver`。
- `internal/runtime/broadcast_batcher.go:87` 到 `internal/runtime/broadcast_batcher.go:128` 说明 broker 对同 channel 串行调用 `Deliver`，transient 走 immediate ordered path。
- `internal/runtime/broadcast_batcher.go:254` 到 `internal/runtime/broadcast_batcher.go:287` 定义 per-channel accumulator 和 `fanoutMu`，用于串行同 channel 的 batched fanout 与 immediate fanout。
- `internal/runtime/broadcast_batcher.go:427` 到 `internal/runtime/broadcast_batcher.go:455` flush 在 `fanoutMu` 内调用 hub；`internal/runtime/broadcast_batcher.go:512` 到 `internal/runtime/broadcast_batcher.go:540` 的 immediate path 先等待并 drain，再持有同一锁发送。

结论：batching 不引入同 channel offset 乱序；accumulator 也不是 offset 状态，只是顺序和背压机制。

### 5.3 Hub fanout 与 Session 写入

- `internal/session/hub.go:258` 到 `internal/session/hub.go:269` 定义 `Subscriber.DeliveredOffset`，注释称其为 highest offset successfully delivered。
- `internal/session/hub.go:380` 到 `internal/session/hub.go:389` 要求 batch 内 publications 属于同 channel、按 Offset 顺序且 Offset > 0。
- `internal/session/hub.go:414` 到 `internal/session/hub.go:419` 计算 batch 的 `maxOffset`。
- `internal/session/hub.go:556` 到 `internal/session/hub.go:580` 中每个订阅者只有 `sendFrame` 返回 nil 才标记 `delivered`。
- `internal/session/hub.go:620` 到 `internal/session/hub.go:627` 在 fanout 完成后以 batch max 更新每个成功订阅者。
- `internal/session/hub.go:684` 到 `internal/session/hub.go:718` 使用 max-guard 更新 `DeliveredOffset`，不会回退。
- `internal/session/hub.go:599` 到 `internal/session/hub.go:617` 的并行 fanout 只并行不同 subscriber；`internal/session/hub.go:770` 到 `internal/session/hub.go:786` 将 exact 与 wildcard 匹配按 SessionID 去重。

Session 写入链路：

- `internal/session/client.go:181` 到 `internal/session/client.go:187` 的 `sendFrame` 入队已序列化 frame 并等待写入结果。
- `internal/session/session.go:207` 到 `internal/session/session.go:215` 定义 Control/Data 双 lane；`internal/session/session.go:249` 到 `internal/session/session.go:267` 出队时 Control 优先，但 Data lane 自身保持 FIFO。
- `internal/session/session.go:641` 到 `internal/session/session.go:668` 的 writerLoop 是单 goroutine，逐 frame 调用 `Transport.Write`。
- `internal/session/session.go:779` 到 `internal/session/session.go:823` 的 `enqueueBytes` 等待 `frame.done`；共享广播预算超时则返回 ctx error，即使 frame 之后仍可能被 writer 写出。
- `internal/session/session.go:289` 到 `internal/session/session.go:335` Attach 时重建 writer；`internal/session/session.go:349` 到 `internal/session/session.go:369` Detach 时关闭 queue，pending frame 失败。

结论：

1. 并行 fanout 不会导致同一 Session 同 channel 的 data 帧交错。
2. Control 优先可能让控制帧插到 data 帧之前，但不会改变同 lane data 帧的相对顺序。
3. `Transport.Write == nil` 只到达服务端写入边界，不等于客户端 ACK。
4. 写错误、写超时、队列满、Detach/Fence/Close 都不会当场推进 `DeliveredOffset`。
5. 由于后续消息可能在 pending/失败消息之后成功写入，`DeliveredOffset` 是 max，不是 contiguous prefix。

### 5.4 快照与恢复

**快照**

- `internal/cluster/state.go:60` 到 `internal/cluster/state.go:73` 定义 `ClusterSessionSnapshot.ChannelOffsets` 与 `BrokerEpoch`。
- `internal/runtime/cluster_state.go:351` 到 `internal/runtime/cluster_state.go:405` 从 Hub exact subscriber 读取 `DeliveredOffset`，只写入非零值，并记录当前 broker epoch。
- `internal/runtime/cluster_resume.go:64` 到 `internal/runtime/cluster_resume.go:167` 远端 resume 读取 snapshot、CAS Lease 并恢复订阅。

**恢复**

- `internal/runtime/client.go:645` 到 `internal/runtime/client.go:760` 构造恢复订阅并发送 Connected；snapshot-only channel 使用 synthetic recover subscription。
- `internal/runtime/recover.go:188` 到 `internal/runtime/recover.go:331` 的 `recoverSubscription` 逐条 `Session.Send` replay publication，并把局部 `lastOffset` 更新为最后一条成功 Send 的 Offset。
- `internal/runtime/recover.go:345` 到 `internal/runtime/recover.go:388` 选择 cursor：resume snapshot offset 优先；snapshot 缺 offset 则 skip；epoch mismatch 则 full recovery；非 resume 时 client cursor 是 hint，无 hint 回退 Hub offset。
- `internal/runtime/recover.go:431` 到 `internal/runtime/recover.go:442` 的 `deliveredOffset` 只读 Hub。
- `internal/runtime/recover.go:478` 到 `internal/runtime/recover.go:505` 将 `ChannelRecovery.Offset` 回显为 `RecoverComplete.position`。

当前缺口：

1. **恢复回放不落 Hub 检查点**：`recoverSubscription` 的 `lastOffset` 只存在于本次函数结果中，`Subscriber.DeliveredOffset` 不变。若跨节点 resume 后再次本地 no-cursor recover，服务端看不到已回放的 Offset；若再次 takeover，snapshot 可能缺失该 channel offset，恢复被 skip。
2. **gap 下的回显位置不保守**：`res.Offset` 直接取 `lastOffset`。当 `HistoryPage.Gap=true` 且仍有部分消息写出时，`RecoverComplete.position` 可能越过未证明存在的洞。Go SDK 在 `sdks/go/client.go:840` 到 `sdks/go/client.go:848` 会无条件写入该 position；`sdks/go/gap.go:41` 到 `sdks/go/gap.go:54` 虽向应用暴露 gap，但不阻止 cursor 前进。
3. **快照与写入没有全局屏障**：快照读取期间并发写入可能晚于读取。这是可接受的 stale snapshot，只会导致重复恢复；不能为了消除该窗口引入全局锁。

### 5.5 协议 ACK

- `proto/messageloop/client/v2/service.proto:18` 到 `proto/messageloop/client/v2/service.proto:29` 的 inbound oneof 无 delivery ACK。
- `proto/messageloop/client/v2/service.proto:148` 到 `proto/messageloop/client/v2/service.proto:151` 的 `PublishAck` 是发布结果。
- 生成代码 `protocol/genproto/messageloop/client/v2/service.pb.go:1352` 也只有该发布 ACK。

结论：B1 不定义 Client Acknowledged Offset。

### 5.6 现有测试证据

| 现有测试 | 已覆盖行为 |
|---|---|
| `internal/session/hub_batch_test.go:19` | 多消息批共享一个 frame；成功后记录 batch max |
| `internal/session/hub_test.go:540` | 慢写超时不推进 subscriber offset |
| `internal/runtime/broadcast_batcher_test.go:213` | 延迟窗口内消息按 offset 顺序同批 |
| `internal/runtime/broadcast_batcher_test.go:283` | oversize immediate send 不越过已缓冲 batch |
| `internal/runtime/broadcast_batcher_test.go:415` | Close 与并发 Deliver 不丢失、不重复、不并发 fanout |
| `internal/runtime/cluster_offsets_test.go:20` | live 写成功推进 per-session offset |
| `internal/runtime/cluster_offsets_test.go:58` | wildcard 不记录 per-session offset |
| `internal/runtime/cluster_offsets_test.go:85` | unsubscribe 后 offset 清理 |
| `internal/runtime/cluster_offsets_test.go:177` | snapshot 包含 per-channel offset |
| `internal/runtime/cluster_offsets_test.go:287` | remote resume 的 server offset 优先于 client cursor |
| `internal/runtime/cluster_offsets_test.go:327` | snapshot 缺 offset 时 skip，不回放全历史 |
| `internal/runtime/recover_test.go:157` | 从 cursor+1 回放并回显最后位置 |
| `internal/runtime/recover_test.go:644` | offset 0 不是 fresh 语义 |
| `internal/runtime/recover_test.go:675` | 无 cursor 且无 server offset 时 skip |
| `internal/runtime/recover_test.go:704` | 无 cursor 时回退 Hub delivered offset |
| `pkg/redisbroker/pubsub_test.go:743` | `lastOffsets` 与 dense seq 并行推进 |
| `pkg/redisbroker/pubsub_test.go:848` | catch-up middle gap 的 LastGood 通知 |

这些测试未覆盖：恢复回写 Hub 检查点、partial gap 时保守回显、恢复与 live 写并发、Detach 后 pending frame 丢失而后续写推进 max 的语义。

## 6. 状态转换与更新规则

### 6.1 状态流

```text
Broker Publish commit
    -> Channel Offset assigned (persistent only)
    -> Node Max Observed (Redis lastOffsets / handler input)
    -> Batcher or direct fanout
    -> Session queued frame
    -> Transport.Write returned nil
    -> Session Max Confirmed Written Offset
    -> Cluster snapshot projection
    -> recovery read floor = checkpoint + 1
```

每一步只向前推进，不反向推导上一层的语义：

- Max Observed 不证明 Written。
- Max Written 不证明 Client received/processed。
- Client cursor 不证明服务端状态。

### 6.2 Offset 分配

| 事件 | 规则 |
|---|---|
| Persistent Publish commit | 在 `(channel, epoch)` 内分配 Offset > 0；Offset 与 Redis Seq 一起写回 Publication |
| Publish write/commit failure | 调用方收到错误，不返回可恢复 Offset；已成功提交的 History 不因后续投递失败撤销 |
| Transient Publish | Offset 固定为 0；不进入 History、不更新任何 Offset checkpoint |
| Epoch reset | 旧 epoch 的 offset/seq 不再与当前代比较；恢复从 History 开头或安全起点重新建立 |

### 6.3 Node 观察

Redis `lastOffsets` 更新规则：

1. `pub.Offset == 0`：直接 dispatch，不更新 baseline。
2. `pub.Offset <= lastOffsets[channel]`：去重；严格更低记为 reorder。
3. `pub.Offset > lastOffsets[channel]`：在 dispatch 前更新 baseline 和（若有）`lastSeqs`。

该状态允许所有本地 Session 共享，因为它是 broker 观察与去重基线，不包含任何 Session 写入结果。

### 6.4 Session 写入

对每个 `(session, exact channel)`：

| 写入结果 | Max Confirmed Written Offset |
|---|---|
| `Transport.Write` 返回 `nil` | `new = max(old, frameMaxOffset)`；批 frame 的 `frameMaxOffset` 是批内最大 Offset |
| `Transport.Write` 返回 error | 不更新 |
| 广播共享预算超时 | 不更新；frame 之后可能实际写出，仍按未确认处理 |
| queue full / session closed / detached | 不更新；pending frame 失败 |
| 订阅被移除 | 删除该 channel 状态；重订后从 0 开始，除非 client cursor 或 snapshot 提供外部恢复起点 |
| wildcard delivery | 不建立 per-session offset 状态 |

`max` 是必要规则：恢复回放和 live fanout 可能并发，不允许旧完成结果回退新状态。它同时意味着 Max Written 不是 Contiguous Written。

### 6.5 快照

`ClusterSessionSnapshot`：

1. 只导出 exact channel 的 Session Max Written Offset。
2. 只导出非零值；0 表示没有持久化写入检查点。
3. 同时导出 broker epoch。
4. 快照可与写入并发；允许读到略旧值。旧快照导致重复，不允许因为竞态跳过。
5. 远端新 Owner 恢复 Session 时，应将 snapshot 中的 channel offset 作为本地 Session 投影的初始 Max Written，而不是等第一次 live 写入后才出现。

### 6.6 恢复检查点

恢复输入优先级保持当前语义：

```text
fresh=true                         -> read from head
snapshot epoch mismatch            -> read from head, report epoch reset
resume snapshot has ChannelOffsets -> checkpoint = snapshot offset
resume snapshot missing offset     -> skip
non-resume client cursor set       -> checkpoint = cursor (hint)
non-resume cursor unset            -> checkpoint = Hub Max Written if >0, else skip
```

回放期间的规则：

1. 每条 replay publication 仍通过 `Session.Send` 写出，成功返回 nil 才计入本次回放的 last written。
2. 若中途 Send 失败，停止继续回放，本次 checkpoint 最多推进到最后一条已确认写出的消息。
3. 若 `HistoryPage.Gap == false`：
   - `RecoverComplete.position` = last successfully written offset。
   - Session Max Written 更新为该 offset。
   - `Truncated=true` 但无 gap 时也允许推进；后续分页从该位置继续。
4. 若 `HistoryPage.Gap == true`：
   - B1 不计算完整 contiguous prefix，也不尝试修复洞。
   - 恢复检查点不得越过 pre-replay cursor；`RecoverComplete.position` 应回显保守 checkpoint，而不是最后一条已写出的消息。
   - 已写出的部分消息可能在下一次恢复重复；这是 at-least-once 下的安全方向。
   - B2 可以引入更精确的 LastGood/contiguous prefix，减少重复。
5. epoch reset：
   - 新 epoch 内无 gap 的部分可以按新 offset 域建立 checkpoint。
   - wire 上仍报告 `GAP_REASON_EPOCH_RESET`，不能假装旧 cursor 可直接换算。
6. skip、History error、quota exhausted：
   - 不推进 Session checkpoint。
   - `RecoverComplete` 回显既有 cursor 或 unset，不把未写出位置当作 authoritative。

### 6.7 断线、重连与 Takeover

| 场景 | 规则 |
|---|---|
| 本地 Detach | Session 订阅和 Max Written 保留；send queue 丢弃，pending frame 不计入写入 |
| 本地 Attach | 新 queue/writer 复用 Session Max Written；不建立 Attachment offset |
| Close/Fence | 清理本地订阅和 offset；不把清理动作当作任何消息写入 |
| Remote takeover | 新 Owner 从 snapshot 采用旧 Owner 的 Max Written；旧 Transport 已在途写入可能造成重复 |
| 新 Owner replay | 按 snapshot checkpoint 恢复；成功且无 gap 后更新新 Owner 的本地投影 |
| 旧 Owner in-flight write | 可能与新 Owner replay 重复；Message ID `channel-offset` 供客户端去重，不通过改 Offset 掩盖 |

## 7. 最小必要设计调整

B1 不需要新增架构层、外部存储、独立 offset 服务或通用状态机。建议的最小调整如下，等待评审后再实现。

### 7.1 术语与字段澄清

- 将内部字段 `Subscriber.DeliveredOffset` 语义命名为 `MaxWrittenOffset`，或在暂不重命名时同步修正注释，明确它是 confirmed transport write，不是 client delivery/ack，也不是 contiguous cursor。
- `ClusterSessionSnapshot.ChannelOffsets` 保留现有 JSON key `channel_offsets` 以兼容已持久化 snapshot；注释改为“per Session per exact channel 的 Max Written checkpoint”。
- 不改 v2 proto schema，不新增 ACK。

### 7.2 Hub 投影更新入口

新增一个小的 Hub 方法，例如：

```go
func (h *Hub) MergeMaxWrittenOffset(channel string, session *Session, offset uint64)
```

语义：

- 只处理 exact channel，`offset > 0`。
- 查找当前 `(channel, session)` subscriber。
- 在现有 subShard lock 内执行 max-guard。
- 不发送任何消息，不影响 wildcard，不创建订阅。

用途：

1. 新 Owner 从 `ClusterSessionSnapshot.ChannelOffsets` 采用初始 checkpoint。
2. recovery replay 成功后合并 last confirmed written offset。

这不是新增状态，而是把既有 `recordDeliveredOffsets` 的 max-guard 逻辑暴露给 recovery 路径的最小入口。

### 7.3 Recovery 内部区分三个值

`recoverSubscription` 不应只有一个 `res.Offset` 同时承担三种语义。建议区分：

| 内部值 | 含义 |
|---|---|
| `preReplayCheckpoint` | 恢复起点；gap 时的保守回显值 |
| `lastWritten` | 最后一条 `Session.Send` 返回 nil 的 Offset |
| `safeCheckpoint` | 可写回 Hub/`RecoverComplete.position` 的位置 |

规则：

```text
if no gap:
    safeCheckpoint = lastWritten
else:
    safeCheckpoint = preReplayCheckpoint

MergeMaxWrittenOffset(channel, session, safeCheckpoint)
RecoverComplete.position = safeCheckpoint
```

`lastWritten` 仍可用于日志和测试断言，但不能作为 gap 场景的 checkpoint。

### 7.4 不新增的状态

B1 不新增：

- per Attachment offset。
- per Session Max Observed offset。
- Contiguous Observed/Written 字段。
- Client Acknowledged Offset。
- Node 级 Session offset 副本。
- 周期性 reconciliation 或恢复调度器。

若后续 B2 要求“未证明连续就不允许跳过”，届时再评估是否需要 per Session contiguous checkpoint 或 gap state；当前用保守回退可表达 B1 的安全语义。

## 8. B1 测试矩阵

### 8.1 术语与写入语义

| 测试 | 场景 | 断言 |
|---|---|---|
| Batch max written | offsets 1..3 进入一个 Publication frame，`Transport.Write` nil | 每个 exact subscriber 的 Max Written 为 3；frame 内消息顺序 1,2,3 |
| Write failure | Transport.Write 返回 error | 不更新 Max Written；session writer 关闭；后续 write 不产生新 offset |
| Write timeout unknown | 广播预算超时，frame 仍在 queue 且稍后 Write nil | Hub 记录不推进；允许实际写入成为重复，不把它当确认 |
| Queue drop on detach | pending frame 后 Detach | frame 结果为 not attached；Max Written 不更新 |
| Detach then later write | 旧 pending frame 失败后 Attach，新 Offset live 写成功 | Max Written 可越过失败旧帧；测试明确该值不是 contiguous |
| Transient excluded | persistent offset 5 后 transient 消息到达 | Max Written 保持 5 |
| Wildcard excluded | exact + wildcard 同时匹配 concrete channel | Session 只收一次；只有 exact subscriber 记录 offset |

### 8.2 顺序与并发

| 测试 | 场景 | 断言 |
|---|---|---|
| Memory channel order | 并发 publish 到同 channel | handler 收到 offset 递增 |
| Redis worker order | 同 channel 消息进入同一 delivery worker | live handler 顺序与 offset/seq 顺序一致 |
| Batcher flush order | 窗口内多个 offset | flush 后批内 offset 递增 |
| Oversize bypass | batch in-flight 后 oversized immediate | immediate 不早于 batch |
| Fanout parallel | >8 subscribers 并行 fanout | 每个 Session 的同 channel data 帧顺序不变 |
| Session writer FIFO | 多个 data frame 入队 | Write 调用顺序与入队顺序一致；control 优先不重排 data 相对顺序 |
| Recovery + live race | replay 与 live broadcast 并发 | Merge 使用 max-guard，不回退；允许重复，不允许旧值覆盖新值 |
| Snapshot + write race | 快照读取与写完成交错 | 快照可能旧；后续恢复重复，不跳过 |
| Unsubscribe + record race | fanout 完成后订阅已被移除 | 不创建或更新已删除 subscription |

### 8.3 恢复与检查点

| 测试 | 场景 | 断言 |
|---|---|---|
| Snapshot wins | snapshot offset 5，client cursor 2 | History read floor 为 6；回放 6..N |
| Missing snapshot offset | snapshot 无 channel offset | recovery skip，不用 client cursor 全量回放 |
| Epoch mismatch | snapshot epoch v1，broker epoch v2 | full recovery，wire gap=epoch reset |
| No cursor fallback | 本地 Hub Max Written 3 | History read floor 4 |
| No cursor no record | Hub 无 offset | skip |
| Replay updates hub | snapshot offset 5，回放 6..10 成功且无 gap | 新 Owner Hub Max Written 10；再次 snapshot 包含 10 |
| Replay partial send failure | 6 成功，7 Send 失败 | checkpoint 6；Complete 不报告 7；quota 只扣已写消息 |
| Replay gap partial | cursor 5，History 返回 7..10 且 gap | wire 可回放 7..10，但 Complete.position 保守为 5；Hub checkpoint 不越过 gap |
| Replay truncated no gap | 回放到 cap | checkpoint 为最后已写 offset，Truncated=true |
| Replay empty gap | cursor 5，History 空且 gap | checkpoint 保持 5，不把 0 当 start |
| History error | broker.History 返回 error | 不更新 checkpoint，Complete error=RECOVER_FAILED |
| Quota exhausted | request quota 为 0 | 不调用 History，不更新 checkpoint，Truncated |
| Re-subscribe reset | unsubscribe 后 re-subscribe 无 cursor | 不继承旧 offset；有 snapshot/client cursor 才可恢复 |
| Snapshot adoption | remote resume 后未发生 live/replay 写入 | 新 Hub 已含 snapshot offset |
| Next takeover after replay | replay 到 10 后再 takeover | 新 snapshot offset 10，不缺失、不回退 |

### 8.4 连续性前提

| 测试 | 场景 | 断言 |
|---|---|---|
| Fresh vs offset 0 | `fresh=true` 与 cursor offset 0 | 前者 from head；后者 read floor 1 并暴露 trimmed head gap |
| Redis seq middle gap | XDEL 中间 entry | HistoryPage.Gap=middle；恢复 checkpoint 不越过 gap |
| Legacy seq unknown | 混合 `Seq=0` entry | 不宣称 contiguous；B1 不修复 |
| Epoch boundary | 两代 offset 相同数值 | 不能互相续读；epoch mismatch full recovery |
| Policy denied | recover/history disabled | skip，不建立 checkpoint |
| Subscription start | Session 在 offset 10 后才订阅 | 不能宣称此前前缀已观察/写入；无 cursor 时不全量回放 |

### 8.5 兼容性

| 测试 | 场景 | 断言 |
|---|---|---|
| Snapshot JSON round trip | 旧 `channel_offsets` 字段 | 新代码可读写，数值和缺失语义不变 |
| Proto no ACK | 遍历 InboundMessage envelope | 不存在 delivery ACK；Client Acknowledged Offset undefined |
| SDK duplicate semantics | gap Complete 后 reconnect | SDK cursor 不越过保守 checkpoint；已写出的部分消息可重复 |

## 9. 留给 B2/B3/B4 的问题

### B2 — Gap Recovery

- 计算 Contiguous Observed/Written 的精确 LastGood。
- partial gap 时减少重复回放的策略。
- live gap 后是否暂停或回退 Max Written checkpoint。
- Redis legacy entry 无法证明连续时的恢复策略。
- 是否需要为 Session 增加 contiguous checkpoint 或 gap state。
- 客户端如何结合 stable Message ID 去重。

### B3 — Periodic Reconciliation

- Node `lastOffsets`、Hub Max Written、snapshot 和客户端 cursor 的不一致检测。
- stale snapshot 的修复频率与触发条件。
- 远端 Node crash 后 snapshot 与 broker History 的对账。
- 哪些不一致允许重复，哪些必须报告 gap。

### B4 — Recovery Scheduling

- `RecoverComplete.truncated` 后的自动分页与重试策略。
- 跨多 channel 的 quota、延迟和优先级。
- takeover 后 replay 与 live delivery 的完整调度顺序。
- UNKNOWN/超时恢复请求的幂等重试。

### 其他后续问题

- 如果产品要求端到端处理确认，需要新增协议级 client ACK 并定义幂等、乱序与重复语义；当前协议不支持，B1 不引入。
- Transport.Write 在不同 transport 的“已接受”含义可能不同；需要为 WebSocket/gRPC/QUIC/KCP 分别保持 Write/Close 竞态测试，但不在 B1 改协议。

## 10. 风险与验收标准

风险：

1. 仅改注释不改行为时，恢复回放后的快照缺失问题仍存在。
2. 恢复检查点更新若在 gap 场景直接使用 last written，会把可发现的洞变成不可恢复的跳过。
3. 将 Redis `lastOffsets` 误用为 Session checkpoint 会造成跨 Session 串扰。
4. 为每个 Attachment 增加 offset 会在 Detach/Attach 和 takeover 后制造状态分裂。

B1 验收标准：

1. 文档、字段和注释不再把 Max Written 称为 client delivery/ack。
2. 恢复回放成功且无 gap 时，Hub/snapshot checkpoint 与实际 confirmed write 一致。
3. gap、失败、跳过和截断场景不推进不安全 checkpoint。
4. 并发 recovery/live/snapshot 只允许重复，不允许回退或跳过。
5. 不新增 B2/B3/B4 机制，不修改公开协议。
