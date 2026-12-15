// Pass the generated plugin, not the original Router source.
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";

const source = readFileSync(process.argv[2]);
const { protocols } = await import("data:text/javascript;base64," + source.toString("base64"));
for (const [data, expected] of [
  [{ content: { resolution: "1080p" } }, "1080p"],
  [{ content: { resolution: "1080p" }, resolution: "720p" }, "1080p"],
  [{ resolution: 720 }, "720p"],
  [{}, undefined],
]) {
  const task = { status: "SUCCESS", data: { ...data, usage: { completion_tokens: 123 } } };
  const result = protocols.openai_video.render({}, task);
  assert.equal(result.size, expected);
  assert.equal(result.usage.completion_tokens, 123);
}
