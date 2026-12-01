# MessageLoop 架构与实现评审（2026-11-20）

- **基线**：`main` @ `b74910c`（`refactor(deps): 上游随 GitHub 机构更名迁 lynxland`）
- **评审方式**：全量源码通读（272 个 Go 文件 / 83k 行，其中非测试代码约 1.9 万行）+ 逐包执行验证；对每条发现均打开对应代码核实，未采用推测。
- **验证基线**（本机，Redis 127.0.0.1:6379 未启动）：

| 检查 | 结果 |
|---|---|
| `GOWORK=off go build ./...` | 通过 |
| `GOWORK=off go vet ./...` | 通过（0 条） |
| `go test ./...`（逐包） | 全部通过（24 包） |
| `go test -race ./internal/session ./internal/runtime` | 通过 |
| 全套耗时 | 约 4 分钟，其中 `pkg/redisbroker` 134s、`internal/runtime` 79s |

> **覆盖面声明**：本机没有 Redis，`internal/runtime` / `pkg/redisbroker` / `sdks/go` e2e 的 Redis 集成用例按仓库既定约定静默 skip。因此“全绿”不覆盖 Redis 路径，CI（`MESSAGELOOP_TEST_REDIS_REQUIRED=1` + redis:7 service）才是完整门禁。

---

## 1. 架构总评

**分层是清晰且自洽的**，依赖方向单一（`cmd → pkg/transport → internal/runtime → internal/session → internal/{authz,channel,stream,...}`），没有循环依赖；`internal/runtime.Node` 作为组合根，把 broker / cluster / proxy / presence / survey 编排在一起，`cmd/server/main.go` 只做装配。

值得肯定的具体设计（不是泛泛的“结构清晰”）：

1. **Broker 接口把契约写成了文档**（`internal/stream/broker.go:169-197`）：投递顺序（同频道串行、跨频道并发）、错误语义（handler error 不代表 publish 失败）、gap 分类、epoch 语义全部显式化，并明确警告“新实现若并发投递同频道会破坏客户端可见顺序”。这是本仓库最有价值的抽象。
2. **Takeover 模块把本地 resume 的身份代数收敛成三条比较器**（`internal/session/takeover.go`）：delegate 路由 → attachment 指针身份 → transport 身份。历史上该区域的 P0（RWMutex 重入死锁、stale shell 误杀）都产生于此，模块化后语义可读、可测。
3. **namespace 校验上移到单一 dispatch 入口**（`internal/session/namespace.go:120`），并给出逐类型的豁免清单 + census 测试防漂移。这比“每个 handler 记得自己检查”强一个量级。
4. **fail-closed 的启动门**：admin 非回环绑定必须带 token（G5）、cluster 无法分配 node_epoch 直接拒绝启动、HMAC 命令总线密钥不可读拒绝启动、batching 参数在 `Validate` 期拒绝而非运行期兜底。
5. **工程纪律**：非测试代码 0 处 TODO/FIXME；CI 含 build / vet / 生成代码漂移检查 / `-race` / protocol 与 SDK 独立模块测试 / golangci-lint。

**主要风险画像**（本次发现集中在三处，而非架构方向）：

| 风险类别 | 说明 |
|---|---|
| 文档承诺与实现脱节 | `Attach` 的“传输探活”、`SetGapHandler` 的“不得阻塞”都是写在注释里的强契约，代码没兑现 |
| 关闭/收尾路径的时序 | batcher 的 `Close` 不是屏障、`DrainAll` 超时后 cluster 关闭拿到已过期 ctx |
| 客户端契约未闭环 | 服务端定义完整 3500-3514 语义，两个 SDK 仍全部按“临时故障”无限重连 |

---

## 2. 本次新发现

### P1 — 高影响、修复成本低

#### P1-1 `Attach` 的“传输探活”是空操作，注释承诺的 fail-fast 不存在

`internal/session/session.go:278-284`

```go
if err := att.Transport.WriteMany(); err != nil {
    return fmt.Errorf("attach: transport probe failed: %w", err)
}
```

