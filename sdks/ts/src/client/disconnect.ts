/**
 * Disconnect codes that carry a reconnect instruction (mirrors the server's
 * internal/wire table). Only the codes the SDK acts on are named here.
 */
export const DISCONNECT_INVALID_TOKEN = 3500;
export const DISCONNECT_FORCE_NO_RECONNECT = 3503;
export const DISCONNECT_UNSUPPORTED_VERSION = 3514;

/**
 * A server-signalled disconnect, carrying the numeric code from the WebSocket
 * close frame and the server's reason string.
 *
 * Before this type existed the transport surfaced only the bare `code` (the
 * `reason` was dropped and no object was constructed), so applications could
 * not tell an idle timeout from a "do not reconnect" instruction. The
 * transport now rejects its receive iterator with this error and hands it to
 * `onClose` listeners.
 */
export class DisconnectError extends Error {
  /** Numeric disconnect code: 3000, 3500-3514 (0 = no server verdict). */
  readonly code: number;
  /** Server-provided reason, empty when the close frame carried none. */
  readonly reason: string;

  constructor(code: number, reason = "") {
    super(reason ? `disconnected: ${reason} (code: ${code})` : `disconnected (code: ${code})`);
    this.name = "DisconnectError";
    this.code = code;
    this.reason = reason;
  }

  /**
   * Whether the server forbids reconnecting: 3503 (force disconnect) and 3514
   * (unsupported version) are terminal — retrying only burns attempts against
   * a server that already gave its final answer. Every other code, including
   * 3511 idle timeout and 3512 slow consumer, is treated as transient.
   */
  get terminal(): boolean {
    return (
      this.code === DISCONNECT_FORCE_NO_RECONNECT ||
      this.code === DISCONNECT_UNSUPPORTED_VERSION
    );
  }

  /**
   * Whether the disconnect invalidates the current session id. 3500 is
   * returned both for a bad token and for a refused resume (cross-namespace,
   * or another user's session); neither can succeed by presenting the same
   * session id again, so the next attempt starts a fresh session.
   */
  get rejectsResume(): boolean {
    return this.code === DISCONNECT_INVALID_TOKEN;
  }
}
