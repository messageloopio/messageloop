# MessageLoop 架构与实现评审（2026-12-04）

- **状态**：P0 八条 + P1 21 条已修复（2026-12-04 当日两轮落地，见 §9 修复记录；P1 含 2 个有意延后子项）；P2 清单待排期
- **基线**：`main` @ `d549a66`（`docs(review): 补第二轮修复记录——P2 六条全闭环,P3 五项收口并说明未处理项理由`），工作区干净
- **评审方式**：主会话建立项目画像 → 按职责切 10 个模块 + 1 个横切，并行分派只读评审（统一发现格式 + 证据要求）→ 汇总去重 → 高严重度逐条打开代码复核。评审全程零代码改动。
- **覆盖范围**：非测试 Go 代码约 1.9 万行（`internal/runtime` 4956、`internal/session` 4329、`sdks/go` 3815、`pkg/redisbroker` 3611、`internal/proxy` 1756、`internal/serverapi` 1553、`internal/config` 993、`pkg/topics` 773、`internal/stream` 732、`cmd/server` 688）+ `sdks/ts` src 5775 行。

## 验证基线（本机，Redis 127.0.0.1:6379 未启动）

| 检查 | 结果 |
|---|---|
| `go build ./...` | 通过 |
| `go vet ./...` | 通过（0 条） |
| `go test ./...` | 全部通过（24 包） |
| `cd sdks/go && go build ./... && go vet ./... && go test ./...` | 通过 |
| `cd sdks/ts && npx jest` | 8 suites / 99 tests 通过 |
| 分层无环 | `go list -deps` 核实 `internal/runtime → internal/session` 单向（复核更正：原报告箭头写反） |

> **覆盖面声明**：本机没有 Redis，`internal/runtime` / `pkg/redisbroker` 的 Redis 集成用例按仓库既定约定静默 skip。因此"全绿"不覆盖 Redis 路径——本报告涉及 Redis 的结论（P0-2、P1-7/8/9/10/11/18）为读码推导，未实机复现；CI（`MESSAGELOOP_TEST_REDIS_REQUIRED=1` + redis:7 service）才是完整门禁。

---

## 1. 架构总评

**架构方向没有问题，不需要重构。** 分层单向无环、`Node` 组合根清晰、`Broker`/`Transport`/`PresenceStore` 窄接口、fail-closed 启动门密集、namespace 中央门 + census 测试防漂移、订阅 Saga 分步提交逆序回滚、恢复收敛到单一 Replayer——这些是真实兑现的设计，不是注释里的口号。

问题集中在两类：

1. **契约写了但实现没兑现**：Broker 的"同频道按 offset 序串行投递"、Position 的 epoch 契约、`gap ⇒ truncated` 不变量、Transport 的关闭语义、命令总线的 HMAC 信任边界。后果是静默丢消息/乱序且不可观测。
2. **出厂路径不可用**：镜像恒 unhealthy、集群示例起不来、G5 安全门可被空主机写法绕过。照文档操作的人直接踩坑。

本轮发现与 2026-11-20 评审基本不重叠：那轮 P1/P2 已全部修复并有回归用例，P3-1/2/7/8 为有意未动项（本轮未重复计入）。唯一继承项是 P1-6①：与上轮 P2-1(3)"静默滞留"同类缺陷——上轮只修了 batcher Close 路径，idle-reap 路径的判空/回收窗口仍在（复核补充）。

---

## 2. P0 — 必须修（8 条，均已逐条复核）

### P0-1 集群 Survey 远端结果在默认配置下系统性丢失

**位置**：`internal/runtime/node.go:927-944`；`internal/runtime/cluster_commands.go:330-337`；`pkg/redisbroker/cluster_command_bus.go:56,821-826`；`internal/survey/defaults.go:21,23`

```go
// node.go:927-944 —— 先等满本地 timeout，再广播
localResults, err := n.localSurvey(ctx, channel, payload, timeout)
...
results, err := n.clusterCommandBus().BroadcastCommand(ctx, &ClusterCommand{...})
```

```go
// cluster_command_bus.go:56,821-826 —— 发送方预算固定 5s（调用方 ctx 无 deadline 时）
defaultCommandTimeout = 5 * time.Second
func ensureCommandTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	if _, ok := ctx.Deadline(); ok { return context.WithCancel(ctx) }
	return context.WithTimeout(ctx, defaultCommandTimeout)
}
```

```go
// cluster_commands.go:330-337 —— 远端拿到命令后才开始自己的 localSurvey，再等满 T
timeout := 5 * time.Second
if rawTimeout, ok := cmd.Metadata[clusterCommandMetaSurveyTimeoutMS]; ok && rawTimeout != "" { ... }
surveyResults, err := n.localSurvey(ctx, cmd.Channel, cmd.Payload, timeout)
```

**影响**：默认 T=5s（上限 10s）时远端应答落在 2T+ε，必然晚于发送方截止 → `expandClusterSurveyResults` 把失败结果转成一条错误项，真实远端答案被丢弃；`Survey.Wait`（`internal/survey/survey.go:138-159`）无早退；总延迟实测 2s→4s、5s→10s、10s→15s：T≤5s 时约 2T，T>5s 时为 T+5s（发送方固定 5s 预算倒挂——复核修正"恒为 ~2T"）。现有 Redis 集成用例用 2s 超时恰好落在安全区，测试全绿掩盖了它。

**建议**：广播与本地收集并行（先发命令再本地等待）；发送方等待预算取 `max(命令预算, 2T + RTT 余量)`；广播失败时保留已收集的本地结果。

### P0-2 Redis 实时投递乱序丢弃 → 永久丢失且完全不可观测

**位置**：`pkg/redisbroker/redis.go:394-433`；`pkg/redisbroker/pubsub.go:791-798,754-771,335-342`；`internal/session/hub.go:713-718`；`internal/runtime/recover.go:369-371`

```go
// redis.go:394-433 —— XADD（Lua 原子）与 PUBLISH 之间夹着 2 次 RTT
res, err := publishScript.Run(ctx, b.client, []string{seqKey, stream}, ...)
offset := parseStreamOffset(id)
b.updateFirstRetained(ctx, ch, offset, ttl)          // XINFO + SET
b.client.Publish(ctx, b.opts.PubSubPrefix+ch, pubSubData)
```

```go
// pubsub.go:791-798 —— 倒序到达与"已投递"被混为一谈
last, ok := b.lastOffsets[channel]
if ok && last >= pub.Offset {
	b.deliverMu.Unlock()
	return          // 无 metric、无日志、无 GapHandler
}
```

```go
// pubsub.go:767 —— 只检测前向跳变，倒序到达不计数
if last > 0 && seq > last+1 { metrics.LiveDropTotal.Add(...); b.markDegraded(channel, "publication_seq_gap") }
```

