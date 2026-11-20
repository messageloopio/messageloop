import { MessageLoopClient } from "../src/client/client";
import { buildClientOptions } from "../src/client/options";
import { WebSocketTransport } from "../src/transport/websocket";
import { jsonCodec } from "../src/transport/codec";
import {
  DisconnectError,
  DISCONNECT_FORCE_NO_RECONNECT,
  DISCONNECT_INVALID_TOKEN,
  DISCONNECT_UNSUPPORTED_VERSION,
} from "../src/client/disconnect";

/**
 * Minimal WebSocket stand-in: the test drives onclose/onmessage directly.
 */
class FakeSocket {
  readyState = 1; // OPEN
  binaryType = "nodebuffer";
  onopen: any = null;
  onmessage: any = null;
  onerror: any = null;
  onclose: any = null;
  sent: unknown[] = [];

  send(data: unknown): void {
    this.sent.push(data);
  }

  close(code?: number, reason?: string): void {
    this.readyState = 3; // CLOSED
    if (this.onclose) {
      this.onclose({ code: code ?? 1000, reason: reason ?? "closed" });
    }
  }
}

function makeClient(): MessageLoopClient {
  return new (MessageLoopClient as any)(buildClientOptions([])) as MessageLoopClient;
}

describe("disconnect verdicts", () => {
  it("classifies terminal and resume-rejecting codes", () => {
    expect(new DisconnectError(DISCONNECT_FORCE_NO_RECONNECT).terminal).toBe(true);
    expect(new DisconnectError(DISCONNECT_UNSUPPORTED_VERSION).terminal).toBe(true);
    expect(new DisconnectError(DISCONNECT_INVALID_TOKEN).rejectsResume).toBe(true);

    // Transient codes keep retrying and keep the session resumable.
    for (const code of [3000, 3500, 3502, 3504, 3511, 3512, 3513]) {
      const dis = new DisconnectError(code);
      if (code !== DISCONNECT_INVALID_TOKEN) {
        expect(dis.terminal).toBe(false);
      }
    }
    expect(new DisconnectError(3511).terminal).toBe(false);
    expect(new DisconnectError(3512).rejectsResume).toBe(false);
  });

  it("surfaces code and reason from the close frame", async () => {
    const socket = new FakeSocket();
    const transport = new WebSocketTransport(socket as any, jsonCodec);
    (transport as any)._connected = true;

    const iterator = transport.recv()[Symbol.asyncIterator]();
    const pending = iterator.next();
    socket.onclose({ code: DISCONNECT_UNSUPPORTED_VERSION, reason: "unsupported version" });

    await expect(pending).rejects.toMatchObject({
      name: "DisconnectError",
      code: DISCONNECT_UNSUPPORTED_VERSION,
      reason: "unsupported version",
    });
  });

  it("does not invent a verdict for a clean local close", async () => {
    const socket = new FakeSocket();
    const transport = new WebSocketTransport(socket as any, jsonCodec);
    (transport as any)._connected = true;

    const iterator = transport.recv()[Symbol.asyncIterator]();
    const pending = iterator.next();
    socket.onclose({ code: 1000, reason: "Client closing" });

    // A clean close carries no server instruction: the iterator still ends,
    // but not with a DisconnectError that could stop reconnection.
    await expect(pending).rejects.toBeInstanceOf(Error);
    await expect(pending).rejects.not.toBeInstanceOf(DisconnectError);
  });
});

describe("reconnect policy", () => {
  beforeEach(() => {
    jest.useFakeTimers();
  });

  afterEach(() => {
    jest.useRealTimers();
  });

  it("stops reconnecting after a terminal disconnect", () => {
    for (const code of [DISCONNECT_FORCE_NO_RECONNECT, DISCONNECT_UNSUPPORTED_VERSION]) {
      const client = makeClient();
      const c = client as any;
      c.autoReconnectEnabled = true;
      c.connectionState = "connected";
      c.lastDisconnect = new DisconnectError(code);

      c.attemptReconnect();

      expect(c.reconnectTimer).toBeNull();
      expect(c.isReconnecting).toBe(false);
      expect(c.connectionState).toBe("disconnected");
    }
  });

  it("drops the session id after a refused resume", () => {
    const client = makeClient();
    const c = client as any;
    c.autoReconnectEnabled = true;
    c.connectionState = "connected";
    c.sessionId = "refused-session";
    c.lastDisconnect = new DisconnectError(DISCONNECT_INVALID_TOKEN, "invalid token");

    c.attemptReconnect();

    expect(c.sessionId).toBeNull();
    // The reconnect is still attempted: a fresh session may well succeed.
    expect(c.reconnectTimer).not.toBeNull();
    clearTimeout(c.reconnectTimer);
  });

  it("keeps the session id across a transient disconnect", () => {
    const client = makeClient();
    const c = client as any;
    c.autoReconnectEnabled = true;
    c.connectionState = "connected";
    c.sessionId = "resumable-session";
    c.lastDisconnect = new DisconnectError(3512, "slow consumer");

    c.attemptReconnect();

    expect(c.sessionId).toBe("resumable-session");
    expect(c.reconnectTimer).not.toBeNull();
    clearTimeout(c.reconnectTimer);
  });
});
