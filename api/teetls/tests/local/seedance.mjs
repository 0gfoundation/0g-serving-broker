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

// Check defaults against the actual generated driver used by New API.
import { dirname, join } from "node:path";
const bailian = await import("data:text/javascript;base64," + readFileSync(join(dirname(process.argv[2]),"bailian-video.js")).toString("base64"));
const model = "happyhorse-1.1";
const {requestBody} = bailian.protocols.openai_video.decodeRequest({model,body:{kind:"json",value:{model,prompt:"test"}}});
const {body} = bailian.buildSubmitRequest({model,requestBody,requestHeaders:{Accept:"application/json; zg-attempt="+"0".repeat(32)}});
assert.equal(body.parameters.duration, 5);
assert.equal(body.parameters.resolution, "1080P");
