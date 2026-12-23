# MessageLoop Phase A Final Code Review

## Review Basis

- **Target commit:** `cbfb4e635a47d62506a3e7b182fb92adea9041ac`
- **Reviewed tree:** detached worktree checked out at the target commit.
- **Scope:** final independent review of ownership epoch durability, publish fencing, transport lifecycle, Redis Lua failure compensation, and the Redis Cluster boundary.
- **Non-goals:** production-code changes, architecture refactoring, new features, evaluation of descendant commits.
- **Redis used for targeted tests:** `127.0.0.1:6379`.

All source locations below refer to the target commit. The review did not modify production code.

### Evidence Labels

| Label | Meaning |
| --- | --- |
| `CONFIRMED` | Both source and tests establish the guarantee. |
| `CONDITIONAL` | The guarantee holds only under stated deployment or operational assumptions. |
| `NOT VERIFIED` | Source suggests a boundary or risk, but current tests are insufficient to establish it. |
| `NOT APPLICABLE` | The current product boundary does not require support for that behavior. |

### Verification Performed

At the target commit:

```powershell
$env:GOWORK='off'
go test ./...
```

All packages passed.

With Redis required and available:

```powershell
$env:GOWORK='off'
$env:MESSAGELOOP_TEST_REDIS_REQUIRED='1'
go test -count=1 ./pkg/redisbroker -run 'TestRedisFencedPublish_ValidatesLeaseAtomically|TestRedisPublishScript_XADDErrorRollsBackSeqIncrement|TestRedisPublishScript_PUBLISHErrorStillCommitsHistory|TestRedisBroker_Publish_ConcurrentLiveDeliveryIsOrdered'
go test -count=1 ./internal/runtime -run 'TestTakeoverRollbackEpochMonotonic|TestDelayedTakeoverCommandAfterRollback|TestLeaseExpirationReclaimEpochMonotonic|TestLeaseDeleteRecreateEpochMonotonic|TestTakeoverRace_OldSessionPublish$|TestTakeoverRace_OldSessionPublishTransient$'
```

Both targeted commands passed. Notable full-test package durations included `internal/runtime` 242.470s, `pkg/redisbroker` 68.073s, `pkg/transport/grpc` 6.047s, `pkg/transport/kcp` 8.481s, `pkg/transport/quic` 8.019s, and `pkg/transport/ws` 7.504s.

## Executive Result

No `P0` finding was identified.

| ID | Area | Priority | Status | Result |
| --- | --- | ---: | --- | --- |
| PA-01 | Session/node epoch durability after Redis data loss | P1 | `CONDITIONAL` | Normal operation is monotonic, but persistence loss can reuse epochs. |
| PA-02 | Same-owner delayed delete | P1 | `NOT VERIFIED` | Delete compares node/incarnation but not lease version. |
| PA-03 | Redis response loss after a committed script | P1 | `NOT VERIFIED` | Caller can receive a generic error while history/live side effects committed. |
| PA-04 | gRPC worker after a real blocked `SendMsg` | P1 | `NOT VERIFIED` | Fake test releases the stream manually before checking `workerDone`. |
| PA-05 | Presence and occupancy fencing | P2 | `NOT VERIFIED` | Session-derived presence/occupancy side effects do not use `PublishFence`. |
| PA-06 | Lua compensation failure | P2 | `NOT VERIFIED` | Compensation `SET`/`DEL` failure is not tested. |
| PA-07 | Accidental Redis Cluster deployment | P2 | `CONDITIONAL` | Sensitive multi-key scripts fail before execution on `CROSSSLOT`, but there is no typed sentinel or cluster-misconfiguration test. |

Confirmed positive results:

| ID | Area | Priority | Status | Result |
| --- | --- | ---: | --- | --- |
| PA-C1 | Epoch monotonicity while Redis data is retained | — | `CONFIRMED` | Lease TTL and epoch counters are separate; normal transitions never reuse an epoch. |
| PA-C2 | Persistent publish fencing | — | `CONFIRMED` | Lease validation, sequence allocation, `XADD`, TTLs, and live `PUBLISH` run in one Redis script. |
| PA-C3 | Transient publish fencing | — | `CONFIRMED` | Lease validation and live `PUBLISH` run in one Redis script. |
| PA-C4 | WS, QUIC, and KCP write/close behavior | — | `CONFIRMED` | Late writes are rejected, in-flight writes have bounded/observable semantics, and Close does not take the writer lock. |
| PA-C5 | `DeliveredOffset` advancement | — | `CONFIRMED` | It advances only after a transport `Write` returns success and never regresses. |
| PA-C6 | Script execution atomicity and documented compensation | — | `CONFIRMED` | Redis serializes scripts; successful XADD failure compensation and best-effort `PUBLISH` behavior are tested. |
| PA-C7 | Redis Cluster support requirement | — | `NOT APPLICABLE` | The target commit targets standalone Redis; Redis Cluster support is a later, out-of-scope commit. |

## 1. Ownership Epoch Durability

### Source Locations

- Node epoch allocation: `pkg/redisbroker/cluster_directory.go:45`, `pkg/redisbroker/cluster_directory.go:56`
- Session epoch allocation: `pkg/redisbroker/cluster_directory.go:67`, `pkg/redisbroker/cluster_directory.go:71`
- Session epoch key and no-TTL separation: `pkg/redisbroker/cluster_directory.go:90`, `pkg/redisbroker/cluster_directory.go:94`
- Lease-only CAS: `pkg/redisbroker/cluster_directory.go:138`, `pkg/redisbroker/cluster_directory.go:183`
- Lease/snapshot/epoch CAS: `pkg/redisbroker/cluster_directory.go:230`, `pkg/redisbroker/cluster_directory.go:255`
- Node startup incarnation allocation: `cmd/server/main.go:220`, `cmd/server/main.go:226`
- Cluster incarnation use: `internal/runtime/cluster.go:41`, `internal/runtime/cluster.go:103`
- Session sync and adoption: `internal/runtime/cluster_state.go:200`, `internal/runtime/cluster_state.go:235`
- Same-owner delete: `internal/runtime/cluster_state.go:278`, `pkg/redisbroker/cluster_directory.go:415`
- Delayed command checks: `internal/runtime/phase_a_ownership_test.go:192`
- Transition tests: `internal/runtime/phase_a_ownership_test.go:86`, `:293`, `:327`, `:364`

### Actual Call Chains

Node incarnation:

1. Server startup builds cluster options with an empty incarnation ID.
2. `cmd/server/main.go` calls `NextNodeEpoch`.
3. Redis executes `INCR ml2:cluster:node_epoch:{nodeID}`.
4. The decimal epoch becomes the new `IncarnationID`.
5. `runtime.NewCluster` and all node leases, command targets, and session leases use that incarnation.

Session ownership:

1. Client connect/resume calls `Node.SyncClusterSessionState` / `syncClusterSessionState`.
2. The node reads the current lease and constructs the desired lease and snapshot.
3. Redis CAS validates the expected session, node, incarnation, and lease version.
4. The same Lua script allocates the next persistent session epoch when ownership changes.
5. The script writes the lease (and snapshot in the state CAS) with a TTL.
6. The node adopts the returned `LeaseVersion` on the client identity.

Rollback and delayed command:

1. A failed takeover can roll the lease back to the original owner.
2. The CAS allocates a newer epoch even for rollback.
3. The old owner is reactivated with the newer version.
4. A delayed takeover or ordinary command carrying the old lease version is rejected with `LEASE_VERSION_MISMATCH`.

### Confirmed Guarantees

- **Normal monotonicity — `CONFIRMED`**
  - Session lease TTL is applied only to the lease key.
  - The session epoch counter has no TTL and is outside lease/snapshot scan prefixes.
  - Lease expiry, deletion, recreation, rollback, and repeated transitions allocate a larger epoch.
  - Same-fence refresh intentionally preserves the version.
  - Tests cover rollback, expiry, deletion/recreation, and repeated transitions.
- **Node incarnation monotonicity with retained Redis data — `CONFIRMED`**
  - Node restart with the same `nodeID` executes `INCR` and receives a larger process generation.
  - The counter is independent of node lease TTL.
