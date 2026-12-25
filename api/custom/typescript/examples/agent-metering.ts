/**
 * FlexPrice TypeScript SDK – Meter LLM calls
 *
 * Wraps the Anthropic, OpenAI and OpenRouter clients so every call sends a
 * `model.usage` event to FlexPrice, billed to the customer named with withCustomer().
 * Run only the providers whose key is set. Needs Node 22 or newer, and:
 *   npm i @flexprice/agent-sdk @anthropic-ai/sdk openai @openrouter/sdk
 */

import Anthropic from "@anthropic-ai/sdk";
import { OpenRouter } from "@openrouter/sdk";
import OpenAI from "openai";
import { createAgentMeter } from "@flexprice/sdk/agent";

const apiKey = process.env.FLEXPRICE_API_KEY;
const baseUrl = process.env.FLEXPRICE_API_HOST ?? "https://us.api.flexprice.io/v1";

if (!apiKey) {
  console.error("Set FLEXPRICE_API_KEY in .env or environment");
  process.exit(1);
}

// One meter per app. Metering problems are reported here and never fail the app's call.
const meter = createAgentMeter({
  apiKey,
  baseUrl,
  onError: (error, where) => console.error(`[metering, ${where}] ${error.message}`),
});

// Your own id for the customer in FlexPrice (its external id).
const customerId = "sample-customer";
const prompt = "Say hello in five words.";

async function main() {
  if (process.env.ANTHROPIC_API_KEY) {
    const claude = meter.wrap(new Anthropic()).withCustomer(customerId);

    const message = await claude.messages.create({
      model: "claude-haiku-5-5",
      max_tokens: 40,
      messages: [{ role: "user", content: prompt }],
    });
    console.log("Anthropic:", message.content[0]?.type === "text" ? message.content[0].text : "");
  }

  if (process.env.OPENAI_API_KEY) {
    const gpt = meter.wrap(new OpenAI()).withCustomer(customerId);

    // Streamed calls are metered too, with no stream_options needed.
    const stream = await gpt.chat.completions.create({
      model: "gpt-5-mini",
      messages: [{ role: "user", content: prompt }],
      stream: true,
    });
    let text = "";
    for await (const chunk of stream) text += chunk.choices[0]?.delta?.content ?? "";
    console.log("OpenAI:", text);
  }

  if (process.env.OPENROUTER_API_KEY) {
    const router = meter.wrap(new OpenRouter({ apiKey: process.env.OPENROUTER_API_KEY })).withCustomer(customerId);

    const result = await router.chat.send({
      chatRequest: { model: "openai/gpt-5-mini", messages: [{ role: "user", content: prompt }] },
    });
    console.log("OpenRouter:", result.choices[0]?.message.content);
  }
}

main()
  .catch((err) => {
    console.error(err);
    process.exitCode = 1;
  })
  // Events are sent in batches in the background; send what is waiting before exiting.
  .finally(() => meter.flush());