`Transport.WriteMany(...)` 是可变参数，这里传了 **0 个帧**。四个实现（`pkg/transport/{ws,grpc,quic,kcp}/transport.go`）都是 `for ... range msgs` / `for i := 0; i < len(messages); i++`，零帧即零迭代，恒返回 `nil`。

**后果**：注释声称“a transport that is already closed fails the attach synchronously (§6)”，实际做不到。Detached 窗口内 transport 已死的场景下 `Attach` 返回成功、writer 启动，直到第一次写失败才 `Close`——客户端先收到 `Connected` 再被断开（3512 而非 3000/3502 的正确归类也随之偏移）。

**修复**：给 `Transport` 接口加 `Healthy() error`（WS 检查 `conn` 是否被关闭、gRPC/QUIC/KCP 检查各自的 `closed` 标记——三者本来就有该字段），或写一帧零长度探测并在对端忽略。若判断不值得，就把注释里的承诺删掉，避免后续维护者按注释推理。

#### P1-2 两个 SDK 仍不消费 3503 / 3514 断连码（历史 P1 未闭环）

- Go：`sdks/go/client.go:576` 无条件 `go c.reconnectLoop()`；`reconnectLoop`（:2120-2178）只看 `ReconnectMaxAttempts`，从不读断连码。
- TS：`sdks/ts/src/transport/websocket.ts:79-88` 的 `onclose` 只把 `event?.code` 透传，`reason` 丢弃；全仓 `grep 3503|3514` 在 `sdks/` 下 0 命中（只有 `disconnect.go:17` 的一行注释）。

**后果**：服务端 `DisconnectForceNoReconnect(3503)`、`DisconnectUnsupportedVersion(3514)` 的语义是“别再连了”，SDK 却按指数退避无限重试——升级窗口或主动封禁场景下，客户端会持续轰击服务端，且用户侧表现为“永远连不上、没有任何原因提示”。

**修复**：`reconnectLoop` 入口读取 `lastDisconnect *DisconnectError`，3503/3514 直接停止并回调 error handler，3500（跨租户 resume 拒绝）丢弃 SessionId 降级为全新会话；TS 侧补 `DisconnectError` 类型并透传 `reason`。同时把 `disconnect.go:17` 的“3000, 3500-3513”改成 3500-3514。

#### P1-3 `handleSubRefresh` 缺“已订阅”门，可伪造 presence leave

`internal/session/client.go:1471-1505`

namespace 已由中央 precheck 覆盖（历史 P0 #4 的前半），但**后半的 `alreadySubscribed` 门仍然缺失**：

```go
for _, ch := range refresh.Channels {
    p := c.rt.FindProxy(ch, "subscribe")
    ...
    aclReq := &proxy.SubscribeAclProxyRequest{Channel: ch}   // 无 UserID/SessionID/Token
    aclResp, err := p.SubscribeAcl(ctx, aclReq)
    if err != nil || aclResp.Error != nil {
        _ = c.rt.RemoveSubscription(ch, c)                    // 未订阅时是 no-op
        if c.rt.ShouldTrackPresence(ch, ephemeral) {
            c.rt.PresenceLeave(ctx, channel, c.session, c.user, ephemeral)  // 但这里照样广播 leave
        }
    }
}
```

`Node.RemoveSubscription` 对未订阅频道直接 `return nil`，而 `presenceLeave`（`internal/runtime/node.go:1392`）**无条件** `PublishTransient` 一条 leave 事件。于是客户端只要发 `SubRefresh{Channels:["ns:任意频道"]}`，且该频道命中一条 subscribe ACL 路由并拒绝，就能向该频道广播一条“某 session 离开了”的假事件——同租户内的 presence 污染 / 事件放大（每频道一次同步 proxy RPC + 一次广播）。

**修复**：循环头加 `if !c.hasSubscription(ch) { continue }`；同时把 `aclReq` 补齐 `UserID/SessionID/Token`（与 `checkSubscribeACL:896-903` 对齐），否则后端无法做身份维度的撤销决策，也无审计身份。

---

