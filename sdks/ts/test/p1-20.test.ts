// P1-20 TS SDK semantic fixes:
// ① rpc()/publishWithAck() honor timeout <= 0 as "disabled" (subscribe's
//    contract) instead of rejecting on the next tick via setTimeout(…, 0);
// ② arming the pong death line clears the previous timer and pingTimeout <= 0
//    disables it entirely (no orphan-timer kills, no reconnect loop);
// ③ an onMessage handler that throws is contained and does NOT tear the
//    connection down;
// ④ server rejection envelopes route to the pending publish by request id,
//    failing publishWithAck fast with the real code.

import { create } from "@bufbuild/protobuf";
import { OutboundMessageSchema } from "../src/proto/messageloop/client/v2/service_pb";
import { MessageLoopClient } from "../src/client/client";
import { buildClientOptions } from "../src/client/options";
import { createTextMessage } from "../src/message";

function connectedClient(
  setters: Parameters<typeof buildClientOptions>[0] = []
): MessageLoopClient {
  const client = new (MessageLoopClient as any)(
    buildClientOptions(setters)
  ) as MessageLoopClient;
  const sent: any[] = [];
  (client as any).transport = {
    send: jest.fn(async (msg: any) => {
      sent.push(msg);
    }),
  };
  (client as any).isConnectedFlag = true;
  return client;
}

function sentRequestId(client: MessageLoopClient, index = 0): string {
  const send = ((client as any).transport.send as jest.Mock).mock.calls[index][0];
  return send.id as string;
}

describe("P1-20 TS SDK fixes", () => {
  it("① rpc() with timeout 0 waits for the reply instead of timing out immediately", async () => {
    const client = connectedClient();
    const pending = client.rpc("ch", "echo", createTextMessage("ping"), { timeout: 0 });

    // Give the immediate-timeout bug a tick to fire: pre-fix this rejected
    // with "RPC timeout after 0ms" before any reply could arrive.
    await new Promise((r) => setTimeout(r, 10));

    const reply = create(OutboundMessageSchema, {
      id: sentRequestId(client),
      envelope: {
        case: "rpcReply",
        value: {
          channel: "ch",
          method: "echo",
          payload: { contentType: "text/plain", data: { case: "text", value: "pong" } },
        },
      },
    });
    (client as any).handleMessage(reply);

    const msg = await pending;
    expect((msg as any).data).toMatchObject({ type: "text", text: "pong" });
  });

  it("① publishWithAck() with timeout 0 waits for the ack instead of timing out immediately", async () => {
    const client = connectedClient();
    const pending = client.publishWithAck("ch", createTextMessage("hello"), { timeout: 0 });

    await new Promise((r) => setTimeout(r, 10));

    const ack = create(OutboundMessageSchema, {
      id: sentRequestId(client),
      envelope: {
        case: "publishAck",
        value: { id: "ack-1", channel: "ch", position: { streamEpoch: "e", offset: 3n } },
      },
    });
    (client as any).handleMessage(ack);

    const result = await pending;
    expect(result.offset).toBe(3n);
  });

  it("② pingTimeout 0 never schedules the pong death line", async () => {
    const client = connectedClient([(o) => { o.pingTimeout = 0; }]);
    (client as any).startPingLoop();
    await (client as any).sendPing();
    expect((client as any).pingTimeoutTimer).toBeNull();

    // Let any wrongly-armed setTimeout(…, 0) fire: pre-fix this disconnected
    // the healthy client and looped reconnects forever.
    await new Promise((r) => setTimeout(r, 10));
    expect((client as any).isConnectedFlag).toBe(true);
    (client as any).stopPingLoop();
  });

  it("② arming a new pong deadline clears the previous timer (no orphans)", async () => {
    const client = connectedClient([(o) => { o.pingTimeout = 5000; }]);
    (client as any).pingTimeoutTimer = setTimeout(() => {
      throw new Error("orphan timer fired");
    }, 5000);
    const first = (client as any).pingTimeoutTimer;

    await (client as any).sendPing();

    expect((client as any).pingTimeoutTimer).not.toBeNull();
    expect((client as any).pingTimeoutTimer).not.toBe(first);
  });

  it("③ an onMessage handler that throws does not tear down the connection", async () => {
    const client = connectedClient();
    client.onMessage(() => {
      throw new Error("application bug");
    });
    const errorHandler = jest.fn();
    (client as any).errorHandler = errorHandler;

    const pub = create(OutboundMessageSchema, {
      envelope: {
        case: "publication",
        value: {
          messages: [
            {
              id: "m1",
              channel: "ch",
              position: { streamEpoch: "e", offset: 1n },
              payload: { contentType: "text/plain", data: { case: "text", value: "x" } },
            },
          ],
        },
      },
    });
    (client as any).handleMessage(pub);
    await new Promise((r) => setTimeout(r, 10));

    // The connection stays up and the error is not misreported as a
    // transport failure (pre-fix the throw surfaced in the receive loop's
    // catch and triggered handleDisconnect).
    expect((client as any).isConnectedFlag).toBe(true);
    expect(errorHandler).not.toHaveBeenCalled();
  });

  it("④ a server rejection envelope rejects publishWithAck fast with the real code", async () => {
    const client = connectedClient();
    const pending = client.publishWithAck("ch", createTextMessage("hello"));

    const rejection = create(OutboundMessageSchema, {
      id: sentRequestId(client),
      envelope: {
        case: "error",
        value: { code: "RATE_LIMITED", type: "rate_limit", message: "too fast" },
      },
    });
    (client as any).handleMessage(rejection);

    await expect(pending).rejects.toMatchObject({ code: "RATE_LIMITED" });
  });
});
