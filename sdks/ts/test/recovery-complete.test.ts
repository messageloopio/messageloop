// P0-3 TS SDK: RecoverComplete outcome (truncated/gap/gap_reason) is
// dispatched to onRecoveryComplete instead of being silently dropped, while
// the cursor write-back keeps its existing semantics.

import { create } from "@bufbuild/protobuf";
import { OutboundMessageSchema } from "../src/proto/messageloop/client/v2/service_pb";
import { MessageLoopClient } from "../src/client/client";
import { buildClientOptions } from "../src/client/options";

function connectedClient(): MessageLoopClient {
  const client = new (MessageLoopClient as any)(
    buildClientOptions([])
  ) as MessageLoopClient;
  (client as any).transport = {
    send: jest.fn(async () => undefined),
  };
  (client as any).isConnectedFlag = true;
  return client;
}

describe("onRecoveryComplete (P0-3)", () => {
  it("surfaces truncated/gap/gap_reason and keeps the cursor write-back", () => {
    const client = connectedClient();
    const handler = jest.fn();
    client.onRecoveryComplete(handler);

    // Full batch: truncated, no gap.
    (client as any).handleMessage(
      create(OutboundMessageSchema, {
        envelope: {
          case: "recoverComplete",
          value: {
            channel: "ch.a",
            position: { streamEpoch: "e1", offset: 100n },
            truncated: true,
          },
        },
      })
    );
    expect(handler).toHaveBeenCalledTimes(1);
    expect(handler.mock.calls[0][0]).toMatchObject({
      channel: "ch.a",
      truncated: true,
      gap: false,
      offset: 100n,
      streamEpoch: "e1",
    });
    expect((client as any).channelOffsets.get("ch.a")).toBe(100n);

    // Epoch reset: gap with the wire reason, not truncated (partial batch).
    (client as any).handleMessage(
      create(OutboundMessageSchema, {
        envelope: {
          case: "recoverComplete",
          value: {
            channel: "ch.b",
            position: { streamEpoch: "e2", offset: 5n },
            gap: true,
            gapReason: "GAP_REASON_EPOCH_RESET",
          },
        },
      })
    );
    expect(handler).toHaveBeenCalledTimes(2);
    expect(handler.mock.calls[1][0]).toMatchObject({
      channel: "ch.b",
      gap: true,
      gapReason: "GAP_REASON_EPOCH_RESET",
      truncated: false,
      offset: 5n,
    });
    expect((client as any).channelOffsets.get("ch.b")).toBe(5n);
  });

  it("an unset position still dispatches the outcome but never creates a cursor", () => {
    const client = connectedClient();
    const handler = jest.fn();
    client.onRecoveryComplete(handler);

    (client as any).handleMessage(
      create(OutboundMessageSchema, {
        envelope: {
          case: "recoverComplete",
          value: { channel: "ch.c" },
        },
      })
    );
    expect(handler).toHaveBeenCalledTimes(1);
    expect(handler.mock.calls[0][0]).toMatchObject({
      channel: "ch.c",
      truncated: false,
      gap: false,
      offset: undefined,
    });
    expect((client as any).channelOffsets.has("ch.c")).toBe(false);
  });

  it("without a handler the cursor write-back behaves exactly as before", () => {
    const client = connectedClient();
    (client as any).handleMessage(
      create(OutboundMessageSchema, {
        envelope: {
          case: "recoverComplete",
          value: {
            channel: "ch.d",
            position: { streamEpoch: "e", offset: 7n },
          },
        },
      })
    );
    expect((client as any).channelOffsets.get("ch.d")).toBe(7n);
  });
});
