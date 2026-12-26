// The official TypeScript SDKs, pointed at Switchyard. Every test runs against a
// provider that speaks the SDK's own API and against one that speaks the other,
// and expects the same. The providers are pretended ones.

import assert from "node:assert/strict";
import { spawn, type ChildProcess } from "node:child_process";
import { createInterface } from "node:readline";
import { after, before, describe, test } from "node:test";
import Anthropic from "@anthropic-ai/sdk";
import { zodOutputFormat } from "@anthropic-ai/sdk/helpers/zod";
import OpenAI from "openai";
import { zodResponseFormat } from "openai/helpers/zod";
import { z } from "zod";

const Place = z.object({ city: z.string(), visitors: z.number().int() });
const schema = { type: "object" as const, properties: { city: { type: "string" } }, required: ["city"], additionalProperties: false };

let stage: ChildProcess;
let claude: Anthropic;
let oai: OpenAI;

before(async () => {
  stage = spawn("go", ["run", "./sdk/stage"], { cwd: new URL("../..", import.meta.url), stdio: ["pipe", "pipe", "inherit"] });
  assert.ok(stage.stdout);
  for await (const line of createInterface({ input: stage.stdout })) {
    const { url, key } = JSON.parse(line) as { url: string; key: string };
    claude = new Anthropic({ baseURL: url, apiKey: key, maxRetries: 0 });
    oai = new OpenAI({ baseURL: url + "/v1", apiKey: key, maxRetries: 0 });
    return;
  }
  throw new Error("the stage did not start");
});

after(() => stage.stdin?.end());

/** Counts the words of a pretended answer and checks that none is missing. */
function words(text: string): number {
  const list = text.trim().split(" ");
  list.forEach((w, i) => assert.equal(w.split(".").at(-1), String(i)));
  return list.length;
}

for (const route of ["anthropic", "openai"]) {
  describe(`Anthropic SDK, provider with the ${route} API`, () => {
    test("streams", async () => {
      const stream = claude.messages.stream({ model: route, max_tokens: 50, messages: [{ role: "user", content: "hello" }] });
      let text = "";
      stream.on("text", (t) => (text += t));
      const message = await stream.finalMessage();
      assert.equal(words(text), 12);
      assert.equal(message.stop_reason, "end_turn");
      assert.equal(message.usage.output_tokens, 12);
      assert.ok(message.usage.input_tokens > 0);
    });

    test("calls tools", async () => {
      const tools = [{ name: "weather", description: "Tells the weather", input_schema: schema }];
      const question: Anthropic.MessageParam = { role: "user", content: "weather?" };
      const first = await claude.messages.stream({ model: route, max_tokens: 50, tools, messages: [question] }).finalMessage();
      const call = first.content.at(-1);
      assert.ok(call?.type === "tool_use");
      assert.deepEqual(call.input, { city: "Zürich" });
      const second = await claude.messages.create({
        model: route, max_tokens: 50, tools,
        messages: [question, { role: "assistant", content: first.content }, { role: "user", content: [{ type: "tool_result", tool_use_id: call.id, content: "rain" }] }],
      });
      assert.equal(second.stop_reason, "end_turn");
    });

    test("parses structured output", async () => {
      const message = await claude.messages.parse({
        model: route, max_tokens: 50, output_config: { format: zodOutputFormat(Place) }, messages: [{ role: "user", content: "x" }],
      });
      assert.deepEqual(message.parsed_output, { city: "Zürich", visitors: 7 });
    });

    test("reports an error in the middle of a stream", async () => {
      const stream = claude.messages.stream({ model: route, max_tokens: 50, messages: [{ role: "user", content: "break in the middle" }] });
      await assert.rejects(stream.finalMessage(), /overloaded/i);
    });

    test("can stop in the middle", async () => {
      const stream = await claude.messages.create({ model: route, max_tokens: 50, stream: true, messages: [{ role: "user", content: "hello" }] });
      for await (const event of stream) if (event.type === "content_block_delta") break;
    });
  });

  describe(`OpenAI SDK, provider with the ${route} API`, () => {
    test("streams", async () => {
      const stream = oai.chat.completions.stream({ model: route, stream_options: { include_usage: true }, messages: [{ role: "user", content: "hello" }] });
      const done = await stream.finalChatCompletion();
      assert.equal(words(done.choices[0]?.message.content ?? ""), 12);
      assert.equal(done.usage?.completion_tokens, 12);
    });

    test("runs tools by itself", async () => {
      const asked: string[] = [];
      const runner = oai.chat.completions.runTools({
        model: route, stream: true, messages: [{ role: "user", content: "weather?" }],
        tools: [{
          type: "function",
          function: {
            name: "weather", description: "Tells the weather", parameters: schema,
            parse: (s: string) => JSON.parse(s) as { city: string },
            function: ({ city }: { city: string }) => { asked.push(city); return "rain"; },
          },
        }],
      });
      assert.equal(words((await runner.finalContent()) ?? ""), 12);
      assert.deepEqual(asked, ["Zürich"]);
    });

    test("parses structured output", async () => {
      const done = await oai.chat.completions.parse({ model: route, response_format: zodResponseFormat(Place, "place"), messages: [{ role: "user", content: "x" }] });
      assert.deepEqual(done.choices[0]?.message.parsed, { city: "Zürich", visitors: 7 });
    });

    test("reports an error in the middle of a stream", async () => {
      const stream = await oai.chat.completions.create({ model: route, stream: true, messages: [{ role: "user", content: "break in the middle" }] });
      let text = "";
      await assert.rejects(async () => {
        for await (const chunk of stream) text += chunk.choices[0]?.delta.content ?? "";
      }, OpenAI.APIError);
      const n = words(text);
      assert.ok(n > 0 && n < 12);
    });
  });
}

test("errors have the right type", async () => {
  const messages = [{ role: "user" as const, content: "x" }];
  await assert.rejects(oai.chat.completions.create({ model: "anthropic", seed: 1, messages }), OpenAI.BadRequestError);
  await assert.rejects(oai.chat.completions.create({ model: "nothing", messages }), OpenAI.NotFoundError);
  await assert.rejects(new Anthropic({ baseURL: claude.baseURL, apiKey: "wrong", maxRetries: 0 }).messages.create({ model: "openai", max_tokens: 5, messages }), Anthropic.AuthenticationError);
});
