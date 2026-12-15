// Makes two real calls through a metered OpenRouter client, one not streamed
// and one streamed, and sends their usage, with OpenRouter's cost, to FlexPrice.
//
// Put these lines in agents/sdk/typescript/.env (git ignores that file):
//
//   OPENROUTER_API_KEY=your OpenRouter key
//   FLEXPRICE_API_KEY=a FlexPrice key for a sandbox environment
//   # For India, use https://api.cloud.flexprice.io/v1 instead.
//   FLEXPRICE_BASE_URL=https://us.api.flexprice.io/v1
//
// Then, from agents/sdk/typescript:
//
//   npm run build
//   node --env-file=.env examples/openrouter.mjs
//
// Afterwards, find the two events in FlexPrice under Developers, Events
// debugger, for the customer "agent-sdk-test".
import { OpenRouter } from "@openrouter/sdk";
import { createAgentMeter } from "../dist/index.js";

for (const name of ["OPENROUTER_API_KEY", "FLEXPRICE_API_KEY", "FLEXPRICE_BASE_URL"]) {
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

const router = meter
  .wrap(new OpenRouter({ apiKey: process.env.OPENROUTER_API_KEY }))
  .withCustomer("agent-sdk-test")
  .withAgent("first-real-call");

const chatRequest = {
  model: "openai/gpt-5-mini",
  messages: [{ role: "user", content: "Say hello in five words." }],
};

// flush() runs even if a call fails, so the usage of the calls before it is not lost.
try {
  console.log("\n1. A call that is not streamed");
  const result = await router.chat.send({ chatRequest });
  console.log(`   The model said: ${result.choices[0]?.message.content ?? "(no text)"}`);
  console.log(`   OpenRouter's usage: ${JSON.stringify(result.usage)}`);

  console.log("\n2. A streamed call");
  const stream = await router.chat.send({ chatRequest: { ...chatRequest, stream: true } });
  let text = "";
  for await (const chunk of stream) text += chunk.choices[0]?.delta?.content ?? "";
  console.log(`   The model said: ${text}`);
} finally {
  console.log("\n3. Sending the events to FlexPrice");
  await meter.flush();
}

if (problems === 0) console.log("   Done. FlexPrice accepted both events.");
else console.log(`   Done, with ${problems} problem(s) above.`);