### P2 — 中影响

#### P2-1 `publicationBatcher.Close()` 不是屏障，且 `wg.Add` 与 `wg.Wait` 存在并发

`internal/runtime/broadcast_batcher.go:155-175` + `:125-136`

```go
func (b *publicationBatcher) Close() {
    b.closeOnce.Do(func() { close(b.done) })
    go func() { b.wg.Wait(); close(finished) }()
    select { case <-finished: case <-time.After(batchCloseWaitTimeout): }   // 2s 后放弃等待
    ... // 兜底 flush 存活 accumulator
}
```

两个问题：

1. **Close 之后仍可创建 accumulator**：`Deliver → accumulatorFor` 没有任何“batcher 已关闭”的判断，只在 `b.accs` 里查/建。`Node.Shutdown` 先 `batcher.Close()` 再 `DrainAll`，但 broker 的投递并未停止（broker ctx 由 lynx 取消，晚于 OnPreStop），这中间到达的 publication 会新建 accumulator + goroutine。
2. **WaitGroup 误用**：Close 超时返回后，其 `wg.Wait()` goroutine 仍在运行；随后 `accumulatorFor` 的 `b.wg.Add(1)` 与仍在进行的 `Wait` 并发，违反 `sync.WaitGroup` 文档约束（“new Add calls must happen after all previous Wait calls have returned”），可 panic（`WaitGroup is reused before previous Wait has returned`）。
3. **静默滞留**：`append` 在持锁后判断 `!a.closed` 才入队；若 flusher 已走完 `run()` 的 `flush → close` 序列，而 append 在此之前拿到锁，消息会留在 `a.buf` 里再无读者——既不投递也不报错。

**修复**：给 batcher 增加 `closed atomic.Bool`，`Deliver` 开头 `if b.closed.Load() { return b.immediate(ch, pub) }`；`Close` 内先置位再关 `done`；`accumulatorFor` 在 `Add` 前复查 closed 并在持 `b.mu` 时完成，避免与 `Wait` 竞争。

#### P2-2 兜底 flush 与 flusher 自身 flush 可并发，破坏同频道顺序保证

`internal/runtime/broadcast_batcher.go:172-175`（Close 的 `acc.flush`）与 `:360-382`（`flush` 的实现）

`flush` 的设计是“交换缓冲 → 解锁 → 广播”，因此两次并发 `flush` 会各自拿到不同的子集并**并发**调用 `hub.BroadcastPublications`。Close 的超时分支（flusher 卡在 10s 写预算里）正好制造了这个并发窗口，结果是同一频道的两批消息在客户端线序上可交错——而整个 batching 设计（以及 `Broker` 接口的顺序契约）都建立在“同频道串行”之上。

**修复**：`flush` 用 `a.flushing` 标志串行化（或 Close 的兜底改为“只 wake flusher、不再自己 flush”，超时后转而走 `immediate` 逐条发送）。

#### P2-3 `onGap` 串行 `Send` 阻塞 catch-up 主循环

`internal/runtime/node.go:1624-1652`

```go
ctx := context.Background()
for _, c := range recipients {
    if err := c.Send(ctx, out); err != nil { ... }   // Send 阻塞到写确认
}
```

`SetGapHandler` 的契约明确写着“The handler runs on the broker's catch-up path and **must not block**”（`internal/stream/broker.go:236-239`）。而 `Send → enqueueBytes` 会等到 writer 的写确认，单订阅者的写预算上限就是 `broadcastWriteBudget = 10s`。调用链是 `catchUpMissed → checkCatchUpGap → notifyGap → onGap`，全部跑在 `runPubSub` 的消费者 goroutine 上——一个大频道 + 一个慢写订阅者，就能让整条 live 消费循环停摆数十秒，期间 go-redis 的 1024 缓冲溢出即丢消息（`noteLiveSeqGap` 只是记录，不补）。

对比同文件的 `deliverPresenceEvent:1532` 已经采用“小扇出串行 / 大扇出 64 并发 + 阈值”的模式，`onGap` 没有理由例外。**修复**：改为 `go n.onGap(...)`（并加单频道去重/限流），或复用 `deliverPresenceEvent` 的扇出骨架。

