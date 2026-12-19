import type { Core } from "../core.js";
import type { ReadResult } from "../types.js";
import { createSseDecoder } from "./sse.js";

/** Reads the events of one stream, in order. */
export type StreamReader = {
  /** Looks at one stream event. Never throws. */
  onEvent: (event: unknown) => void;
  /** The result once the stream is over. Undefined when no usage arrived. */
  finish: (failed: boolean) => ReadResult | undefined;
};

/** How to watch one provider's stream. */
export type StreamWatch = {
  reader: StreamReader;
  /** The provider's name, for problem messages. */
  name: string;
  /** True for the event that completes the answer, so the call is recorded at once. */
  isFinal: (event: Record<string, unknown>) => boolean;
  /** Called once, when the stream ends, with what the reader found. */
  onEnd: (read: ReadResult | undefined) => void;
};

/**
 * Gives the client a stream that passes every chunk on unchanged, and reads
 * the usage from the chunks as they go by.
 *
 * It does not copy the stream. Under the streams standard, cancelling one half
 * of a copied stream only finishes once the other half is cancelled too, or the
 * answer ends. So with a copy, an app that stopped reading early would wait for
 * the model to finish, and the request would not be cancelled. Passing chunks
 * on only as the app asks for them keeps cancelling exactly as it was.
 */
export function watchStream(response: Response, core: Core, watch: StreamWatch): Response {
  const source = response.body as ReadableStream<Uint8Array> | null;
  if (source === null) return response;

  const decoder = createSseDecoder(() =>
    core.report(
      new Error(
        `An event in a stream from ${watch.name} was larger than 1 MB, so it was not read. ` +
          "If it carried usage, the call's counts may be incomplete.",
      ),
      "reader",
    ),
  );
  let sawError = false;
  let reportedUnreadable = false;
  let finished = false;

  /** Records the call once, however the stream ends. */
  const finish = (failed: boolean) => {
    if (finished) return;
    finished = true;
    watch.onEnd(watch.reader.finish(failed || sawError));
  };

  /** Looks at one chunk on its way to the app. Never throws. */
  const look = (chunk: Uint8Array) => {
    try {
      for (const { event, data } of decoder.push(chunk)) {
        if (event === "error") {
          sawError = true;
          continue;
        }
        // OpenAI's line after the last chunk.
        if (data === "[DONE]") {
          finish(false);
          continue;
        }

        let parsed: unknown;
        try {
          parsed = JSON.parse(data);
        } catch {
          if (!reportedUnreadable) {
            reportedUnreadable = true;
            core.report(new Error(`An event in a stream from ${watch.name} could not be read.`), "reader");
          }
          continue;
        }

        watch.reader.onEvent(parsed);
        // The answer is complete, so it is recorded now, whatever the app does next.
        if (isObject(parsed) && watch.isFinal(parsed)) finish(false);
      }
    } catch (error) {
      core.report(error, "reader");
    }
  };

  let upstream: ReadableStreamDefaultReader<Uint8Array>;

  const passThrough = new ReadableStream<Uint8Array>(
    {
      start() {
        upstream = source.getReader();
      },
      async pull(controller) {
        const result = await upstream.read().catch((error: unknown) => {
          // The connection broke, or the app aborted the request.
          finish(!isAbortError(error));
          controller.error(error);
          return undefined;
        });
        if (result === undefined) return;

        if (result.done) {
          finish(false);
          controller.close();
          return;
        }

        look(result.value);
        controller.enqueue(result.value);
      },
      cancel(reason) {
        // The app stopped reading. What arrived is recorded, and the request is cancelled as usual.
        finish(false);
        return upstream.cancel(reason);
      },
    },
    // Pull nothing ahead of the app.
    { highWaterMark: 0 },
  );

  return withBody(response, passThrough);
}

/** The most text withoutEvents holds while it waits for the end of an event: about 1 MB. */
const MAX_HELD_CHARS = 1024 * 1024;

/**
 * Gives the client the stream without the events `hide` matches. Every other
 * event's text is passed on as it arrived. Each event is held until its closing
 * blank line, which the client's own parser waits for anyway, and it reads
 * nothing ahead of the client, so cancelling works as before.
 */
export function withoutEvents(response: Response, hide: (event: unknown) => boolean): Response {
  const source = response.body as ReadableStream<Uint8Array> | null;
  if (source === null) return response;

  const textDecoder = new TextDecoder();
  const encoder = new TextEncoder();
  const splitter = createEventSplitter();

  const kept = (raw: string): boolean => {
    const [event] = createSseDecoder().push(encoder.encode(raw));
    if (event === undefined) return true;
    try {
      return !hide(JSON.parse(event.data));
    } catch {
      return true;
    }
  };

  let upstream: ReadableStreamDefaultReader<Uint8Array>;

  const filtered = new ReadableStream<Uint8Array>(
    {
      start() {
        upstream = source.getReader();
      },
      async pull(controller) {
        for (;;) {
          const result = await upstream.read().catch((error: unknown) => {
            controller.error(error);
            return undefined;
          });
          if (result === undefined) return;

          if (result.done) {
            const last = splitter.push(textDecoder.decode()).filter(kept).join("") + splitter.rest();
            if (last !== "") controller.enqueue(encoder.encode(last));
            controller.close();
            return;
          }

          let text = splitter.push(textDecoder.decode(result.value, { stream: true })).filter(kept).join("");
          // An event this large is not one to hide, so it is passed on instead of being held.
          if (splitter.size() > MAX_HELD_CHARS) text += splitter.rest();
          if (text !== "") {
            controller.enqueue(encoder.encode(text));
            return;
          }
        }
      },
      cancel(reason) {
        return upstream.cancel(reason);
      },
    },
    { highWaterMark: 0 },
  );

  return withBody(response, filtered);
}

type EventSplitter = {
  /** Takes more text, and returns the raw text of each event it completed, line ends included. */
  push: (text: string) => string[];
  /** How much text is held. */
  size: () => number;
  /** Returns the text held and forgets it. */
  rest: () => string;
};

/** Splits server-sent event text into events, at each empty line. Lines may end with CRLF, LF or CR. */
function createEventSplitter(): EventSplitter {
  let pending = "";
  let event = "";

  return {
    push(text) {
      pending += text;
      const events: string[] = [];

      for (;;) {
        const end = /\r\n|\r|\n/.exec(pending);
        if (!end) break;
        // A CR at the end may be the first half of a CRLF split across chunks.
        if (end[0] === "\r" && end.index === pending.length - 1) break;

        const lineEnd = end.index + end[0].length;
        const isEmpty = end.index === 0;
        event += pending.slice(0, lineEnd);
        pending = pending.slice(lineEnd);
        if (isEmpty) {
          events.push(event);
          event = "";
        }
      }
      return events;
    },
    size: () => event.length + pending.length,
    rest() {
      const held = event + pending;
      event = "";
      pending = "";
      return held;
    },
  };
}

/** A response with the same status, headers and URL, and another body. */
function withBody(response: Response, body: ReadableStream<Uint8Array>): Response {
  const replaced = new Response(body, {
    status: response.status,
    statusText: response.statusText,
    headers: response.headers,
  });
  // A Response made with new Response() has no URL. The app and the client's
  // logs read it, so it keeps the original's.
  Object.defineProperty(replaced, "url", { value: response.url });
  return replaced;
}

function isAbortError(error: unknown): boolean {
  return isObject(error) && error.name === "AbortError";
}

function isObject(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null && !Array.isArray(value);
}
