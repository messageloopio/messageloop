/**
 * Connection state for the MessageLoop client.
 */
export type ConnectionState =
  | "connecting"
  | "connected"
  | "disconnected"
  | "reconnecting";

/**
 * Event emitted when connection state changes.
 */
export interface ConnectionStateChangeEvent {
  previousState: ConnectionState;
  newState: ConnectionState;
}

/**
 * Per-channel subscription spec: a plain channel name or a channel with an
 * optional subscription token (used for subscription-level authorization)
 * and optional recovery parameters.
 */
export interface SubscriptionSpec {
  /** Channel name */
  channel: string;
  /** Optional subscription token */
  token?: string;
  /**
   * When true, the server replays the channel history as streamed
   * `Publication` envelopes with `replay=true` delivered through the same
   * onMessage/addMessageHandler path as live messages, followed by a
   * RecoverComplete echoing the authoritative position. The default is
   * false (no recovery).
   */
  recover?: boolean;
  /**
   * Recovery resume hint (a shared.v2 Position). When set, the server
   * replays messages after `cursor.offset`. When omitted with recover=true,
   * the server resumes from its own recorded delivered position (or skips
   * when it has none) instead of flooding full history. There is no
   * `fresh: true` implies `recover: true`（Go WithFresh 契约）：server 仅在 recover 通道内读 fresh 从头重放。
   * "offset 0 means from the start": use `fresh: true` for an explicit
   * from-the-start replay.
   */
  cursor?: { streamEpoch: string; offset?: bigint };
  /**
   * Explicit from-the-start replay: the server replays the whole history
   * regardless of any cursor or server-recorded position. Implies
   * recover=true.
   */
  fresh?: boolean;
}

/**
 * A channel argument that accepts either a plain channel name or a
 * SubscriptionSpec carrying an optional per-channel token and recovery
 * parameters.
 */
export type ChannelOrSpec = string | SubscriptionSpec;

/**
 * Presence entry of one connected client on a channel.
 */
export interface PresenceInfo {
  /** Session ID of the present client. */
  sessionId: string;
  /** Authenticated user ID; empty when the server did not resolve one. */
  userId: string;
  /** Connect client_id (device/app instance), not the session ID. */
  clientId: string;
  /** Unix millisecond timestamp of the client's connect (int64). */
  connectedAt: bigint;
}

/**
 * A join/leave notification for a channel.
 */
export interface PresenceEvent {
  /** Always the exact channel the event belongs to. */
  channel: string;
  /** "join" or "leave"; unknown actions are still delivered. */
  action: string;
  /** Presence entry of the joining/leaving client. */
  info: PresenceInfo;
}

/**
 * Point-in-time presence view of a channel.
 */
export interface PresenceSnapshot {
  /** The exact channel the snapshot belongs to. */
  channel: string;
  /** Present clients, capped by the server policy. */
  clients: PresenceInfo[];
  /** Whether the clients list was capped by the server. */
  truncated: boolean;
  /** Full member count of the channel. */
  occupancy: number;
}

/**
 * Server notification that reconnect catch-up detected a hole on a channel
 * (C6): a middle hole (dense-seq discontinuity) or a replay batch truncated
 * by the limit while newer stream entries exist. It is a notification only:
 * it never enters the message stream and never advances the channel cursor.
 */
export interface GapNotice {
  /** The exact channel the gap was detected on. */
  channel: string;
  /** Why the gap exists (e.g. GAP_REASON_MIDDLE / GAP_REASON_REPLAY_TRUNCATED). */
  gapReason: import("../proto/messageloop/shared/v2/types_pb").GapReason;
  /** Broker epoch of the last known safe position. */
  streamEpoch: string;
  /** Last known safe offset; undefined when the server did not know one. */
  offset?: bigint;
}

/**
 * One answer of a client-initiated survey.
 */
export interface SurveyAnswer {
  /** Session ID of the answering session. */
  sessionId: string;
  /** Answering user, read from metadata.entries["user_id"]; "" when absent. */
  userId: string;
  /** The answer payload; undefined when the answer carries an error. */
  payload?: import("../message").Message;
  /**
   * Per-answer error (e.g. SURVEY_ANSWER_TOO_LARGE / SURVEY_FAILED);
   * undefined for a healthy answer.
   */
  error?: Error;
}

/**
 * Per-channel recovery outcome echoed in one RecoverComplete envelope
 * (P0-3): the application can use it to learn that a recovery did not
 * prove full coverage. See docs/protocol.md (Recovery) for the exact
 * truncated/gap semantics.
 */
export interface RecoveryCompleteInfo {
  /** The recovered channel. */
  channel: string;
  /** The batch hit the recovery cap: more pages may exist after offset. */
  truncated: boolean;
  /** A history gap was reported: full coverage is not proven. */
  gap: boolean;
  /** Why the gap exists (GAP_REASON_HEAD_TRIMMED / EPOCH_RESET / ...). */
  gapReason: import("../proto/messageloop/shared/v2/types_pb").GapReason;
  /** Broker epoch of the echoed position. */
  streamEpoch: string;
  /** Authoritative echoed offset; undefined when deliberately unset. */
  offset?: bigint;
}