**影响**：并发发布（多节点，或同节点不同连接）可让大 offset 的 PUBLISH 先到；较小 offset 随后到达被当作"重复"静默丢弃（不可观测点在倒序丢弃本身：无日志、无 GapHandler、degraded 立即被清除；前向跳变已落 `live_drop_total`——复核修正"完全不可观测"）。跨模块放大：hub 把 `DeliveredOffset` 前移（`hub.go:713-718`），恢复时 `sinceOffset = 大offset+1`（`recover.go:369-371`），被丢的消息虽仍在 Stream 里但低于游标，永不重放。附带：seq-gap 的 degraded 标记会被同一条消息的 `dispatch → clearDegraded`（`pubsub.go:335-342`）立刻清除，`live_degraded_channels` 对发布丢失永远读不到（现有单测因 `deliveryActive=false` 走另一分支而全绿）。违反 `internal/stream/broker.go:180-189` 的"同频道按 offset 序串行投递"契约。

**建议**：XADD + PUBLISH 合进同一个 Lua 脚本；去重基准改用稠密 seq；任何丢弃路径必须落指标 + GapHandler；`DeliveredOffset` 改为"连续已投递"簿记而非取最大值。

### P0-3 恢复的"代际"契约三处断裂

**位置**：`internal/runtime/recover.go:74-79,366-368,312-325,467-471,493-508`；`internal/stream/broker_memory.go:68`；`sdks/go/client.go:708,539,818-827`；`sdks/ts/src/client/client.ts:481-491`；对照 `internal/serverapi/api_handler.go:467-470`、`docs/protocol.md:245-247`

```go
// recover.go:74-79 —— 服务端唯一的客户端游标消费点，丢弃 StreamEpoch
func offsetFrom(p *sharedv2.Position) (offset uint64, set bool) {
	if p == nil || p.Offset == nil { return 0, false }
	return p.GetOffset(), true
}
// recover.go:366-368 —— 非 resume 分支：无 epoch 比较，直接当续读点
if offset, set := offsetFrom(sub.Cursor); set { return offset, true, false, offset + 1, "" }
```

```go
// broker_memory.go:68 —— epoch 每进程随机，offset 每进程从 1 重排
epoch: uuid.NewString(),
```

```go
// sdks/go/client.go:818-827 —— 只回写 position，丢弃 truncated/gap/gap_reason
if off, set := posOffset(complete.GetPosition()); set {
	c.offsetMu.Lock(); c.channelOffsets[complete.GetChannel()] = off; c.offsetMu.Unlock()
}
```

```go
// recover.go:312-325 —— epochReset 判定先于"回放满 limit"，且不置 Truncated
if epochReset {
	res.Status = RecoverEpochReset
} else if len(historyPubs) == limit {
	res.Status = RecoverTruncated
} ...
```

**影响**：
1. 单节点（默认 memory broker）重启后，重连客户端缓存的旧代 epoch + offset（`sdks/go/client.go:708,539`）被套到新代历史上 → 拿到任意切片或空集，服务端报 `status=OK / gap=false`，无日志无指标。`Broker.Epoch()` 契约明写"不同代的 position 不可续读"，Server API 侧也做了校验（`api_handler.go:467-470`），只有客户端恢复路径漏了。
2. 两个 SDK 都丢弃 `RecoverComplete` 的 `truncated/gap/gap_reason`——服务端唯一的"没追上"信号在客户端零感知，且 SDK 还把游标推进到服务端回显位置，使丢失从"可发现"变成"不可发现"。
3. epoch 重置时 `truncated=false`，违反 `docs/protocol.md:245-247` 的 `gap ⇒ truncated, never OK`（复核注：两份文档本就互斥——实现一直跟随 `pr-ka-a2-history.md:177`；本轮修复以"满批必 truncated、gap_reason 携带 epoch reset"收口，并已把 protocol.md 修订为精确语义）；"epoch 重置 + 回放满 1000 条"时客户端只拿到前 1000 条却被告知未截断。`RecoverEpochReset` 在指标里落到 `"ok"` 标签（`recover.go:493-508` 无该分支），全仓无测试覆盖。

**建议**：把 epoch 校验下沉为单一入口（`Broker.HistoryFrom(pos)` 或 `Position.ValidateEpoch`），客户端恢复与 Server API 共用；`Truncated: res.Status == RecoverTruncated || res.gap` 使 `gap ⇒ truncated` 成为代码不变量；SDK 补 `OnRecoveryStatus` 回调并规定"gap ⇒ 不推进游标"；补陈旧 epoch 与 epoch-reset 截断的用例。

### P0-4 G5 回环门被空主机绕过（fail-open）

**位置**：`internal/config/config.go:925-935,989,992`；`internal/registryhttp/registryhttp.go:9-13`

```go
// config.go:925-935 —— 空 host 被判为回环
func isLoopbackAddr(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil { host = addr }
	if host == "" { return true }
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
```

**影响**：`server.api.addr: ":9091"` + `allow_insecure: true` 通过 `Validate`（`:989`），而 `net.Listen("tcp", ":9091")` 绑定全部网卡（实测 `net.Listen("tcp", ":0")` → `[::]:port`）→ 无凭证超管 Server API（Namespaces `["*"]` + 全量能力）对外暴露。同一 helper 也守着 `server.http.addr: ":8080"` 无 token（`:992`）→ `/metrics` 与 `/registry/v1/` 的 POST/PUT/DELETE 写端点无鉴权暴露；`registryhttp.go:9-13` 的包注释断言"non-loopback admin bind without a token is rejected at config validation (G5)"在此形态下不成立。自带"空主机 + 无 token 管理面"写法的是 `configs/cluster-example.yaml`（`:8080` 无 `auth_token`）；`config-example.yaml` 的管理面是 `127.0.0.1`（复核更正引用）。

**建议**：空 host 一律判为非回环（fail-closed），并在运行时对 insecure 路径补一次 peer 地址回环判定。

### P0-5 出厂部署路径不可用（3 个子项）

**位置**：`Dockerfile:42,44-45`；`configs/docker.yaml:23-24,26,33`；`cmd/server/main.go:473-475`；`configs/cluster-example.yaml`；`internal/config/config.go:814-820`

```dockerfile
# Dockerfile:44-45 —— 不带 Authorization
HEALTHCHECK --interval=30s --timeout=5s --start-period=15s --retries=3 \
  CMD ["wget", "-q", "-O", "/dev/null", "http://127.0.0.1:8080/health"]
```

```yaml
# configs/docker.yaml:23-24,26,33
addr: "0.0.0.0:8080"
auth_token: "change-me-http-admin-token-min-20-chars"
addr: "0.0.0.0:9091"
auth_tokens: [ "change-me-admin-token-min-20-chars" ]
```

**影响**：
1. `main.go:473-475` 把 bearer 门包住整个 mux（含 `/health`）→ 出厂镜像的 HEALTHCHECK 恒 401，容器永远 `unhealthy`（用仓库 Dockerfile 构建镜像实测：`docker inspect` → `health=unhealthy failing_streak=3`）。K8s liveness / `depends_on: service_healthy` 全部受影响。
2. 同一份配置把 Server API 绑到 `0.0.0.0:9091` 并使用仓库里公开的占位符 token（命中即超管），而 `Dockerfile:42` `EXPOSE 9091`——一旦发布该端口即等于公开超管。Validate 只检查"非空 / ≥20 字符"，不识别占位符。
3. `configs/cluster-example.yaml` 既无 `server.namespace` 也无 `require_auth`，而 `config.go:814-820` 在 `require_auth` 关闭时强制要求静态 namespace → 照抄"最小集群示例"直接 `invalid config` 退出（实测）。CI 无任何一步加载示例配置。