- **Delayed command rejection — `CONFIRMED`**
  - Delayed takeover and ordinary commands carrying stale versions do not fence or mutate the reactivated owner.

### Preconditions

- Redis retains the `session_epoch` and `node_epoch` counter keys.
- The deployment does not restore an older Redis dataset, roll back AOF/RDB state, flush the database, manually delete counters, or lose unreplicated writes.
- The operator does not reuse an explicit incarnation identifier after data loss.
- The target Redis instance is the supported standalone Redis deployment.

### Failure Paths

- **PA-01, P1, `CONDITIONAL`: Epoch durability is delegated to Redis durability.**
  - A Redis process restart with intact data preserves the counters and is safe.
  - An RDB-only restart after writes that were not persisted can roll counters back.
  - AOF rollback, `FLUSHDB`, key deletion, an older backup restore, or an unreplicated primary failover can make the counter reuse an earlier value.
  - If both the session epoch and lease are lost, a new lease can use an old value. A stale in-flight fence from the old epoch normally fails because the lease key is absent, but fencing identity is no longer historically unique.
  - If the node epoch counter alone is lost, restart with the same node ID can regenerate the same incarnation string. Session lease versions may still distinguish owners, but node identity and repair logic can see two logical generations as the same incarnation.
  - If the counter is rolled back while the current lease remains, a new-owner CAS raises the counter to at least current lease version plus one; that specific path is self-healing, but it does not restore global no-reuse once prior epochs have already been observed.

### Test Coverage

Covered:

- `TestTakeoverRollbackEpochMonotonic`
- `TestTakeoverUnknownFinalStateDoesNotRollback`
- `TestDelayedTakeoverCommandAfterRollback`
- `TestDelayedOrdinaryCommandRejectedByDirectoryEpoch`
- `TestLeaseExpirationReclaimEpochMonotonic`
- `TestLeaseDeleteRecreateEpochMonotonic`
- `TestLeaseEpochRepeatedTransitionsMonotonic`
- `TestRedisBroker_Epoch_PersistedAcrossRestart`

Not covered:

- Redis restart with persistence disabled.
- RDB/AOF rollback or restore from an older snapshot.
- Primary failover with unreplicated writes.
- `FLUSHDB`, counter deletion, or manual rollback.
- Reuse of an explicit incarnation ID after data loss.

### Unresolved Risk

The source and tests prove monotonicity while Redis state is retained. They do not prove the stronger lifetime requirement “never reuse after Redis data recovery.” That guarantee is conditional on Redis persistence, replication, and operator discipline.

### Additional Finding

**PA-02, P1, `NOT VERIFIED`: delayed same-owner delete does not compare lease version.**

`DeleteSessionLeaseIfOwner` atomically compares only `node_id` and `incarnation_id` (`pkg/redisbroker/cluster_directory.go:415`). The call from `Node.DeleteClusterSessionState` (`internal/runtime/cluster_state.go:278`) does not pass a lease version. Therefore a delayed close/delete issued by an old same-node/same-incarnation owner could delete a newer lease that currently names the same node/incarnation.

The end-to-end stale-close sequence is not established by current tests, so this is not marked `CONFIRMED`. Existing tests cover:

- Delete when another owner has taken the lease.
- CAS delete surviving a takeover between read and delete.
- Missing lease.

They do not cover a delayed old close versus a same-node, newer-version lease.

## 2. Publish Atomic Fencing

### Source Locations