/**
 * MessageLoop client type definition.
 */
export interface IClient {
  connect(): Promise<void>;
  close(): Promise<void>;
  /**
   * Subscribe and wait for the server's SubscribeAck: resolves only after
   * the server has registered the subscriptions (bounded by rpcTimeout).
   */
  subscribe(...channels: ChannelOrSpec[]): Promise<void>;
  /** Subscribe without waiting for the server's SubscribeAck (best-effort). */
  subscribeAsync(...channels: ChannelOrSpec[]): Promise<void>;
  /**
   * Unsubscribe and wait for the server's UnsubscribeAck: resolves only
   * after the server has removed the subscriptions (bounded by rpcTimeout).
   */
  unsubscribe(...channels: ChannelOrSpec[]): Promise<void>;
  /** Unsubscribe without waiting for the server's UnsubscribeAck (best-effort). */
  unsubscribeAsync(...channels: ChannelOrSpec[]): Promise<void>;
  publish(
    channel: string,
    msg: import("../message").Message,
    transient?: boolean
  ): Promise<void>;
  publishWithAck(
    channel: string,
    msg: import("../message").Message,
    options?: { transient?: boolean; timeout?: number }
  ): Promise<{ id: string; offset: bigint }>;
  subRefresh(...channels: string[]): Promise<void>;
  onSurvey(
    handler: (
      requestId: string,
      request: import("../message").Message
    ) => import("../message").Message | Promise<import("../message").Message>
  ): void;
  /**
   * Register the handler for survey requests from the server, additionally
   * receiving the request channel. When set it takes precedence over the
   * handler registered with onSurvey.
   */
  onSurveyRequest(
    handler: (
      requestId: string,
      channel: string,
      request: import("../message").Message
    ) => import("../message").Message | Promise<import("../message").Message>
  ): void;
  /**
   * Initiate a survey on an exact channel and wait for the aggregated
   * answers. The wait happens on the caller's promise; the receive loop
   * fills the pending result, so this must not be awaited synchronously
   * from receive-loop callbacks (onMessage, onPresence*, onSurvey*).
   * A timeoutMs <= 0 sends 0 and lets the server apply its policy cap.
   */
  survey(
    channel: string,
    payload: import("../message").Message | null,
    timeoutMs?: number
  ): Promise<SurveyAnswer[]>;
  /** Register the handler for presence events (join/leave). */
  onPresence(handler: (event: PresenceEvent) => void): void;
  /**
   * Register the handler for catch-up gap notices (C6). The notice is
   * informational: it never enters the message stream and never advances
   * the channel recovery cursor. Without a handler the notice is silently
   * ignored (it never reaches onError).
   */
  onGapNotice(handler: (notice: GapNotice) => void): void;
  /**
   * Register the handler for per-channel recovery outcomes (P0-3): one call
   * per RecoverComplete the server sends after replaying a channel.
   * Check gap/truncated to decide whether to re-recover. Without a handler
   * the outcome is silently ignored (the cursor still advances to the
   * echoed position).
   */
  onRecoveryComplete(handler: (info: RecoveryCompleteInfo) => void): void;
  /**
   * Register the handler for presence snapshots delivered with Connected /
   * SubscribeAck, and for the snapshot returned by a presence() query.
   */
  onPresenceSnapshot(handler: (snap: PresenceSnapshot) => void): void;
  /**
   * Query the current presence snapshot of an exact channel. An empty or
   * wildcard channel is handed to the server, which rejects it. The wait
   * happens on the caller's promise: do not await it synchronously from
   * receive-loop callbacks.
   */
  presence(channel: string): Promise<PresenceSnapshot>;
  rpc(
    channel: string,
    method: string,
    request: import("../message").Message,
    options?: { timeout?: number }
  ): Promise<import("../message").Message>;
  /** Single-slot convenience alias; prefer addMessageHandler for new code. */
  onMessage(handler: (messages: import("../message").ReceivedMessage[]) => void): void;
  onError(handler: (error: Error) => void): void;
  onConnected(handler: (sessionId: string) => void): void;
  onClosed(handler: () => void): void;
  getSessionId(): string | null;
  isConnected(): boolean;
  getSubscribedChannels(): string[];

  // Multi-handler support (recommended over the onXxx aliases)
  /** Register a message handler; returns a disposer. */
  addMessageHandler(
    handler: (messages: import("../message").ReceivedMessage[]) => void
  ): () => void;
  removeMessageHandler(
    handler: (messages: import("../message").ReceivedMessage[]) => void
  ): void;
  addStateChangeHandler(
    handler: (event: ConnectionStateChangeEvent) => void
  ): () => void;

  // Connection state
  getConnectionState(): ConnectionState;

  // Reconnect control
  disableAutoReconnect(): void;
  enableAutoReconnect(): void;
}