#### P2-4 会话身份字段存在无锁读写（resume 期间的潜在数据竞争）

写入侧在 `c.mu` 下完成（`client.go:512-526`、`finishConnect:570-591`），但读取侧大量直接访问字段：

| 位置 | 读取 |
|---|---|
| `internal/session/client.go:1006-1008`（handleRPC） | `c.client`、`c.session`、`c.user` |
| `:1142`、`:1163-1164`（handlePublish） | `c.user`、`c.user`/`c.session` |
| `:1483-1501`（handleSubRefresh） | `c.session`、`c.user` |

本地 resume 时，新连接的 goroutine 会在 `existing.mu` 下改写这些字段，而旧连接（已降级为 shell）的读循环仍在 `delegate` 上执行 handler——两者对同一字段的读写在锁外并发。`go test -race` 目前绿，是因为没有用例同时压这条路径，不代表不存在。

同包已有 `UserID()`/`SessionID()`/`ClientID()` 访问器且带锁。**修复**：handler 内统一走访问器（或一次性 `snapshotIdentity()` 取三元组），把裸字段访问限制在持锁的临界区内。

#### P2-5 Redis broker 每条消息都过一把全局写锁

`pkg/redisbroker/pubsub.go:335-342` + `:392-405`

```go
func (b *redisBroker) dispatch(channel string, pub *stream.Publication) {
    if b.deliveryActive.Load() {
        b.deliverChans[...] <- delivery{...}
        b.clearDegraded(channel)      // 每条消息：degradedMu.Lock()
        return
    }
```

`clearDegraded` 内部是 `b.degradedMu.Lock()` + map 查找，即使绝大多数频道从未 degraded。16 个投递 worker 在每条消息上争抢同一把互斥锁——这是数据面最热的位置之一。**修复**：用 `atomic.Int64` 计数器做“是否存在 degraded 频道”的快速路径（为 0 直接返回），或改 `sync.Map`/分片。

#### P2-6 关停时 `Cluster.Shutdown` 拿到的是已过期的 ctx

`internal/runtime/node.go:265-293`

```go
ctx, cancel := context.WithTimeout(context.Background(), DefaultShutdownTimeout)  // 10s
defer cancel()
...
select { case <-done: case <-ctx.Done(): log.Warn(...) }   // 超时后 ctx 已过期
if n.cluster != nil {
    if err := n.cluster.Shutdown(ctx); err != nil { ... }  // 立刻返回 context.DeadlineExceeded
}
```

`DrainAll` 一旦超时（大连接数 + Redis 慢时很容易），控制面关闭就变成“对所有组件立即取消”，Redis 订阅/客户端/租约续期 goroutine 未走完正常收尾。虽然进程随后退出，但会丢失“注销本节点租约”这类有序退出语义（对等节点要等到租约 TTL 才判死）。**修复**：cluster 关闭使用独立的 `context.WithTimeout(context.Background(), ...)`，不复用 drain 的预算。

---

### P3 — 可维护性 / 一致性