- Client persistent publish: `internal/session/client.go:1145`, `internal/session/client.go:1290`
- Client transient publish: `internal/session/client.go:1265`, `internal/session/client.go:1272`
- Runtime session fence: `internal/runtime/session_runtime.go:63`, `internal/runtime/session_runtime.go:67`
- Node fence construction: `internal/runtime/node.go:721`, `internal/runtime/node.go:736`
- Fenced dispatch: `internal/runtime/node.go:748`
- Transient dispatch: `internal/runtime/node.go:795`
- Persistent broker API and script: `pkg/redisbroker/redis.go:379`, `pkg/redisbroker/redis.go:468`, `pkg/redisbroker/redis.go:477`
- Transient broker API and script: `pkg/redisbroker/redis.go:440`, `pkg/redisbroker/redis.go:605`, `pkg/redisbroker/redis.go:614`
- Atomic behavior tests: `pkg/redisbroker/fenced_publish_test.go:18`, `:124`
- Client takeover races: `internal/runtime/session_takeover_concurrency_test.go:430`, `:451`
- Unfenced system path: `internal/runtime/node.go:704`, `internal/runtime/node.go:791`
- Presence/occupancy paths: `internal/runtime/node.go:1425`, `:1451`, `:1477`

### Actual Call Chains

Persistent client publish:

1. `Session.handlePublish` authenticates, rate-limits, validates namespace and channel, and applies ACL/proxy policy.
2. It snapshots the session ID and operation lease version.
3. `nodeRuntime.PublishForSession` calls `Node.publishForSession`.
4. `Node.publishFence` builds a four-part fence: session ID, node ID, incarnation ID, lease version.
5. `Node.publishWithFence` dispatches to `redisBroker.PublishFenced`.
6. Redis executes one Lua script over the lease, sequence, and stream keys.
7. Only after a successful script result does the client receive a `PublishAck`.

Persistent Redis script order:

```text
EVAL/EVALSHA fencedPublishScript
  1. GET session lease
  2. decode lease
  3. compare session_id, node_id, incarnation_id, lease_version
  4. return ML_SESSION_FENCED on mismatch/missing lease
  5. TYPE seq key
  6. TYPE stream key
  7. read previous seq if present
  8. INCR seq
  9. XADD history stream
 10. on XADD error: SET previous seq with KEEPTTL, or DEL new seq key
 11. PEXPIRE seq key
 12. PEXPIRE stream key
 13. PUBLISH live envelope
 14. return {seq, streamID}
```

Transient client publish:

1. `Session.handlePublish` follows the same authorization and fence snapshot path.
2. `nodeRuntime.PublishTransientForSession` calls `Node.publishTransientForSession`.
3. `Node.publishTransientWithFence` dispatches to `redisBroker.PublishTransientFenced`.
4. Redis executes one single-key Lua script.

Transient Redis script order:

```text
EVAL/EVALSHA fencedTransientPublishScript
  1. GET session lease
  2. decode lease
  3. compare session_id, node_id, incarnation_id, lease_version
  4. return ML_SESSION_FENCED on mismatch/missing lease
  5. PUBLISH live envelope
  6. return receiver count
```

### Confirmed Guarantees

- **Persistent publish — `CONFIRMED`**
  - Lease validation and all publish side effects execute in one Redis Lua script.
  - Redis script execution is serialized against other commands on the target server.
  - A stale or missing lease returns before `INCR`, `XADD`, TTL, or `PUBLISH`.
  - Tests prove stale epoch and wrong-owner attempts do not add history, consume sequence, or publish live data.
  - Old-session takeover race tests prove delayed persistent and transient publishes fail closed.
- **Transient publish — `CONFIRMED`**
  - Lease validation and `PUBLISH` are in the same script.
  - A stale fence produces no live side effect.
- **Fence construction — `CONFIRMED`**
  - All four fence fields are mandatory in the broker.
  - Cluster-enabled Redis client publishing uses the fenced API.

### Preconditions

- `cluster.enabled` is true and the cluster backend is Redis.
- The broker is the production Redis broker, not the memory broker.
- The operation carries a complete non-zero fence.
- Redis remains the supported standalone deployment.

### Failure Paths And Bypasses

