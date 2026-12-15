// Makes two real calls through a metered OpenAI client, one not streamed and
// one streamed, and sends their usage to FlexPrice.
//
// Put these lines in agents/sdk/typescript/.env (git ignores that file):
//
//   OPENAI_API_KEY=your OpenAI key
//   FLEXPRICE_API_KEY=a FlexPrice key for a sandbox environment
//   # For India, use https://api.cloud.flexprice.io/v1 instead.
//   FLEXPRICE_BASE_URL=https://us.api.flexprice.io/v1
//
// Then, from agents/sdk/typescript:
//
//   npm run build
//   node --env-file=.env examples/openai.mjs
//
// Afterwards, find the two events in FlexPrice under Developers, Events
// debugger, for the customer "agent-sdk-test".
import OpenAI from "openai";
import { createAgentMeter } from "../dist/index.js";

for (const name of ["OPENAI_API_KEY", "FLEXPRICE_API_KEY", "FLEXPRICE_BASE_URL"]) {
  if (!process.env[name]) {
    console.error(`${name} is not set. See the top of this file.`);
    process.exit(1);
  }
}

let problems = 0;
// It reads FLEXPRICE_API_KEY and FLEXPRICE_BASE_URL from the environment.
const meter = createAgentMeter({
  debug: true, // prints each event as it is built
  onError: (error, where) => {
    problems++;
    console.error(`[problem, ${where}] ${error.message}`);
  },
});

// The client reads OPENAI_API_KEY from the environment itself.
const gpt = meter.wrap(new OpenAI()).withCustomer("agent-sdk-test").withAgent("first-real-call");

const params = {
  model: "gpt-5-mini",
  messages: [{ role: "user", content: "Say hello in five words." }],
};

// flush() runs even if a call fails, so the usage of the calls before it is not lost.
try {
  console.log("\n1. A call that is not streamed");
  const completion = await gpt.chat.completions.create(params);
  console.log(`   GPT said: ${completion.choices[0]?.message.content ?? "(no text)"}`);
  console.log(`   OpenAI's usage: ${JSON.stringify(completion.usage)}`);

  console.log("\n2. A streamed call, with no stream_options: the SDK asks for the usage itself");
  const stream = await gpt.chat.completions.create({ ...params, stream: true });
  let text = "";
  for await (const chunk of stream) text += chunk.choices[0]?.delta?.content ?? "";
  console.log(`   GPT said: ${text}`);
} finally {
  console.log("\n3. Sending the events to FlexPrice");
  await meter.flush();
}

if (problems === 0) console.log("   Done. FlexPrice accepted both events.");
else console.log(`   Done, with ${problems} problem(s) above.`);