| # | 发现 | 位置 | 说明 |
|---|---|---|---|
| P3-1 | `Runtime` 是 38 方法的上帝接口 | `internal/session/runtime.go:107` | 为打破 `session → Node` 循环依赖而设的单一宽缝。任何 session 侧测试替身都要实现 38 个方法；session 包因此静态依赖 cluster/proxy/survey/occupancy/authz/metrics/config/stream 8 个包。建议按角色拆成 `HubAccess`/`Identity`/`PresenceAPI`/`PublishAPI`/`ClusterAPI`/`ProxyAPI`/`SurveyAPI`/`RecoveryAPI`，由 `nodeRuntime` 一次性组合 |
| P3-2 | `pkg/*` 依赖 `internal/*`，对外不可导入 | `pkg/transport/*`、`pkg/redisbroker` | `ws.NewServer(opts, node *runtime.Node)` 的参数类型是 internal 包，外部模块无法构造/引用，`pkg/` 的“可公开导入”惯例名不副实（commit 73e50d7 已记录为过渡态）。建议按计划整体下沉 `internal/`，或把 `Node` 依赖改为 protocol 模块内的窄接口 |
| P3-3 | `go.work` 指向已删除的 `./shared` | 仓库根（未跟踪） | `use ( . ./sdks/go ./shared )`，`shared` 早已更名 `protocol`。任何保留该文件的开发者执行 `go build ./...` 直接报 `cannot load module shared`（本次评审即以 `GOWORK=off` 绕过）。建议改为 `.` / `./protocol` / `./sdks/go`，并在 README 补一条 `go work use` 生成步骤 |
| P3-4 | 文档类型名漂移 | `AGENTS.md:78,103`、`.github/copilot-instructions.md:43` | 仍写 `NewClientSession` / `ClientSession` / `EncodingTypeJSON`；实际类型是 `Session`（`Client` 为过渡别名），没有 `EncodingType`。指导 agent 的文件写错类型名，会持续诱导新代码走别名 |
| P3-5 | 日志双轨 | `cmd/server/main.go:228` | `slog.Info("allocated cluster node epoch", ...)` 走 stdlib 默认 handler，绕过 lynx/zap 配置（级别、编码、采样都不生效）。改用 `log.InfoContext` |
| P3-6 | `index()` 每次调用堆分配 | `internal/session/hub.go:150-158` | `fnv.New64a()` 返回 `hash.Hash64` 接口，逃逸到堆；该函数在每次订阅/退订/广播查找上都被调用。可内联 FNV-1a（`pkg/redisbroker/pubsub.go:320` 已有同样实现）或 `sync.Pool` |
| P3-7 | 3502 语义复用 | `internal/wire/disconnect.go:49-54`；`session.go:619` | 注释是“did not become authenticated in configured interval”，实际还用于 fencing 失效（`Fence(DisconnectStale)`）。客户端无法区分“认证超时”与“会话被接管” |
| P3-8 | `key_id` 指标标签基数无界 | `internal/metrics/metrics.go:244-252`；`internal/serverapi/auth.go:533` | 每个 API key 生成一组时间序列（× method × result），key 轮换后旧序列永不回收。属设计 G7 的有意取舍，建议加 `key_id` 上限或改为“前 N 个 + other” |
| P3-9 | 注释语言不一致 | `internal/session/runtime.go:100-104`、`session.go:74` | `Runtime` 的段落注释为中文、`user string // 用户 ID`，其余 99% 为英文。建议统一（英文或全中文，与团队约定一致即可） |
| P3-10 | 核心包测试时长偏高 | `pkg/redisbroker` 134s、`internal/runtime` 79s | 无 Redis 时仍慢，说明大部分时间花在探测超时/真实 sleep 上。建议 `testing.Short()` 分层（快测 <30s 供本地，全量留给 CI），并让 Redis 探测走 100ms 级 dial timeout |

---

## 3. 历史发现闭环状态（对 2026-09-14 评审复核）

| 历史编号 | 结论 | 证据 |
|---|---|---|
| P0-1 `MarkMetricsCharged` 死锁 | **已修复** | `client.go:116-133` 持锁分支改用 `MetricsTransportLabel(c.protocol)`，并留注释说明原因 |
| P0-2 WS 解压炸弹 | **已修复** | `pkg/transport/ws/handler.go:168` `io.LimitReader(r, maxSize+1)` |
| P0-3 stale shell 误杀 | **已修复** | `takeover.go` 三条比较器 + `closeIfServingHandoff` 比较 transport |
| P0-4 SubRefresh 越权 | **评审时部分修复 → 本轮已补齐** | namespace 原由中央 precheck 覆盖；`alreadySubscribed` 门与 ACL 身份见 §7 |
| P1-5/6 SDK 无视断连码 | **评审时未修复 → 本轮已补齐** | 见 §7 |
| P2-11 RPC 代理严格 protojson | **已修复** | `internal/proxy/http.go` 全部 7 处 `protojson.UnmarshalOptions` 均已带 `DiscardUnknown: true`（:46/154/190/222/254/414/471） |