- **Redis unavailable:** both fenced APIs return an error before any client-visible success; tests cover this fail-closed path.
- **Broker does not implement `FencedBroker`:** the node returns `ErrFencedPublishUnsupported` rather than falling back to an unfenced publish.
- **Incomplete fence:** the broker returns `ErrSessionFenced`.
- **System/server-side publishes:** `Node.Publish` and `Node.PublishTransient` intentionally pass `nil` fence. These are operator/system paths, not client-session ownership paths. This is acceptable only if the product boundary explicitly distinguishes system authority from session authority.
- **PA-05, P2, `NOT VERIFIED`: presence and occupancy side effects are not fenced.**
  - `presenceJoin`, `presenceLeave`, legacy presence publication, and occupancy publication do not use `PublishFence`.
  - A stale session shell could therefore emit join/leave/occupancy state without the directory lease check used by user publications.
  - The presence store and live bus are not history publications, and the design may intentionally classify them as system occupancy events. No test proves stale-shell fencing for these side effects, so the stronger “all session-derived writes are fenced” requirement is not established.

### Test Coverage

Covered:

- `TestRedisFencedPublish_ValidatesLeaseAtomically`
- `TestRedisFencedPublish_FailClosedWhenRedisUnavailable`
- `TestTakeoverRace_OldSessionPublish`
- `TestTakeoverRace_OldSessionPublishTransient`
- `TestRedisBroker_Publish_ConcurrentLiveDeliveryIsOrdered`

Not covered:

- A stale session shell invoking presence join/leave or occupancy publication after takeover.
- Every direct caller of `Node.Publish` under a formal authority matrix.

## 3. Transport Lifecycle

### Source Locations

- Broadcast fan-out: `internal/session/hub.go:565`
- Transport write result: `internal/session/session.go:642`, `internal/session/session.go:662`
- Synchronous send result: `internal/session/session.go:737`
- Fence/close: `internal/session/session.go:377`, `internal/session/session.go:421`
- Offset recording: `internal/session/hub.go:684`
- WebSocket: `pkg/transport/ws/transport.go:47`, `:90`
- gRPC: `pkg/transport/grpc/transport.go:53`, `:151`, `:207`
- gRPC handler: `pkg/transport/grpc/handler.go:45`, `:86`
- QUIC: `pkg/transport/quic/transport.go:51`, `:68`
- KCP: `pkg/transport/kcp/transport.go:49`, `:66`
- Shared QUIC/KCP framing writer: `pkg/transport/framing/framing.go:63`, `:107`, `:121`
- WebSocket tests: `pkg/transport/ws/transport_test.go:333`
- gRPC tests: `pkg/transport/grpc/transport_test.go:135`, `:216`, `:239`, `:362`, `:412`
- QUIC tests: `pkg/transport/quic/transport_test.go:50`
- KCP tests: `pkg/transport/kcp/transport_test.go:73`
- Offset tests: `internal/runtime/cluster_offsets_test.go:22`, `:61`, `:85`

### Actual Call Chains

Write:

1. `Hub.BroadcastPublication` marshals one shared frame per wire encoding.
2. Each `sendOne` calls `Session.sendFrame`.
3. `enqueueBytes` queues the frame and waits for the single writer goroutine.
4. `writerLoop` calls `Session.writeFrame`.
5. `writeFrame` calls the production transport `Write`.
6. Only a nil transport error sets `delivered[i]`.
7. `recordDeliveredOffsets` updates exact-channel subscriptions only for successful sends.

Close/fence:

1. `FenceForTakeover` detaches and closes the current attachment.
2. It cancels the send queue and heartbeat operations.
3. Transport Close marks the transport closed and interrupts in-flight writes.
4. Late `Write` calls return the transport-specific `ErrTransportClosed`.
5. The hub does not mark the failed frame as delivered.

### Confirmed Guarantees

- **WebSocket — `CONFIRMED`**
  - `WriteMany` serializes writes with a mutex and checks the closed flag before and after each frame.
  - `Close` uses an atomic flag, does not take `writeMu`, interrupts the current socket deadline, sends a bounded close control frame, and always closes the connection.
  - Late writes return `ErrTransportClosed`; an in-flight write unblocks and maps to the closed sentinel.
- **QUIC — `CONFIRMED`**
  - `framing.Writer` serializes writes, checks closed before and during a batch, and uses write deadlines.
  - Close marks closed, interrupts writes, sends a bounded disconnect frame, then closes the QUIC connection.
  - A concurrent large write is rejected after close.
