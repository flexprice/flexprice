import { describe, expect, it } from "vitest";
import { withoutEvents } from "../../src/hook/stream.js";

/** A streamed response that hands over these pieces of text, one per read. */
function streamOf(pieces: string[]): Response {
  const encoder = new TextEncoder();
  const chunks = pieces.map((piece) => encoder.encode(piece));
  const body = new ReadableStream<Uint8Array>(
    {
      pull(controller) {
        const chunk = chunks.shift();
        if (chunk === undefined) controller.close();
        else controller.enqueue(chunk);
      },
    },
    { highWaterMark: 0 },
  );
  return new Response(body, { headers: { "content-type": "text/event-stream" } });
}

const isHidden = (event: unknown) => (event as { hide?: boolean }).hide === true;

describe("withoutEvents", () => {
  it("drops the matching events and passes the others on as they arrived", async () => {
    const response = withoutEvents(
      streamOf(['data: {"n":1}\n\ndata: {"hide":true}\n\n', 'data: {"n":2}\n\n', "data: [DONE]\n\n"]),
      isHidden,
    );

    expect(await response.text()).toBe('data: {"n":1}\n\ndata: {"n":2}\n\ndata: [DONE]\n\n');
  });

  it("finds event ends in CRLF text split anywhere, a CRLF included", async () => {
    const response = withoutEvents(
      streamOf(['data: {"n":1}\r', '\n\r', '\ndata: {"hide":', "true}\r", "\n\r\n", 'data: {"n":2}\r\n\r\n']),
      isHidden,
    );

    expect(await response.text()).toBe('data: {"n":1}\r\n\r\ndata: {"n":2}\r\n\r\n');
  });

  it("passes on an unfinished last event", async () => {
    const response = withoutEvents(streamOf(['data: {"n":1}\n\ndata: {"n":2}']), isHidden);

    expect(await response.text()).toBe('data: {"n":1}\n\ndata: {"n":2}');
  });
});