---

## 4. 最佳实践对照

| 维度 | 评价 | 备注 |
|---|---|---|
| 错误处理 | 良好 | `fmt.Errorf("ctx: %w")` 统一包装；`errors.Is/As` 用于类型分支；`errors.Join` 聚合 saga 回滚错误；通知类调用显式 `_ =` 并注释意图 |
| 并发 | 良好（有局部缝隙） | 分片锁 + per-channel saga 锁 + 双泳道队列；`Close/Fence/Detach` 幂等且带身份校验；缝隙见 P2-1/2/4 |
| context 传播 | 良好 | 请求路径全程透传；`context.Background()` 的 57 处几乎都在收尾/指标/日志路径，属合理用法（P2-3/P2-6 例外） |
| 资源治理 | 良好 | 队列深度、survey 注册表、batcher 缓冲均有显式上限；goroutine 扇出全部有信号量或阈值 |
| 接口设计 | 良好（一处过宽） | `Broker`/`Transport`/`PresenceStore` 窄而明确；`Runtime` 过宽（P3-1） |
| 可观测性 | 良好 | 指标按触发/结果打标签，包含 backpressure、gap、fence、slow-consumer 等真实故障面；仅 P3-8 基数需设限 |
| 测试 | 优秀 | 800+ 测试函数、表驱动、`-race`、有 bench；缺口是 resume 并发路径与两种 SDK 的断连码语义 |
| 依赖管理 | 良好 | 直接依赖全部最新且 pin 版本；`lynx`/`x` 随机构更名迁移干净；无未使用依赖 |
| CI | 优秀 | build/vet/生成物漂移/race/protocol 模块/SDK/TS/lint 全链路；唯一缺口是无覆盖率门禁（仅上传） |

---

## 5. 建议的修复顺序

1. **P1-3 → P1-1**（各 1-2 行核心改动，安全/正确性收益最大）
2. **P1-2**（SDK 断连语义，涉及两端 + 测试，建议单独一个 commit）
3. **P2-3 → P2-1 → P2-2**（都在广播/收尾链路，建议一次改完并补“Close 后 Deliver”“慢订阅者 + gap”两个回归用例）
4. **P2-4 → P2-6 → P2-5**（一致性/关停/性能，可并行）
5. P3 按团队节奏处理；其中 P3-3、P3-4 是纯文档/环境问题，可立即顺手修

---

## 6. 结论

**架构方向没有问题，不需要重构。** 分层、契约表达、fail-closed 纪律、测试文化都在及格线之上很多，属于“设计意图明确且大体兑现”的代码库。

真正需要处理的是**三类缝隙**：注释里承诺而代码没做的强契约（P1-1、P2-3）、关闭/收尾时序（P2-1、P2-2、P2-6）、以及跨端语义未闭环（P1-2、P3-7）。这些都不是方向性错误，而是“最后 5% 的实现”欠账；代价是排查成本高（症状通常是“偶发丢消息”“关停慢”“客户端反复重连”），因此建议按上表顺序逐条收口，而不是攒到下一次大版本。

---

## 7. 修复记录（评审后同会话完成）

三条 P1 已在本轮修复，每条都带回归用例，并验证过“去掉修复即失败”。