- **KCP — `CONFIRMED`**
  - KCP uses the same `framing.Writer` and TLS stream close discipline.
  - Close marks closed, interrupts an in-flight write, sends the bounded disconnect frame, and closes the connection.
  - Tests cover an in-flight blocked write and late-write rejection.
- **gRPC normal write/close contract — `CONFIRMED`**
  - `WriteMany` checks the closed flag before enqueueing each frame.
  - It copies the frame and waits for an error from the single worker that owns `SendMsg`.
  - Close marks the flag, queues a disconnect frame with a one-second budget, and signals `closeCh`.
  - Leftover queued writes fail with `ErrTransportClosed`.
  - Tests prove no concurrent `SendMsg`, no indefinite Close on a full queue, late-write rejection, and disconnect-code propagation.
- **DeliveredOffset — `CONFIRMED`**
  - Offset advances only after a successful transport write.
  - Closed transports return `ErrTransportClosed`, so fenced or failed writes do not advance offset.
  - Transient offset zero never updates the record.
  - Wildcard delivery does not update exact-channel offsets.
  - The update uses a max guard and cannot regress.

### Preconditions

- The write timeout is configured or the shared default timeout applies.
- The underlying transport supports write deadlines for QUIC/KCP/WS interruption.
- gRPC worker shutdown relies on RPC teardown eventually unblocking a real `SendMsg`.

### Failure Paths

- A context cancellation can cause `enqueueBytes` to return before the writer finishes. The hub records delivery as false, so offset is not advanced even if the transport later completes.
- A failed or closed transport write returns an error and does not advance offset.
- **PA-04, P1, `NOT VERIFIED`: real blocked gRPC `SendMsg` worker exit.**
  - `TestTransport_CloseUnblocksWriteManyWhileSendMsgBlocked` proves Close and `WriteMany` unblock, but its fake stream is manually released before the test waits on `workerDone`.
  - No test uses a real gRPC stream where `SendMsg` remains blocked until handler return/RPC teardown.
  - If a real `SendMsg` does not unblock after the handler returns and the RPC context is torn down, the worker goroutine and its channel handoff can leak.
  - This is a test-coverage gap, not a confirmed production leak.

### Test Coverage

Covered:

- `TestTransport_CloseInterruptsInFlightWrite` (WS)
- `TestTransport_CloseRejectsConcurrentLargeWrite` (QUIC)
- `TestTransport_CloseInterruptsInFlightWrite` (KCP)
- `TestTransport_ConcurrentWriteManyAndClose`
- `TestTransport_WriteManyTimesOutWhenWorkerBlocked`
- `TestTransport_CloseUnblocksWriteManyWhileSendMsgBlocked`
- `TestTransport_CloseWithFullQueueReturnsPromptly`
- `TestTransport_CloseCarriesDisconnectCode`
- `TestHub_Broadcast_RecordsDeliveredOffset`
- `TestHub_Broadcast_WildcardDeliveryDoesNotRecordOffset`

Not covered:

- A real gRPC `SendMsg` blocked beyond Close, followed by RPC teardown, with `workerDone` awaited without manually releasing the fake.
- A real WebSocket/gRPC/QUIC/KCP transport under a full lifecycle race at the same time as lease fencing.

## 4. Redis Lua Compensation

### Source Locations

- Script and compensation comments: `pkg/redisbroker/redis.go:328`
- Persistent script: `pkg/redisbroker/redis.go:379`
- Fenced persistent script: `pkg/redisbroker/redis.go:414`
- Result parsing and external retained marker: `pkg/redisbroker/redis.go:540`, `pkg/redisbroker/redis.go:566`
- Failure tests: `pkg/redisbroker/publish_script_failure_test.go:44`, `:112`, `:133`, `:158`, `:177`
- Publish result unknown wrapper: `internal/session/client.go:1285`, `:1302`

### Actual Execution Order

See the persistent publish order in section 2. Redis executes the script atomically with respect to other commands, but Lua runtime errors do not automatically roll back commands already executed.

The script therefore:

1. Performs `TYPE` checks before `INCR` for common deterministic failures.
2. Captures the previous sequence value.
3. Executes `INCR`.
4. Executes `XADD` with `redis.pcall`.
5. If `XADD` returns an error, attempts `SET ... KEEPTTL` or `DEL` for the sequence key.
6. If `XADD` succeeds, treats history as committed.
7. Uses `redis.pcall` for TTL and live `PUBLISH`, but does not inspect their errors.

### Confirmed Guarantees

- **XADD failure compensation success — `CONFIRMED`**
  - An ACL-injected XADD failure leaves the sequence key absent/new and writes no stream entry.
  - A pre-existing sequence value is restored in the tested type-failure path.
  - The next successful publication continues at the next sequence.
- **PUBLISH failure — `CONFIRMED`**
  - Once XADD succeeds, PUBLISH failure does not roll back history.
  - The broker returns success because the durable history commit is authoritative.
- **Concurrent publish ordering — `CONFIRMED`**
  - Redis serializes script executions on the same server.
  - Sequence and stream allocation cannot interleave within separate scripts.

### Preconditions

- Compensation `SET` or `DEL` succeeds after XADD fails.
- Redis returns the script result to the caller.
- A client does not retry an ambiguous publish as if it were known-not-committed.
- The publication is not required to be exactly once at the Redis boundary.

### Failure Paths

- **Compensation type prechecks — `CONFIRMED`**
  - Wrong sequence or stream types fail before side effects in the tested cases.
- **PA-06, P2, `NOT VERIFIED`: compensation operation failure.**
  - The compensation `SET` and `DEL` calls are not wrapped in `pcall`.
  - If Redis denies `SET` or `DEL` after XADD fails, the script aborts after `INCR`.
  - Result: sequence may be consumed while history is absent, producing a sequence/history inconsistency.
  - Current ACL tests deny XADD or PUBLISH, not compensation `SET`/`DEL`.
- **PEXPIRE failure — not classified as P0/P1**
  - It occurs after XADD. History remains committed; TTL may be stale. The script ignores the error.
- **PUBLISH failure — `CONFIRMED` best effort**
  - History and sequence remain committed; live delivery can be missed.
- **PA-03, P1, `NOT VERIFIED`: Redis response loss after script execution.**
  - Script atomicity does not make reply delivery atomic.
  - If the script commits XADD/PUBLISH and the network drops before the client receives the reply, `PublishFenced` can return a generic Redis error.
  - The session does not wrap this broker-side ambiguous result in `ErrPublishResultUnknown`.
  - `ErrPublishResultUnknown` is produced only when the broker succeeds and the later client ACK `Send` fails.
  - A client that retries after the generic error can create a duplicate history entry. There is no idempotency key or committed-result lookup.

### Test Coverage

Covered:

- `TestRedisPublishScript_PartialFailureRetainsIncrement`
- `TestRedisPublishScript_WrongSeqTypeDoesNotWriteStream`
- `TestRedisPublishScript_XADDErrorRollsBackSeqIncrement`
- `TestRedisPublishScript_PUBLISHErrorStillCommitsHistory`
- `TestRedisPublishScript_ConsecutivePublishHistoryConsistency`
- `TestRedisBroker_Publish_ConcurrentLiveDeliveryIsOrdered`

Not covered:

- Compensation `SET`/`DEL` failure.
- Redis reply loss after script commit.
- Client retry after an ambiguous broker error.
- History/sequence audit after an aborted compensation.

## 5. Redis Cluster Boundary

### Source Locations

- Standalone client construction: `pkg/redisbroker/client.go:6`
- Cluster requires Redis broker: `internal/config/config.go:734`
- Standalone/CROSSSLOT compatibility note: `pkg/redisbroker/redis.go:389`
- Lease CAS compatibility note: `pkg/redisbroker/cluster_directory.go:179`
- Lease/snapshot/epoch CAS compatibility note: `pkg/redisbroker/cluster_directory.go:236`
- Distributed-cluster guide: `docs/developer/04-cluster.md:12`

### Product Boundary

