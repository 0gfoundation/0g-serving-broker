// Built with an explicit model list. Shell normalizes multipart to JSON.
export const meta = {
  apiVersion: 1, key: "teetls-openai-video", version: "1.0.0",
  name: "OpenAI-compatible video", author: { name: "0G" },
  fetchMode: "per_task", models: ["configured-video-model"], protocols: ["openai_video"],
  usageSchema: {seconds:{type:"number",unit:"second",description:{en:"Video duration"}}},
  usageExamples: [{label:"4s",facts:{seconds:4}}]
};

function headers(ctx) {
  return {Authorization:"Bearer " + ctx.apiKey, "Content-Type":"application/json"};
}
function seconds(n) {
  const value = Number(n);
  if (!Number.isSafeInteger(value) || value <= 0) throw new Error("positive seconds required");
  return value;
}
function decode(ctx) {
  if (ctx.body.kind !== "json") throw new Error("JSON video request required");
  const input = ctx.body.value;
  const body = {model:ctx.upstreamModel || ctx.model, seconds:String(seconds(input.seconds))};
  for (const key of ["prompt","size","metadata","input_reference"]) {
    if (input[key] !== undefined) body[key] = input[key];
  }
  return {kind:"submit",model:ctx.model,action:"video",requestBody:body};
}
export function buildSubmitRequest(ctx) {
  return {url:ctx.baseUrl + "/videos",method:"POST",headers:headers(ctx),body:ctx.requestBody};
}
export function parseSubmitResponse(ctx, resp) {
  const data = resp.body;
  if (!data || !data.id || !["queued","in_progress"].includes(data.status)) throw new Error("video rejected");
  return {taskId:data.id,taskData:data};
}
export function buildQueryRequest(ctx) {
  return {url:ctx.baseUrl + "/videos/" + encodeURIComponent(ctx.taskId),method:"GET",headers:headers(ctx)};
}
export function parseTaskResult(ctx, data) {
  if (data.status === "completed") return {status:"SUCCESS",progress:"100%"};
  if (data.status === "queued") return {status:"QUEUED"};
  if (data.status === "in_progress") return {status:"IN_PROGRESS"};
  return {status:"FAILURE",reason:"video failed"};
}
export function extractUsage(ctx) {
  if (ctx.usagePurpose === "billing_ratios") return null;
  return {seconds:seconds(ctx.requestBody.seconds)};
}
export function extractUsageOnComplete(ctx, result, data) {
  return data.seconds == null ? null : {seconds:seconds(data.seconds)};
}
// The Broker provides downloads through its authenticated socket only.
export function listArtifacts(task) {
  return task.status === "SUCCESS" ? [{key:"video",type:"video"}] : [];
}
export function buildContentRequest(ctx) {
  throw new Error("download through the broker");
}
export const protocols = {
  openai_video: {
    decodeRequest:decode,
    render: function (ctx, task) {
      const states = {SUCCESS:"completed",FAILURE:"failed",IN_PROGRESS:"in_progress"};
      const out = {id:task.task_id, object:"video", status:states[task.status] || "queued",
                   model:ctx.model || task.model, created_at:task.created_at};
      if (task.status === "FAILURE") out.error = {code:"task_failed",message:"video failed"};
      if (task.status === "SUCCESS") {
        const data = task.data || {};
        if (data.seconds != null) out.seconds = seconds(data.seconds);
        if (typeof data.size === "string") out.size = data.size;
      }
      return out;
    }
  }
};