**建议**：HEALTHCHECK 带 Authorization 头或让 `/health` 豁免 bearer（`/registry/` 写接口不能豁免）；Validate 拒绝 `change-me` 前缀占位符；示例补 `namespace`；示例配置 Validate 门禁已存在（`TestRepositoryConfigsValidateAndPrebind`——复核更正"CI 无任何一步加载示例配置"），缺的只是清单里的 `cluster-example.yaml`，本轮已补。

### P0-6 gRPC 服务端主动断连不终止 stream

**位置**：`pkg/transport/grpc/transport.go:135-157`；`pkg/transport/grpc/handler.go:38-51`；`pkg/transport/grpc/server.go:61-77`

```go
// transport.go:135-157 —— 只写一帧 + close(closeCh)，从不结束 gRPC 流
if writeErr := t.writeError(int32(disconnect.Code), disconnect.Reason); writeErr != nil { err = writeErr }
close(t.closeCh)
```

```go
// handler.go:38-51 —— Recv 阻塞；closeCh 只在 Recv 已经出错之后才被检查
in, err := stream.Recv()
if err != nil {
	select { case <-transport.closeCh: return nil; default: }
	return err
}
```

**影响**：3511/3512/3505 等服务端主动断连时，stream 既不结束也不返回：服务端 handler goroutine 挂到客户端关闭 TCP；客户端收到断连信封后若不主动关流就停在 Recv、永远不进重连分支（WS 靠 close frame 触发 recv 错误，语义完全漂移）。叠加 gRPC 服务端无 keepalive/`MaxConnectionAge`（`server.go:61-77`），泄漏的 stream 只能等 OS TCP keepalive。

**建议**：让 `Transport.Close` 具备终止 handler 的能力（Recv 放入 goroutine + `select { case <-closeCh: return nil }`）；gRPC server 加 `keepalive.ServerParameters` + `EnforcementPolicy` + `MaxConnectionAge`。

### P0-7 Server API Key 全局熔断可被外部维持

**位置**：`internal/serverapi/auth.go:315-323,271-277,173-177`；`internal/proxy/grpc.go:265-267`

```go
// auth.go:315-323 —— 任何 error 都记为 verdictError，不区分 ctx.Err()
resp, err := p.AuthenticateAPIKey(ctx, &proxy.AuthenticateAPIKeyProxyRequest{...})
if err != nil { return authz.APIIdentity{}, 0, verdictError, errProxyUnavailable }
```

```go
// auth.go:271-277 —— 全局计数器（不按 Key），到阈值即开 30s 熔断
func (r *apiAuthResolver) recordProxyErrorLocked() {
	r.consecutiveErrors++
	if r.consecutiveErrors >= breakerThreshold { r.breakerOpenAt = time.Now(); r.consecutiveErrors = 0 }
}
```

**影响**：三条触发路径都会打开这个全局熔断——客户端 RPC deadline 短于验证器延迟、客户端主动取消、后端用 HTTP 401/429/5xx 或 gRPC status 表达"拒绝"（`internal/proxy/grpc.go:265-267` 直接把 err 上抛）。5 次请求即可让 30s 内所有租户的合法 Key 全部被拒；`auth.go:173-177` 让缓存中的 proxy-error 条目继续喂计数，攻击者以 ~5 次/30s 的代价可无限维持该全局中断（仓库外 harness 驱动真实 `PrepareServer` + 拦截器复现）。

**建议**：记录前先判 `ctx.Err() != nil`（客户端侧取消不计熔断）；区分"验证器给出判定"与"验证器不可达"；熔断按凭据或按验证器健康度分区。

### P0-8 HTTP 代理 RPC 路径字段命名与其余 8 个方法不一致

**位置**：`internal/proxy/http.go:26-29,137`（vs `:173,209,241,273,304,335,366,397`）

```go
// http.go:26-29 —— 注释明确 HTTP 后端契约是 snake_case
var proxyJSONMarshal = protojson.MarshalOptions{UseProtoNames: true}
// http.go:137 —— RPC 路径却用默认 camelCase
body, err := protojson.Marshal(protoReq)
// http.go:173 等 8 处 —— 其余方法统一走 marshalProxyJSON
body, err := marshalProxyJSON(protoReq)
```

**影响**：同一后端要同时接受两套字段名。后端若用 `encoding/json` + `json:"user_id"` tag 解析，RPC 路径的 camelCase 输入会**静默得到全空 struct**（无报错）→ 无法按用户身份做鉴权或计费，且后端日志看似成功。响应侧无碍（`protojson.Unmarshal` 兼容两种命名）。

**建议**：`http.go:137` 改为 `marshalProxyJSON(protoReq)`，与同文件其余 8 处统一。

---

## 3. P1 — 高价值（21 条）