- **PA-C7, `NOT APPLICABLE`: Redis Cluster support is not a target-commit requirement.**
  - The client is constructed as a standalone `redis.Client`.
  - Configuration exposes a single Redis address and requires `broker.type: redis`; it does not describe a Redis Cluster deployment.
  - The documented “multi-node” concept is multiple MessageLoop nodes sharing Redis, not Redis Cluster.
  - Later commits added Redis Cluster support, but they are outside this review.

### Accidental Redis Cluster Behavior

- **PA-07, P2, `CONDITIONAL`: sensitive multi-key Lua operations fail closed on `CROSSSLOT`.**
  - The lease, sequence, stream, snapshot, and epoch keys do not share a hash tag.
  - Redis Cluster validates that all keys map to one slot before executing a Lua script.
  - For the sensitive fenced publish and lease CAS scripts, a `CROSSSLOT` rejection occurs before script execution, so the script itself cannot produce partial Lua side effects.
  - The lease/state CAS user-index synchronization runs only after a successful CAS; a `CROSSSLOT` script error therefore does not reach that secondary write.

Preconditions:

- The client is connected to a Redis Cluster endpoint that exposes the key-slot validation error.
- The operation actually reaches the multi-key Lua script.
- The deployment does not rely on a path that performs earlier single-key writes before the sensitive multi-key operation.

Failure paths:

- Some startup or single-key operations can succeed before a later multi-key script fails. For example, broker epoch initialization is a single-key write. Thus “no process-wide partial setup” is not proven for an accidentally clustered deployment.
- `PublishTransientFenced` uses one key and may behave differently from the multi-key scripts.
- The caller receives a raw Redis error containing `CROSSSLOT`; there is no dedicated typed sentinel or documented operational error code.
- There is no runtime preflight that detects a Redis Cluster endpoint and rejects startup explicitly.
- The operational cluster guide does not clearly state “standalone Redis only”; the strongest target-commit statement is in source comments, which are not sufficient operational documentation.

### Test Coverage

Not covered at the target commit:

- Connecting the standalone client to a real Redis Cluster.
- Asserting `CROSSSLOT` is returned for sensitive scripts.
- Asserting no lease/history/session side effects after `CROSSSLOT`.
- Asserting a recognizable typed error for callers.
- Documented user-facing behavior for accidental Redis Cluster use.

## Final Classification

### P0

None.

### P1

1. **PA-01 — Epoch durability after Redis data loss (`CONDITIONAL`)**
   - Normal monotonicity is confirmed, but lifetime no-reuse requires Redis persistence/replication and operator guarantees that are not tested.
2. **PA-02 — Same-owner delayed delete (`NOT VERIFIED`)**
   - Atomic owner delete lacks lease-version comparison; the same node/incarnation can have a newer lease. The exact delayed close race is untested.
3. **PA-03 — Publish result ambiguity (`NOT VERIFIED`)**
   - Redis script commit and reply delivery are separate; a generic broker error can hide a committed publication and a retry can duplicate it.
4. **PA-04 — gRPC real blocked `SendMsg` worker exit (`NOT VERIFIED`)**
   - Existing tests manually release the fake stream before proving worker termination.

### P2

1. **PA-05 — Presence/occupancy fencing (`NOT VERIFIED`)**
   - Session-derived presence and occupancy writes bypass the session publish fence.
2. **PA-06 — Compensation failure (`NOT VERIFIED`)**
   - XADD failure compensation can itself fail and leave sequence/history inconsistent.
3. **PA-07 — Redis Cluster boundary (`CONDITIONAL`)**
   - Sensitive multi-key scripts fail before execution on `CROSSSLOT`, but accidental cluster behavior, typed recognition, and operational documentation are not verified.

## Review Conclusion

Phase A meets its confirmed normal-operation goals for persistent and transient publish fencing, epoch monotonicity while Redis state is retained, transport late-write rejection, bounded Close behavior, and delivery-offset semantics. The full test suite and targeted Redis tests pass.

The remaining review risk is durability and ambiguity under external failures: Redis data recovery, delayed same-owner cleanup, script reply loss, compensation failure, and a real blocked gRPC send. Those issues are P1/P2 follow-ups and are not closed by the current tests.
