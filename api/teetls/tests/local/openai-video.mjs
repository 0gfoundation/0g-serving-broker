import assert from "node:assert/strict";
import {readFileSync} from "node:fs";

const source = readFileSync(process.argv[2]);
const plugin = await import("data:text/javascript;base64," + source.toString("base64"));
const protocol = plugin.protocols.openai_video;
const model = plugin.meta.models[0];
const ctx = {model, apiKey:"test-only", baseUrl:"http://egress:8080/studio",
  publicTaskId:"task_" + "a".repeat(32), taskId:"job_42",
  body:{kind:"json",value:{model,seconds:4,prompt:"paper square",input_reference:{image_url:"https://example.invalid/frame.png"}}},
  requestHeaders:{Accept:"application/json; zg-attempt=" + "b".repeat(32)}};
ctx.requestBody = protocol.decodeRequest(ctx).requestBody;
const submit = plugin.buildSubmitRequest(ctx);
assert.deepEqual(submit.body.input_reference,ctx.body.value.input_reference);
assert.equal(submit.url,ctx.baseUrl + "/videos");
assert.equal(submit.headers["X-0G-Proof-Request-Id"],"b".repeat(32));
assert.equal(submit.headers["X-0G-Public-Task-Id"],ctx.publicTaskId);
assert.throws(()=>plugin.buildSubmitRequest({...ctx,requestHeaders:{}}));
assert.equal(plugin.parseSubmitResponse(ctx,{body:{id:ctx.taskId,status:"queued"}}).taskId,ctx.taskId);
const query=plugin.buildQueryRequest(ctx);
assert.equal(query.url,ctx.baseUrl + "/videos/job_42");
assert.equal(query.headers["X-0G-Public-Task-Id"],ctx.publicTaskId);
const data={id:ctx.taskId,status:"completed",seconds:"5",size:"480P",url:"https://example.invalid/"};
const result=plugin.parseTaskResult(ctx,data);
assert.equal(result.status,"SUCCESS");
assert.deepEqual(plugin.extractUsage(ctx),{seconds:4});
assert.deepEqual(plugin.extractUsageOnComplete(ctx,result,data),{seconds:5});
const out=protocol.render(ctx,{status:"SUCCESS",task_id:ctx.publicTaskId,data});
assert.equal(out.id,ctx.publicTaskId);
assert.equal(out.seconds,5);
assert.equal(out.url,undefined);
assert.throws(()=>plugin.buildContentRequest(ctx));
assert.equal(plugin.parseTaskResult(ctx,{status:"failed"}).status,"FAILURE");
