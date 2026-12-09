/** One event from a server-sent event stream. */
export type SseEvent = {
  /** The event's name, from its `event:` line. */
  event: string | undefined;
  /** Its `data:` lines, joined by newlines. */
  data: string;
};

export type SseDecoder = {
  /** Takes the next chunk of bytes, and returns the events it completed. */
  push: (chunk: Uint8Array) => SseEvent[];
};

/** The most text one event, or one unfinished line, may hold: about 1 MB. */
const MAX_EVENT_CHARS = 1024 * 1024;

/**
 * Decodes the text/event-stream format, one chunk at a time.
 *
 * Chunks can end anywhere: in the middle of a line, or even in the middle of a
 * character, so unfinished text is kept for the next chunk. Lines may end with
 * CRLF, LF or CR, and a CRLF may be split across two chunks. An empty line ends
 * an event. Comments (lines starting with a colon) and fields other than
 * `event` and `data` are ignored.
 *
 * The stream comes from a server, so an event larger than MAX_EVENT_CHARS is
 * skipped, with `onSkipped` called, instead of being held in memory.
 */
export function createSseDecoder(onSkipped?: () => void): SseDecoder {
  const decoder = new TextDecoder();
  let pending = "";
  let event: string | undefined;
  let data: string[] = [];
  /** The length of the current event's data so far. */
  let size = 0;
  /** The current event grew past the limit, so its lines are dropped until it ends. */
  let skippingEvent = false;
  /** The current line grew past the limit, so the rest of it is dropped. */
  let skippingLine = false;
  /** The last chunk ended with a CR, so a LF at the start of the next one belongs to it. */
  let skipLeadingLf = false;

  function skipEvent(): void {
    if (!skippingEvent) onSkipped?.();
    skippingEvent = true;
    data = [];
    size = 0;
  }

  function takeLine(line: string, completed: SseEvent[]): void {
    if (line === "") {
      if (data.length > 0 && !skippingEvent) completed.push({ event, data: data.join("\n") });
      event = undefined;
      data = [];
      size = 0;
      skippingEvent = false;
      return;
    }
    if (skippingEvent || line.startsWith(":")) return;

    const colon = line.indexOf(":");
    const field = colon === -1 ? line : line.slice(0, colon);
    let value = colon === -1 ? "" : line.slice(colon + 1);
    if (value.startsWith(" ")) value = value.slice(1);

    if (field === "event") {
      event = value;
    } else if (field === "data") {
      size += value.length + 1;
      if (size > MAX_EVENT_CHARS) skipEvent();
      else data.push(value);
    }
  }

  return {
    push(chunk) {
      let text = decoder.decode(chunk, { stream: true });
      if (skipLeadingLf && text !== "") {
        if (text.startsWith("\n")) text = text.slice(1);
        skipLeadingLf = false;
      }
      pending += text;
      const completed: SseEvent[] = [];

      for (;;) {
        const end = /\r\n|\r|\n/.exec(pending);
        if (!end) {
          // A line that never ends would otherwise be kept in memory without limit.
          if (pending.length > MAX_EVENT_CHARS) {
            pending = "";
            skippingLine = true;
            skipEvent();
          }
          break;
        }

        if (skippingLine) skippingLine = false;
        else takeLine(pending.slice(0, end.index), completed);
        pending = pending.slice(end.index + end[0].length);
        // A CR that ends the chunk ends its line now. If the next chunk starts
        // with a LF, the two were one CRLF, and that LF is skipped.
        if (end[0] === "\r" && pending === "") skipLeadingLf = true;
      }

      return completed;
    },
  };
}
