/** What the fake answers one request with. */
export type OpenAIStep =
  /** 200, with this body as JSON. */
  | { json: Record<string, unknown> }
  /** An error answer, with optional headers such as retry-after-ms. */
  | { status: number; headers?: Record<string, string>; error?: { message: string; param?: string; type?: string } }
  /**
   * 200, a chat stream the way OpenAI sends one: the usage chunk, and usage: null
   * on every other chunk, only when the request sets stream_options.include_usage.
   * With alwaysUsage, the usage chunk is sent anyway, as OpenRouter does.
   * holdAfter and failAfter count server-sent events, [DONE] included.
   */
  | {
      chat: {
        alwaysUsage?: boolean;
        usage?: Record<string, unknown>;
        holdAfter?: number;
        failAfter?: number;
        /** The content-type the stream is labelled with. Default text/event-stream. */
        contentType?: string;
      };
    }
  /** 200, a Responses stream of these events, each with its event: line. */
  | { events: Record<string, unknown>[] };

export type FakeOpenAI = {
  /** Pass this as the OpenAI client's fetch option. */
  fetch: typeof fetch;
  /** The JSON body of each request, in order. Retries and resends count as requests. */
  requests: Record<string, unknown>[];
  /** The URL of each request, in order. */
  urls: string[];
  /** How many streamed answers the client cancelled before they ended. */
  readonly cancelledStreams: number;
};

export const CHAT_USAGE = {
  prompt_tokens: 1000,
  completion_tokens: 50,
  total_tokens: 1050,
  prompt_tokens_details: { cached_tokens: 200, audio_tokens: 0 },
  completion_tokens_details: { reasoning_tokens: 20 },
};

export const RESPONSE_USAGE = {
  input_tokens: 1000,
  input_tokens_details: { cached_tokens: 200 },
  output_tokens: 50,
  output_tokens_details: { reasoning_tokens: 20 },
  total_tokens: 1050,
};

/**
 * Stands in for OpenAI's API. The real client runs against it, so its own code
 * (promises, streams, helpers, retries) runs for real.
 */
export function fakeOpenAI(steps: OpenAIStep[]): FakeOpenAI {
  const remaining = [...steps];
  const requests: Record<string, unknown>[] = [];
  const urls: string[] = [];
  let cancelled = 0;

  const answer = (step: OpenAIStep | undefined, body: Record<string, unknown>, signal: AbortSignal | null | undefined) => {
    if (step === undefined) return jsonResponse(500, { error: { message: "no step left" } }, {});
    if ("json" in step) return jsonResponse(200, step.json, {});
    if ("events" in step) {
      return streamResponse(namedEvents(step.events), undefined, undefined, signal, "text/event-stream", () => {});
    }
    if ("chat" in step) {
      const asked = isObject(body.stream_options) && body.stream_options.include_usage === true;
      const chunks = chatStreamEvents(asked, step.chat.alwaysUsage === true, step.chat.usage ?? CHAT_USAGE);
      const contentType = step.chat.contentType ?? "text/event-stream";
      return streamResponse(chunks, step.chat.holdAfter, step.chat.failAfter, signal, contentType, () => {
        cancelled++;
      });
    }
    const type = step.status === 401 ? "invalid_api_key" : "server_error";
    return jsonResponse(step.status, { error: step.error ?? { message: `fake ${type}`, type } }, step.headers ?? {});
  };

  // The OpenAI client passes a URL and init, the OpenRouter client a Request.
  const fakeFetch = async (input: string | URL | Request, init?: RequestInit): Promise<Response> => {
    const request = input instanceof Request ? input : undefined;
    const url = input instanceof Request ? input.url : input instanceof URL ? input.href : input;
    const body = parseBody(init?.body ?? (await request?.clone().text()));
    requests.push(body);
    urls.push(url);
    return withUrl(answer(remaining.shift(), body, init?.signal ?? request?.signal), url);
  };

  return {
    fetch: fakeFetch,
    requests,
    urls,
    get cancelledStreams() {
      return cancelled;
    },
  };
}

/** A complete chat completion, as OpenAI returns one. */
export function chatCompletion(overrides: Record<string, unknown> = {}): Record<string, unknown> {
  return {
    id: "chatcmpl-01",
    object: "chat.completion",
    created: 1765000000,
    model: "gpt-5-2026-08-07",
    choices: [{ index: 0, message: { role: "assistant", content: "Hello", refusal: null }, finish_reason: "stop" }],
    usage: CHAT_USAGE,
    ...overrides,
  };
}