| 编号 | 修复内容 | 改动文件 | 回归用例 | 验证 |
|---|---|---|---|---|
| P1-1 | `session.Transport` 新增 `Healthy() error`；四个传输实现真实探测（WS 新增 `closed` 原子标记与 `ErrTransportClosed`、gRPC 复用 `closed`、QUIC/KCP 经 `framing.Writer.IsClosed`）；`Attach` 改用 `Healthy` 取代零帧 `WriteMany`；WS `Close` 改为 CAS 幂等（不再对已关闭连接重发 close 帧）；全部测试替身与 sim 补实现 | `internal/session/{transport,session}.go`、`pkg/transport/{ws,grpc,quic,kcp}/transport.go`、`pkg/transport/framing/framing.go`、`internal/cluster/sim/world.go` 及 8 处测试替身 | `TestTransport_Healthy`（ws）；既有 `TestSession_AttachFailure_ClosesSession` 的 `probeErr` 改由 `Healthy` 兑现（此前是靠测试替身模拟真实传输并不具备的行为） | `go build/vet` 全绿；session、4 个传输包单测 + `-race` 绿 |
| P1-2 | Go SDK：`DisconnectError` 增加 `Terminal()`/`RejectsResume()` 与 3500/3503/3514 常量；读循环与 gRPC 信封两路都记录最近断连；`reconnectLoop` 每轮开头判定终态并上报后停止；3500 时丢弃 session ID 降级新会话；连接建立后清空判定。TS SDK：新增 `DisconnectError`（含 `terminal`/`rejectsResume`），WS 关闭帧保留 code+reason 并以该错误拒绝 `recv()`，`onClose` 增加第二个结构化参数（首参仍为 code，向后兼容）；`attemptReconnect` 同策略，`waitForConnection` 遇终态立即失败而非等超时；导出新类型 | `sdks/go/{client,disconnect}.go`、`sdks/ts/src/client/{client,disconnect,index}.ts`、`sdks/ts/src/transport/websocket.ts`、`sdks/ts/src/index.ts` | `sdks/go/disconnect_policy_test.go`（9 码表 + 两个终态码停连 + 3500 丢会话 + 3512 保留会话）；`sdks/ts/test/disconnect.test.ts`（6 例，含关闭帧 code/reason 透传与 1000 不伪造判定） | Go SDK 全量绿；TS 99 例全绿 + `npm run build` 通过 |
| P1-3 | `handleSubRefresh` 循环头加 `hasSubscription` 门控（未订阅频道不触发 proxy 调用与 leave 广播）；`SubscribeAclProxyRequest` 补齐 `UserID`/`SessionID`（该请求无 token 字段，`SubRefresh` 协议本身不携带） | `internal/session/client.go` | `TestSession_SubRefresh_OnlyTouchesSubscribedChannels`（断言 proxy 只收到 1 个频道且带身份、leave 只发 1 条、Ack 仍下发） | 去掉门控后该用例失败（proxy 收到 2 个频道），恢复后通过 |

修复后全量验证：`go build ./...`、`go vet ./...` 通过；`internal/{session,runtime,serverapi,cluster,config,authz,stream,proxy}`、`pkg/{transport/*,topics}`、`pkg/redisbroker`、`protocol` 模块、`_examples/chatroom` 编译、Go SDK 全量、TS SDK 构建与 99 例测试全部通过；`-race` 覆盖 session 与 ws 传输。

**仍未处理**：P2-1/2/3/4/5/6 与 P3-1…P3-10（见 §2），其中 P2-1（batcher `Close` 屏障）、P2-3（`onGap` 阻塞 catch-up）建议下一个迭代优先。

---

## 8. 第二轮修复记录（2026-12-01）：P2 全部 + P3 低风险项

P2 六条全部修复；P3 处理了文档漂移、日志双轨、堆分配、注释语言与测试时长五项，P3-1/2/7/8 未动（理由见下）。