| # | 发现 | 位置 | 影响 / 建议 |
|---|---|---|---|
| 1 | 身份与限流器字段裸读的数据竞争 | `internal/session/client.go:1575,1832,1121`（写方 `:523-527,600`） | race detector 复现；resume 期间 ACL 主体偶发取错用户。上一轮 `identitySnapshot()` 修复漏了这三处（survey / presence query / publishLimiter）。改走 `identitySnapshot()` |
| 2 | 认证失败的 connect 把客户端伪造的 session id 转发给后端 | `client.go:345-350,372,384` + `session.go:463,538-546` | 任意能建连的客户端可让后端收到"某 session 已断开"。客户端 id 存独立字段，鉴权成功后才落到 `c.session` |
| 3 | Detach/Attach 不清 `pingDeadline` | `session.go:563-568` vs `takeover.go:87-90` | 本地 resume 后被旧 timer 误杀 3511。窗口窄（新心跳首个 ping 或恢复后任意入站帧会先 disarm），仅 `heartbeat.ping_interval` 开启时存在。在 Detach/Attach 内 Stop 并清空 |
| 4 | presence/gap 扇出无写预算，≤8 串行 | `internal/runtime/node.go:1565-1587`；`internal/session/hub.go:407-408,584-597` | `context.Background()` + 串行 `Send`（等写确认）；内存 broker 在订阅协程内同步调用、Redis broker 与 publication 共用分片 worker → 慢消费者阻塞他人。小扇出串行时一个慢订阅者拖垮同频道其余 7 个。统一写预算 + 串行分支改并行 |
| 5 | 订阅 Saga Add 路径集群步骤无超时且全程持 subLock | `node.go:494-577` vs Remove `:650-656` | 调用方 ctx 来自读循环（WS `r.Context()`，无 deadline）；Redis 故障时持通道锁阻塞数十秒（go-redis 命令超时兜底，非"无限"，且仅集群模式受影响——复核修正）。Add 路径改用 `clusterStepTimeout`，并把外部 I/O 移出锁 |
| 6 | 攒批三连（`server.broadcast`，默认关闭） | `internal/runtime/broadcast_batcher.go:364-374,479-482,93-109`；`hub.go:369-371` | ① reap 与 append 的 TOCTOU 静默丢消息（overlay 测试复现：offset 2 永不投递，无日志无指标）；② immediate 路径（closed / 瞬态 / 掉阈值下）不等在途批次 → 同频道并发扇出乱序（实测峰值并发=2）；③ `min_subscribers` 只数精确订阅者 → 通配大频道永不攒批。判空与置 closed 合并进同一临界区；immediate 统一经 accumulator 排队或加 per-channel 扇出互斥；门槛改用 `len(GetMatchingSubscribers)` |
| 7 | 集群 membership 单次 SCAN 缺席即 onLeave | `internal/runtime/cluster_repair.go:296-342` | Redis 主从切换/驱逐/抖动可让活着的 incarnation 在一次扫描中消失，随即删除其全部会话租约 → 短窗围栏真空 + 管理面命令静默失效（复核修正："在线客户端被批量接管"不成立——resume 被 `lease == nil` 阻断，活节点 ~10s 内 CAS(nil) 重认领）。onLeave 前做一次权威 GET 复核，或连续两次缺席才触发 |
| 8 | 命令终态未签名，两条读路径不校验 HMAC | `pkg/redisbroker/cluster_command_bus.go:807-818,455-460,1014-1024` | 落盘在签名前；去重命中与超时回落直接返回状态键内容，与 `internal/cluster/contracts.go:224-227` 的"Forged results are discarded"矛盾。落盘前签名 + 两条读路径统一 VerifyResult |
| 9 | 重试路径把 `in_progress` 当终态返回 | `cluster_command_bus.go:736-758` | 发送方 5s < handler 10s → 调用方把"仍在执行"读成"失败"而副作用实际生效（复核修正："重试必然与首次执行重叠"缺前提——当前无调用方复用 CommandID，触发需传输层重复投递；超时路径返回 unknown_final_state 而非 in_progress）。等待方遇 `in_progress` 继续等到 deadline |
| 10 | catch-up 无超时、通配订阅节点断连后无 catch-up | `pubsub.go:601-629,585-599` | Redis 慢时实时消费停摆 → go-redis 1024 缓冲溢出即丢；通配订阅断连窗口内的消息既不投递也不 catch-up 也不通知。逐次 XRangeN 加超时 + 有界并发；通配命中频道纳入 catch-up 或至少发 GapNotice |
| 11 | Redis PSUBSCRIBE glob 元字符未转义 | `internal/channel/interest.go:72-80` + `pubsub.go:270-271` | 含 `[`/`?`/`\` 的频道段被 Redis 当元字符 → "订阅成功但永远收不到"，与内存 broker 段语义分叉（复核注：需"元字符频道名 + 通配订阅"组合才触发）。编译模式时转义或返回 `ErrPatternNotRoutable` |
| 12 | 入站路径无 recover + 四个传输无连接数上限 | `pkg/transport/**`；`ws/server.go:66-75` | gRPC/QUIC/KCP 上一处 panic 带走整个进程（WS 由 net/http 兜住）；认证前连接不受 `max_connections_per_user` 约束，可耗尽 fd/goroutine。连接 goroutine 入口加 `defer recover()`；加全局与未认证连接上限 |
| 13 | Go SDK `send on closed channel` panic | `sdks/go/client.go:1031-1038` vs `:2380-2383` | `handleError` 锁内取 `connectErrCh` 引用、锁外发送，`Close()` 并发 close → panic 掉用户进程。不要 close 该 channel，改为置空 + 只读 |
| 14 | `Router.Close()` 无生产调用点 | `internal/proxy/router.go:137`；`internal/runtime/node.go:272`；`cmd/server/main.go:130-156` | 关停不释放后端 gRPC/HTTP 连接（设计文档声称会调）。复核注：进程退出由内核回收连接，无长期泄漏，属 P2 边缘 + 文档失实。在 `Node.Shutdown` 中关闭 proxy router |
| 15 | 宽 glob 路由首个匹配即返回，可遮蔽 `$authenticate`/subscribe/publish | `internal/proxy/router.go:75-86`；`internal/session/client.go:357,910,1175`；`config-example.yaml:184-185` | `channel:"*", method:"*"`（示例配置里的写法）排在前面时，鉴权与每条 subscribe/publish 的 ACL 都被下发到业务后端。命中多条时按更具体者优先，或检测冲突告警 |
| 16 | 代理错误原文（含后端响应体）回显客户端 | `internal/proxy/http.go:63-68`；`internal/session/client.go:1084,924,1191` | 后端栈/SQL/内网信息直达任意已认证客户端，且 4MiB 上限构成放大。客户端侧改脱敏模板，原文仅进服务端日志 |
| 17 | memory broker history map 无上限 | `internal/stream/broker_memory.go:279-296,231-241` | 任何被发布过的频道都建 256 条 ring 且永不回收（`nextOff>0` 即不 reclaim）；频道名由客户端可控 → 默认 broker 下内存无界增长。加总条目上限 + LRU/TTL |
| 18 | 集群键无 TTL / 无前缀隔离 | `pkg/redisbroker/cluster_directory.go:384-396`；`cluster_command_bus.go:674-676,504-511`；`options.go:13-18` | `user:sessions` 集合无 TTL 只增不减（修复器只加不删）→ 内存泄漏 + 每次展开成本随历史会话数增长；inbox stream 按 incarnation 分桶且永不回收（每次重启泄漏一个）；控制面键前缀硬编码，两套部署同 Redis DB + 同 node_id 会互相作废 fencing。member 键差集清理或改 ZSET；Shutdown 时 DEL 自己的 stream；加 `key_prefix` |
| 19 | 非集群模式下 `/health` 不反映 Redis | `internal/runtime/health.go:46-57`；`cmd/server/main.go:85-89` | 探针被 `ClusterEnabled()` 门控；默认 Dokploy 拓扑（`cluster.enabled:false` + redis broker）Redis 掉线时仍返 200。探针条件改为"broker 实现 Ping 就探" |
| 20 | TS SDK 四处语义缺陷 | `sdks/ts/src/client/client.ts:1341-1347,1052-1059,671-684,570-596` | ① `rpcTimeout=0` 时 `rpc()`/`publishWithAck()` 下一 tick 立即超时（同文件 `subscribe()` 正确处理了 0=禁用）；② ping 定时器被覆盖不清理 → 旧定时器误杀健康连接，`pingTimeout=0` 进入无限重连循环；③ `onMessage` 回调抛异常被当作传输错误拆连接（`addMessageHandler` 路径有 try/catch）；④ 服务端拒绝 publish 的错误信封未路由到 `pendingPublish` → 等满 30s 且丢失错误码 |
| 21 | Go SDK 用户回调在接收循环内联执行 | `sdks/go/client.go:597,855-860,2691-2706` | 慢 handler 阻塞 Pong 处理 → 触发自伤式心跳超时 → 主动关 transport → 重连风暴。回调移出接收循环（独立 goroutine + 有界队列） |

---

## 4. P2 — 可批量收口

**性能**：`authz.Decide` 每请求按规则数线性分配（`internal/authz/authorizer.go:404-416`，实测 50 规则 = 112 allocs/次发布，预编译 segments 未被使用）；cstrie `Lookup` 每次 3–5 次堆分配且在 memory broker 每次 publish 触发（`pkg/topics/cstrie.go:321-342`）；`internal/proxy/http.go:92-96` 自建 `http.Transport` 缺连接池与 HTTP/2（`MaxIdleConnsPerHost` 默认 2、`IdleConnTimeout` 0、设了 `TLSClientConfig` 且未 `ForceAttemptHTTP2` → HTTPS 降级 HTTP/1.1）；`internal/proxy/service.go:427` 每请求持写锁 O(N) prune；hub 每次广播约 9 次堆分配（`internal/session/hub.go:389-560`）；`internal/runtime/session_runtime.go:168-179` 的 `index` 副本仍用 `fnv.New64a()` 堆分配（复核修正：哈希等价性未破坏——内联 FNV 与 `hash/fnv` 同算法同常量且有测试钉死；属上轮 P3-6 性能收口未同步，非正确性问题）。

**配置校验**：`proxy[].timeout` 未校验正数（复核修正：gRPC/Service 代理负值即每次调用失败；HTTP 代理相反——`http.Client` 负 Timeout 等效 0，静默失去超时保护）；`broker.redis.*` 时长解析失败静默回退默认值（与 `registry.redis.*` 严格校验不对称；宽松侧证据在 `pkg/redisbroker/options.go:93-118`——复核更正行号）；`server.http.auth_token` 无最小长度门（实测 1 字符 token 可启动）；proxy name 无唯一性校验（同名静默忽略）；registry `service`/`id` 无字符集校验（`%2F` 可改变 Redis 键层级）；`configs/test.yaml:27` 提交了明文 Redis 口令形状的字面量。

**错误分类**：WS `wrapPeerGone` 只认 1000/1001，1006/1011 与 TCP reset 落 3512（`pkg/transport/ws/transport.go:123-131`，测试注释显示是有意设计）；KCP 完全没有 peer-gone 包装（`io.ErrClosedPipe` 落 3512）；3512 无服务端指标（3511 有）；建议 peer-gone 与 slow-consumer 独立计数。

**文档 / 示例漂移**：`docs/developer/02-configuration.md:18` 声称 `AutomaticEnv` 生效（实现刻意关闭，`cmd/server/envconfig.go:15-23`）；`config-example.yaml` 缺 `server.broadcast` 整段（已实现且有帧预算硬约束）；`sdks/go/example/{dynamicsub,protobuf}` 指向 `ws://localhost:8080/ws`（应为 9080，8080 是 admin 面）；`docs/protocol.md` 与 `docs/v2/tasks/pr-ka-a2-history.md` 对 `gap ⇒ truncated` 给出互斥约定；`05-observability.md` 缺 4 个 broadcast 指标。

**测试 / CI**：无覆盖率门禁（仅上传）；`sdks/go`（及 `protocol` 模块）未开 `-race`；TS SDK 在 CI 中只有 jest 单测。（复核剔除三条：示例配置 Validate 门禁已存在 `TestRepositoryConfigsValidateAndPrebind`，清单只漏 `cluster-example.yaml`；"fake broker 固定 epoch"引错文件且 `cluster_offsets_test.go:305` 已有 epoch mismatch 用例；Go SDK 有两进程黑盒 e2e（`e2e_process_test.go`），"与真实服务端无对拍"不成立。）

**其他**：32 位平台 `protocol/streamframe.go:63-79` 的 `int(n)` 可绕过帧长度校验（64 位无此问题，评审员已核证；复核注：绕过后的实际后果是 `make` 负长度 panic → 远程崩溃，而非"读入超大帧"）；WS `AllowedOrigins` 精确匹配大小写敏感（`cmd/server/main.go:370-378`）；（复核剔除"WS `http.Server` 未设 `IdleTimeout`"：`pkg/transport/ws/server.go:70-72` 注释明示 `intentionally not set`，属文档化决策）；`framing.Writer.WriteMany` 注释声称"整批一个 deadline"实为每帧重置（`pkg/transport/framing/framing.go:69-86`）；QUIC `Close` 无 drain 窗口（KCP 有 100ms grace，QUIC 断连信封丢失概率未实测，标待复核）；`RecoverEpochReset` 指标落 `"ok"`、gap reason 在两个指标用两套标签词表；`internal/cluster/sim` 反向依赖 `internal/runtime`（已知架构债）。

---

## 5. 机制层建议（同类问题多处出现，按机制补齐而非逐点修）

1. **Position 有效性单一入口**：epoch 校验下沉为 `Broker.HistoryFrom(ch, pos, limit)` 或 `Position.ValidateEpoch(current)`，客户端恢复与 Server API 共用；`gap ⇒ truncated` 变成代码不变量；SDK 侧补 `OnRecoveryStatus` 且"gap ⇒ 不推进游标"成为硬规则。
2. **投递簿记改为"连续已投递"**（而非取最大值），且**任何丢弃路径必须落指标 + GapHandler**——这一条同时覆盖 P0-2、攒批 reap、集群投影漂移。
3. **传输无关的关闭契约**：`Transport.Close` 必须能终止读循环（等价 WS close frame），四传输对齐；入站 goroutine 统一 `recover`；统一"peer-gone vs slow-consumer"分类与计数。
4. **统一扇出写预算构造器**：publication / presence / gap 走同一个 budget（现在只有 publication 有 `broadcastWriteBudget`）。
5. **Saga 与集群步骤统一 `sagaStepCtx`**，并把外部 I/O 移出通道锁（锁内只做状态判定，I/O 后回填并用版本号防 ABA）。
6. **出厂配置与示例进 CI**：对 `config-example.yaml` + `configs/*.yaml` 跑 `Config.Validate()`，对镜像跑 healthcheck 冒烟；指标词表统一（gap reason / epoch_reset / 丢弃计数 / 3512）。

---

## 6. 建议行动顺序

1. **当天**：P0-4、P0-5（配置与出厂，改动小、收益最大）、P1-1/2/3/13（各 1–5 行）
2. **本迭代**：P0-1（Survey）、P0-3（epoch 契约 + SDK gap 回调）、P0-6（gRPC 关闭语义）、P0-7（熔断分类）、P0-8（一行改动）
3. **下一迭代**：P0-2（Redis 投递语义与簿记）、P1-4/5（扇出预算与 Saga ctx）、P1-6（攒批三连，同一文件一次改完）
4. **随后**：P1-7…21 按模块并行；P2 随迭代批量收口

---

## 7. 复核记录

**主会话逐条打开代码确认（21 条）**：P0-1…P0-8 全部；P1-1/2/3/4/5/6/7/8/10/11/13；跨模块 epoch 链三处（服务端 `offsetFrom` / SDK `handleRecoverComplete` / `recover.go` 状态判定）；Go SDK `send on closed channel`；HTTP 代理命名不一致。

**评审员实证复现、主会话复核代码路径**：攒批 reap 丢消息与 immediate 并发扇出（`go test -overlay` 虚拟注入，峰值并发扇出=2，仓库零写入）；身份裸读 race（race detector 三处 DATA RACE）；出厂镜像 unhealthy（真实 `docker build` + `wget` 401 + `docker inspect`）；集群示例启动失败（真实进程 exit=1）；G5 空主机绑定（`net.Listen("tcp", ":0")` → `[::]:port`）；Server API 熔断（仓库外临时模块驱动真实 `PrepareServer` + 拦截器）；gRPC 关闭语义（依赖源码核证）。

**降级（3 条，含理由）**：
- `pingDeadline` 残留（模块评审判中-高）→ 降为 P1-3：触发窗口窄（新心跳首个 ping 会 `Stop` 旧 timer，或恢复后任意入站帧 disarm），且仅 `heartbeat.ping_interval` 显式开启时存在。
- 命令状态键未签名（判高）→ 降为 P1-8：利用前提是 Redis 写权限，而该权限已允许伪造会话租约等更大破坏；本质是契约与实现不一致的纵深防御缺口。
- membership 单次 SCAN（判高）→ 降为 P1-7：代码注释明确"grace period is one membership SCAN period"，属文档化的设计取舍，缺的是二次确认。

**剔除 / 不采纳**：`Node.Shutdown` 不停 broker（lynx 生命周期先取消 app ctx 再 OnPreStop，属设计）；命令终态 TTL 被续期缩短（微秒级窗口，10s ticker）；`protocol/streamframe.go` 的 `int(n)` 溢出（仅 32 位构建，64 位已核证无绕过路径）；若干"未使用形参 / 死代码"类仅列 P2。

---

## 8. 未覆盖范围

- **Redis 集成路径全部未实机验证**：P0-2、P1-7/8/9/10/11/18 的触发概率与后果为读码推导。
- 未做压测 / 故障注入 / 长稳验证；未跑 32 位构建；未 profile（P2 性能项为静态推断）。
- 未审 `sdks/ts` 浏览器环境（Origin、Blob 解码、`ws` 与原生 WebSocket 差异）与 npm 发布面。
- 未复核 proto 生成产物与 `proto/` 定义的一致性（`mise run generate-protocol` 会写仓库，违反只读约束）。
- QUIC 断连信封丢失概率未实测（标待复核）。
- `internal/cluster/sim` 仿真框架与生产 fencing 的等价性未评估。
- 未审 `_examples/chatroom`、`docker/` runbook 全文、`protocol/registrant`。

---

## 9. 修复记录（2026-12-04：P0 八条全闭环）

同日独立复核逐条实证 8 条 P0（配置实测 + overlay 注入测试 + 真实 Redis 双节点 + 交叉编译镜像容器）后，按报告 §6 建议顺序全部落地。P1-1…21 与 P2 清单维持待修复（其中复核有严重度修正意见的 5 条见 §3 内注）。

| 编号 | 修复内容 | 改动位置 | 回归用例 |
|---|---|---|---|
| P0-8 | RPC 路径改走 `marshalProxyJSON`（snake_case），与其余 8 个方法一致 | `internal/proxy/http.go` | `TestHTTPProxy_RPC_RequestUsesSnakeCase`（map 断言 snake_case 成员存在且 camelCase 不存在） |
| P0-4 | `isLoopbackAddr` 空 host 一律非回环（fail-closed）；`configs/cluster-example.yaml` 补 `server.namespace` 与 admin http `auth_token` | `internal/config/config.go`、`configs/cluster-example.yaml` | `TestValidate_G5EmptyHostIsNotLoopback`（`:9091`+insecure 与 `:8080` 无 token 均被拒；通配+token 仍放行；既有 G5 用例不变） |
| P0-5 | `/health` 精确豁免 bearer（`/metrics`、`/registry/` 仍受门）；Dockerfile EXPOSE 去掉 9091（`-P`/publish-all 不再顺手公开超管端口）；启动对 `change-me` 占位符 token 打 WARN；`cluster-example.yaml` 进 `TestRepositoryConfigsValidateAndPrebind` 清单 | `cmd/server/main.go`、`Dockerfile`、`cmd/server/config_consistency_test.go` | `TestBearerAuthHandler_HealthExempt`（`/health` 无凭证 200、`/health/` 与 `/metrics` 401、带 token 200）；一致性测试新增 cluster-example 子用例（镜像 healthcheck 由复核在修复前实测复现：unhealthy + wget 401，带 token 200） |
| P0-6 | handler 的 `Recv` 移入泵 goroutine + `select closeCh`：服务端主动断连后 handler 返回、RPC 服务端结束（WS close-frame 语义对齐）；客户端 gRPC server 加 keepalive（Time 60s / Timeout 20s）+ EnforcementPolicy + MaxConnectionAge 30m（grace 10s） | `pkg/transport/grpc/handler.go`、`client_server.go` | `TestGRPC_ClientStream_ServerDisconnectEndsStream`（3505 信封后 3s 内 `Recv` 必须返回，会话已出 hub——修复前实测阻塞 3s+） |
| P0-7 | caller 取消/超时不计熔断、不落缓存（in-flight 跟随者仍能看到取消结果）；后端以 gRPC status（PermissionDenied/Unauthenticated/NotFound）或 HTTP 401/403 表达"拒绝" → verdictDeny，其余错误仍 verdictError | `internal/serverapi/auth.go` | `TestVerify_CallerCancellationDoesNotTripBreaker`（5 次取消后合法 key 通过、熔断保持关闭）；`TestVerify_BackendRejectionStatusIsDenyNotError`（5 次 status 拒绝不再开熔断）；`TestVerify_BackendUnavailableStillTripsBreaker`（守住 D27） |
| P0-1 | 广播与本地收集并行（先发命令再本地等待）；发送方无 deadline 时包 2T+2s 预算（`ensureCommandTimeout` 采纳）；广播失败保留已收集的本地结果 + WARN | `internal/runtime/node.go` | `TestNode_Survey_BroadcastFailureKeepsLocalResults`（fake bus）；`TestClusterRedis_SurveyDefaultTimeoutReturnsRemoteResults`（真 Redis 双节点，T=5s 必须拿到真实远端 payload——修复前实测被替换为 UNKNOWN_FINAL_STATE 错误项，总延迟 10s） |
| P0-3 | 非恢复路径陈旧 epoch 游标 → epoch reset（与 resume/Server API 同契约；无 epoch 的旧游标保持 hint 语义）；状态判定满批优先（epoch reset + 满批 → truncated，gap_reason 仍报 EPOCH_RESET）；`RecoveryTotal` 增加 `epoch_reset` 标签（不再落 "ok"）；protocol.md 的 `gap ⇒ truncated` 条款改写为精确语义（truncated 与 gap 正交：满批=可能还有页，部分批 gap=缺失段不可再取）；Go SDK `OnRecoveryComplete` / TS SDK `onRecoveryComplete` 透出 truncated/gap/gap_reason（游标写回语义不变） | `internal/runtime/recover.go`、`docs/protocol.md`、`docs/developer/05-observability.md`、`sdks/go/{client,gap}.go`、`sdks/ts/src/{client/{client,types}.ts,message/converters.ts,index.ts}` | `TestClient_Connect_RecoveryFromStaleEpochCursorRestarts`（陈旧游标 → 从头重放 + gap=EPOCH_RESET）；`TestRecovery_EpochResetFullBatchReportsTruncated`（1000/1200 → truncated=true、指标=truncated）；`TestRecovery_EpochResetPartialBatchGetsOwnLabel`（部分批 → epoch_reset 标签）；`TestSDK_OnRecoveryComplete`（Go）；`test/recovery-complete.test.ts`（TS 三例） |
| P0-2 | XADD+PUBLISH 合并进同一 Lua 脚本（`redis.pcall` 保住 KD-K14：仅 PUBLISH 失败不失败发布）；live 信封带 `sid`（原始 stream ID——Lua 数字装不下 61 位 packed offset），消费端回填 offset；严格低于投递游标的到达计数 `live_reorder_total` + WARN（同 offset 竞态仍不算 reorder）；degraded 清除点迁移：live 路径"健康投递才清"、seq-jump 消息不清、catch-up 成功回放后清 | `pkg/redisbroker/{redis,message,pubsub}.go`、`internal/metrics/metrics.go` | `TestRedisBroker_Publish_ConcurrentLiveDeliveryIsOrdered`（8×12 并发发布：每条恰一次、严格递增、reorder=0——修复前注入 500ms PUBLISH 延迟实测丢 offset 且 live_drop_total 只 +1）；`TestRedisBroker_DeliverOnce_ReorderEvidenceCounted`；`TestRedisBroker_HandleLivePublication_SeqJumpKeepsDegraded`；`TestRedisBroker_Publish_ScriptFailureIsAtomic`（脚本失败无 seq 键无流条目）；`TestRedisBroker_Publish_PubSubFailureKeepsStream` 改写为原子语义 |

**偏离报告建议的决策（有意为之）**：

1. **P0-5(2) 未按建议"Validate 拒绝 change-me 占位符"**：占位符拒绝会让出厂镜像无法启动（docker.yaml 依赖 env 覆盖，Server API 又必须绑非回环供 compose 栈互通）——这会重新制造本条标题"出厂部署路径不可用"。改为三件事：`/health` 豁免让 HEALTHCHECK 真实生效（恒 unhealthy 本身就是不可观测的失败）、EXPOSE 去掉 9091、启动 WARN 让忘记覆盖可见。要真 fail-closed 需要产品级决策（如 secret 注入门），单靠 Validate 无法两全。
2. **P0-3 未把 `gap ⇒ truncated` 做成无条件不变量**：两份文档本就互斥（实现一直跟随任务文档）。收口为：满批必 truncated（含 epoch reset，客户端可从回显 position 续页）；gap + 部分批保持 truncated=false（head-trimmed 的缺失段不可再取，置 truncated 会诱发无意义重取）。protocol.md 已按此改写——**这是契约修订，客户端实现者应重读该节**。
3. **P0-2 未改 hub 的 `DeliveredOffset` 簿记**（报告建议改"连续已投递"）：源头上 PUBLISH 乱序已消除（脚本原子序 == offset 序），hub 的 max 簿记恢复正确，改动收益不再成立；若未来引入外部发布方再议。
4. **P0-6 keepalive 参数取保守值**：MaxConnectionAge 30m 会让长连接每 30 分钟重连一次（resume 语义覆盖）；不想要可把 `clientMaxConnectionAge` 置 0。

**验证**：`go build ./...`、`go vet ./...` 全绿；根模块 24 包 `MESSAGELOOP_TEST_REDIS_REQUIRED=1` 全绿（含全部新回归用例）；`go test -race` 覆盖 `pkg/redisbroker`、`internal/runtime`、`internal/serverapi`、`internal/proxy`、`internal/config`、`pkg/transport/grpc`；Go SDK 模块 build/vet/test 带 Redis 全绿；TS SDK 9 suites / 102 tests 全绿（新增 1 suite / 3 tests）+ `npm run build` 通过；`TestRepositoryConfigsValidateAndPrebind` 覆盖全部 6 份在库配置。

### 9.1 第二轮修复记录（同日）：P1 21 条全闭环

按报告 §6 的"当天/本迭代"顺序当日完成。两条**有意延后**（理由附后）：P1-12 的认证前连接数上限、P1-18(c) 控制面 `key_prefix` 配置项。

| # | 修复内容 | 改动位置 | 回归用例 |
|---|---|---|---|
| P1-1 | survey/presence ACL 身份改走 `identitySnapshot()`；publishLimiter 指针改 `c.mu.RLock` 内读（`Allow()` 仍在锁外，rate.Limiter 并发安全） | `internal/session/client.go` | `TestSession_IdentityRaceFreeOnSurveyPresenceAndLimiter`（并发 resume 改写身份/namespace/limiter + 三类 handler 齐轰，`-race` 绿） |
| P1-2 | 客户端伪造 session id 不再预认证写入 `c.session`：本地接管/远程恢复路径本就显式携带 `connect.SessionId`，鉴权通过的"带 id 全新会话"在恢复尝试失败后统一adopt——所有早失败路径（无 token/代理失败/跨用户接管拒绝）Close 时回传的是服务端生成 id | `internal/session/client.go`（handleConnect 重构） | `TestSession_AuthFailureNeverForwardsClientSessionID`、`TestSession_TakeoverDenialNeverForwardsVictimSessionID`（记录型 disconnect 代理断言 OnDisconnected 不含伪造 id；受害会话不被逐出） |
| P1-3 | `stopHeartbeatLocked` 顺带 disarm `pingDeadline`——Attach/Detach/Fence/Close/takeover 全部经它，语义即"心跳完全静止"；takeover.go 的手工 disarm 冗余删除 | `internal/session/session.go`、`takeover.go` | `TestSession_TakeoverDisarmsStalePingDeadline`（arm→Detach→Attach，旧 deadline 窗口过后新连接存活、零次关闭） |
| P1-4 | presence/gap 扇出统一 `presenceGapWriteBudget`（10s，与 publication 预算同值）；≤8 串行分支删除、恒并行（`broadcastParallelLimit` 封顶） | `internal/runtime/node.go`（`fanOutToRecipients`/`sendGapNotice`） | 既有 presence/gap 用例全绿；串行拖垮场景由预算+并行结构性消除 |
| P1-6 | ① idle-reap"判空+置 closed"合并进同一临界区（`closeLocked`），竞态 append 落入必死缓冲的窗口关闭；② 新增 per-channel `fanoutMu`：flush 的广播与 `immediateDrained`（等待在途批排空→锁内补排→立即发送）互斥，掉阈值/transient/oversize 全部走它；③ 门槛改 `Hub.NumMatchingSubscribers`（精确+通配去重） | `internal/runtime/broadcast_batcher.go`、`internal/session/hub.go` | 既有 batcher 十用例 + `-race` 绿；①②③结构上分别关闭丢消息/乱序/永不攒批三条链 |
| P1-7 | membership 缺席先做权威 `GetNodeLease` 复核：GET 出错保活一拍（误删代价远大于迟删），命中过期记录才 onLeave | `internal/runtime/cluster_repair.go`（`confirmDeparture`） | 既有 membership/repair 用例全绿；单 SCAN 抖动不再直接触发批量删租约 |
| P1-8 | 终态签名落盘：`storeCommandResult` 先 `SignResult` 再 SET；新增 `hmac.VerifyResultStored`（验 MAC、不验 ±30s wire skew——状态键新鲜度由 10min TTL 管）；`loadCommandResult` 对非 pending 记录统一验签，伪造结果按"不存在"处理（调用方 re-claim/落到 unknown_final_state），Pending 的 SetNX 声明记录不验 | `internal/cluster/hmac/hmac.go`、`pkg/redisbroker/cluster_command_bus.go` | `TestClusterCommandBus_StateKeyResultsAreVerified`（伪造 state 键 → load 返回 nil → 超时回落 unknown_final_state） |
| P1-9 | `waitForReply` 遇非终态（pending/in_progress）继续等到 deadline；`ClusterCommandStatus.IsTerminal()` 成为唯一终态判据 | `pkg/redisbroker/cluster_command_bus.go`、`internal/cluster/contracts.go` | 既有命令总线用例全绿；误报失败链由终态过滤结构性关闭 |
| P1-10 | catch-up 改按 `lastOffsets` 驱动（通配命中频道一并补读——簿记本就存在，旧代码只遍历精确订阅集）；单次 XRangeN 带 `catchUpCallTimeout`（10s，高于 go-redis 3s socket 超时）；回放失败不再静默跳过——计数 + `notifyGap(REPLAY_TRUNCATED)` | `pkg/redisbroker/pubsub.go` | 既有 CatchUp 七用例 ×3 全绿（含 legacy baseline 不误报） |
| P1-11 | 编译 Redis glob 时对字面前缀转义 `[ ] * ? \`（内存 broker 段语义与 PSubscribe 对齐；本地匹配仍走 `topics.Match` 不受影响） | `internal/channel/interest.go`（`escapeRedisGlob`） | 既有 CompileInterest/兴趣用例全绿 |
| P1-12 | 三传输入口补 `defer recover()`：gRPC `MessageLoop`（恢复后 Internal status + 关 transport）、QUIC/KCP `handleConn`（恢复后关连接；WS 由 net/http 兜底不变）。**延后**：全局/认证前连接上限——需要新增配置面（`limits.max_connections` 语义、四传输 accept 循环接线），属产品口径决定 | `pkg/transport/{grpc,quic,kcp}` | 既有传输用例全绿 |
| P1-13 | SDK `handleError` 的 `connectErrCh` 发送移入 `c.mu` 临界区（容量 1 + select/default 持锁不阻塞；nil 防护覆盖 Close 后置空） | `sdks/go/client.go` | `TestCloseRacesConnErrorNotify`（50 轮 Close×500 次连接错误并发，`-race` 绿——修复前必 panic） |
| P1-14 | `Node.Shutdown` 关闭 proxy router（设计文档承诺的 `Router.Close` 链路）；`Router.Close` 按 proxy 指针去重（一个 proxy 多条路由只关一次） | `internal/runtime/node.go`、`internal/proxy/router.go` | 既有 Shutdown/Router 用例全绿 |
| P1-15 | `Router.Match` 改"最具体者优先"（pattern 通配符计数，平序保持注册顺序）；旧 first-match 让示例配置的 `*,*` 遮蔽 `$authenticate` 与全部 subscribe/publish ACL | `internal/proxy/router.go`（`patternSpecificity`） | `TestRouter_MatchSpecificityBeatsBroadPattern`（改写原"钉住遮蔽行为"的测试为钉住新契约） |
| P1-16 | 三处代理失败回显改固定模板（subscribe ACL/RPC/publish ACL），原文（含后端响应体，上限 4MiB）只进服务端日志；后端有意构造的 `resp.Error` 结构化错误保持透传 | `internal/session/client.go` | 既有 session 用例全绿；脱敏在模板处结构性生效 |
| P1-17 | memory broker 频道总量上限（`defaultMemoryHistoryChannels = 4096`）+ LRU 驱逐（只逐无本地订阅者频道；`touched` 每次 publish 刷新）；被逐频道后续 History 报诚实 gap，绝不给已订阅客户端静默重排 offset | `internal/stream/broker_memory.go` | 既有 stream 用例全绿 |
| P1-18 | (a) `ListUserSessions` 读时差集清理：MGET 成员键、SREM 已过期成员——集合收敛到活会话；(b) 命令总线 `Shutdown` 删除本 incarnation 的 inbox stream + 消费组（每次重启泄漏一个流的问题消除；删自身流安全）。**延后**：`key_prefix` 配置项——同 DB + 同 node_id 才会互踩，需要配置 schema 与部署文档配套 | `pkg/redisbroker/{cluster_directory,cluster_command_bus}.go` | 既有 directory/命令总线用例全绿 |
| P1-19 | `/health` 探针去掉 `ClusterEnabled()` 门控——探针在 broker 可 Ping 时即接线（main.go），非集群 + Redis 拓扑的 Redis 掉线现在返回 503 | `internal/runtime/health.go`、`cmd/server/main.go`（注释） | 既有 health 用例全绿 |
| P1-20 | ① `rpc()`/`publishWithAck()` 的 `timeout<=0` 视为禁用（与 subscribe 同契约；timer 可空 + 全部 `clearTimeout` 判空）；② pong 死线布防前先清旧 timer，`pingTimeout<=0` 不布防（对齐 Go SDK `arm()`）；③ legacy `onMessage` 回调异常与多播路径一致地 contained，不再拆连接；④ 服务端拒绝信封按请求 id 路由进 `pendingPublish`（RATE_LIMITED 等 30s 挂起 → 快速失败带真实错误码） | `sdks/ts/src/client/{client.ts,message/converters.ts,types.ts}`、`src/index.ts` | `test/p1-20.test.ts` 六例（全绿） |
| P1-21 | 用户 `OnMessage` 移出接收循环：有序无界交接队列 + 专职 dispatcher goroutine（启动于 `handleConnected`/首次入队，`Close` 置停止位不等待——慢 handler 不得拖住 Close）；Pong 处理不再排在慢 handler 之后，自伤式心跳超时链消除；游标回写仍在接收循环（先于 handler 执行，语义不变） | `sdks/go/client.go` | 既有 SDK 全量 `-race` 绿（RecoverySinglePath 等直接驱动用例覆盖队列路径） |

**验证（第二轮）**：`go build`/`go vet` 全绿；根模块 24 包带真 Redis 全绿；`-race` 覆盖 session/proxy/runtime/redisbroker/四传输/stream；Go SDK 带 Redis + `-race` 全绿；TS 10 suites / 108 tests + build 全绿。

**两处有意偏离报告建议**：P1-12 的连接数上限与 P1-18(c) 的 `key_prefix` 均需新增配置面/部署文档口径，超出 bug 修复边界，延后到配置专项（届时与 P0-5(2) 的占位符策略一并定）。