/** A complete response, as the Responses API returns one. */
export function openAIResponse(overrides: Record<string, unknown> = {}): Record<string, unknown> {
  return {
    id: "resp_01",
    object: "response",
    created_at: 1765000000,
    model: "gpt-5-2026-08-07",
    status: "completed",
    incomplete_details: null,
    output: [
      {
        type: "message",
        id: "msg_01",
        status: "completed",
        role: "assistant",
        content: [{ type: "output_text", text: "Hello", annotations: [] }],
      },
    ],
    usage: RESPONSE_USAGE,
    ...overrides,
  };
}

/** The events of a complete Responses stream. */
export function responseStreamEvents(): Record<string, unknown>[] {
  const started = openAIResponse({ status: "in_progress", output: [], usage: null });
  return [
    { type: "response.created", sequence_number: 0, response: started },
    { type: "response.output_text.delta", sequence_number: 1, item_id: "msg_01", output_index: 0, content_index: 0, delta: "Hello" },
    { type: "response.completed", sequence_number: 2, response: openAIResponse() },
  ];
}

/** The data of each event of a chat stream, ending with [DONE]. */
function chatStreamEvents(asked: boolean, alwaysUsage: boolean, usage: Record<string, unknown>): string[] {
  const chunk = (choices: unknown[]) => ({
    id: "chatcmpl-01",
    object: "chat.completion.chunk",
    created: 1765000000,
    model: "gpt-5-2026-08-07",
    choices,
    ...(asked ? { usage: null } : {}),
  });

  const chunks: Record<string, unknown>[] = [
    chunk([{ index: 0, delta: { role: "assistant", content: "" }, finish_reason: null }]),
    chunk([{ index: 0, delta: { content: "Hello" }, finish_reason: null }]),
    chunk([{ index: 0, delta: {}, finish_reason: "stop" }]),
  ];
  if (asked || alwaysUsage) chunks.push({ ...chunk([]), usage });

  return [...chunks.map((value) => `data: ${JSON.stringify(value)}\n\n`), "data: [DONE]\n\n"];
}

function namedEvents(events: Record<string, unknown>[]): string[] {
  return events.map((event) => `event: ${String(event.type)}\ndata: ${JSON.stringify(event)}\n\n`);
}

function jsonResponse(status: number, body: unknown, headers: Record<string, string>): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { "content-type": "application/json", "x-request-id": "req_test", ...headers },
  });
}

/** A response from fetch carries the URL it came from. One made with new Response() does not. */
function withUrl(response: Response, url: string): Response {
  Object.defineProperty(response, "url", { value: url });
  return response;
}

/**
 * Sends the events. With holdAfter, it sends that many and keeps the stream
 * open until the request is aborted. With failAfter, it sends that many and then
 * the connection breaks. Each event is handed over only when it is read.
 */
function streamResponse(
  events: string[],
  holdAfter: number | undefined,
  failAfter: number | undefined,
  signal: AbortSignal | null | undefined,
  contentType: string,
  onCancel: () => void,
): Response {
  const encoder = new TextEncoder();
  const chunks = events.map((event) => encoder.encode(event));
  const limit = holdAfter ?? failAfter ?? chunks.length;
  let sent = 0;

  const body = new ReadableStream<Uint8Array>(
    {
      pull(controller) {
        if (sent < limit) {
          controller.enqueue(chunks[sent++] as Uint8Array);
          return;
        }
        if (failAfter !== undefined) {
          controller.error(new TypeError("terminated"));
          return;
        }
        if (holdAfter === undefined) {
          controller.close();
          return;
        }

        // Held open the way a real server is while the model is still writing.
        return new Promise<void>((_resolve, reject) => {
          const abort = () => reject((signal?.reason as Error | undefined) ?? new DOMException("aborted", "AbortError"));
          if (signal?.aborted) abort();
          else signal?.addEventListener("abort", abort, { once: true });
        });
      },
      cancel() {
        onCancel();
      },
    },
    { highWaterMark: 0 },
  );

  return new Response(body, { status: 200, headers: { "content-type": contentType } });
}

function parseBody(body: unknown): Record<string, unknown> {
  if (typeof body !== "string") return {};
  try {
    const parsed: unknown = JSON.parse(body);
    return isObject(parsed) ? parsed : {};
  } catch {
    return {};
  }
}

function isObject(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null && !Array.isArray(value);
}