| 编号 | 修复内容 | 改动位置 | 回归用例（均已验证"去掉修复即失败"） |
|---|---|---|---|
| P2-1 | batcher 增 `closed atomic.Bool`：`Deliver` 见到 closed 直接走 `immediate`；`accumulatorFor` 在 `b.mu` 下复查并返回 nil；`Close` 先置位、再取一次 `b.mu` 作栅栏、最后启动 `wg.Wait` | `internal/runtime/broadcast_batcher.go` | `TestBatcher_CloseIsBarrier`（Close 后不得新建 accumulator） |
| P2-2 | `Close` 的扫尾改为 `flushAbandoned`：仍有 `inFlight` 广播时放弃该批（history catch-up 兜底）并计数返回，否则自行广播一次——不再与 flusher 并发 | 同上 + `internal/runtime/node.go`（`Shutdown` 记录被放弃的频道数） | `TestBatcher_CloseNeverOverlapsInFlightBroadcast`（峰值并发必须为 1；去掉保护后 Close 阻塞在 5s 上限被杀） |
| P2-3 | `onGap` 只保留快照/信封/计数，扇出交给后台协程，并用 `gapSlots` 限并发（16）；扇出内部按 presence 的节奏小规模串行、大规模有界并发 | `internal/runtime/node.go` | `TestNode_OnGapDoesNotBlockCaller`（写阻塞的订阅者不得拖住 `onGap`） |
| P2-4 | 新增 `identitySnapshot()`（一次 RLock 取三元组）；RPC/发布/订阅/退订/集群刷新路径全部改走它，不再裸读 `c.client/c.session/c.user` | `internal/session/client.go` | `TestSession_HandlerIdentityIsRaceFree`（并发"resume 改写" + 发布处理，`-race` 下无告警） |
| P2-5 | `degradedCount atomic.Int64` 镜像；`clearDegraded` 在计数为 0 时直接返回，不碰全局锁；mark/clear/reset 三处同步维护 | `pkg/redisbroker/{redis,pubsub}.go` | `TestRedisBroker_ClearDegradedFastPath`（持锁状态下调用必须立即返回） |
| P2-6 | `Cluster.Shutdown` 使用独立的新预算，不再复用可能已过期的 drain ctx | `internal/runtime/node.go` | 无新增用例：完整构造 5 个集群依赖的代价高于收益，由既有 Shutdown 测试与代码审阅覆盖 |
| P3-4 | `AGENTS.md`/`copilot-instructions.md` 类型名改为真实存在的 `NewClient`/`Session`，去掉不存在的 `EncodingTypeJSON`/`ClientSession`，断连码范围更正为 3000-3514 | `AGENTS.md`、`.github/copilot-instructions.md` | 文档类，无需测试 |
| P3-5 | `slog.Info` → `log.InfoContext`（与包内统一，走 lynx/zap 的 slog handler） | `cmd/server/main.go` | 同上 |
| P3-6 | `hub.index()` 内联 FNV-1a，去掉 `fnv.New64a()` 的接口逃逸与堆分配 | `internal/session/hub.go` | `TestHub_IndexMatchesFNV1a`（与 `hash/fnv` 逐桶比对，含 CJK 通道名） |
| P3-9 | `Runtime` 段落注释与 `user` 字段注释改为英文，与全包一致 | `internal/session/{runtime,session}.go` | 文档类 |
| P3-10 | Redis 探测改为 `MaxRetries: -1` + `DialTimeout: 200ms`：`pkg/redisbroker` 121s → 29s，`internal/runtime` 74s → 56s | `pkg/redisbroker/cluster_command_bus_test.go`、`internal/runtime/cluster_redis_integration_test.go` | 计时验证 |

**未处理及理由**：

- **P3-1（`Runtime` 38 方法上帝接口）**：拆分需要一次性改动 12+ 个测试替身与全部 handler 调用点，属独立重构，建议单独立项。
- **P3-2（`pkg/*` 依赖 `internal/*`）**：`pkg/` 下 45 个文件仍导入 internal，方向是把 `Node` 依赖收窄成 protocol 模块内的接口，同样属结构性改造。
- **P3-7（3502 语义复用）**：真正修复要新增一个"会话被接管"的断连码并同步两端 SDK 的终态表，属协议变更，需先定语义再改。
- **P3-8（`key_id` 标签基数）**：是设计 G7 的有意取舍，改法（上限 / 前 N + other）需要产品口径确认。
- **P3-10 的 `testing.Short()` 分层**：本轮只做了探测提速（收益最大）；剩余耗时来自 survey/heartbeat 的真实 5s 超时等待，加 `-short` 门控会牺牲默认覆盖，留给需要快速本地循环时再定。

**验证**：`go build ./...`、`go vet ./...` 通过；全量 `go test ./...` 通过；`-race` 覆盖 `internal/session`、`internal/runtime`、`pkg/redisbroker`。

