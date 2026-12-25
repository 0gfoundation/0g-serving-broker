// Native MiniMax H3 v2. The build step wraps submit/query/content for TeeTLS.
export const meta = {
  apiVersion: 1, key: "teetls-minimax-h3", version: "1.0.0",
  name: "MiniMax H3 v2", author: { name: "0G" },
  fetchMode: "per_task", models: ["MiniMax-H3"], protocols: ["openai_video"],
  usageSchema: { seconds: { type: "number", unit: "second", description: { en: "Output seconds" } } },
  usageExamples: [{ label: "5s", facts: { seconds: 5 } }]
};

function headers(ctx) {
  return { Authorization: "Bearer " + ctx.apiKey, "Content-Type": "application/json" };
}

function duration(req) {
  const seconds = Number(req.seconds || req.duration || 4);
  if (!Number.isInteger(seconds) || seconds < 4 || seconds > 15) throw new Error("invalid H3 duration");
  return seconds;
}

function decode(ctx) {
  const req = {};
  if (ctx.body.kind === "json") Object.assign(req, ctx.body.value);
  else {
    for (const name of Object.keys(ctx.body.fields || {})) {
      const values = ctx.body.fields[name];
      if (values.length !== 1) throw new Error("duplicate field " + name);
      req[name] = values[0];
    }
    if ((ctx.body.files || []).length) throw new Error("use an image URL in input_reference");
  }
  if (typeof req.metadata === "string") req.metadata = JSON.parse(req.metadata);
  const metadata = req.metadata || {};
  const content = (metadata.content || []).slice();
  if (metadata.first_frame_file_id) content.push({type:"image_url",image_url:{url:"mm_file://" + metadata.first_frame_file_id},role:"first_frame"});
  if (req.prompt) content.push({type: "text", text: req.prompt});
  const reference = req.input_reference || req.image;
  if (reference) {
    const url = typeof reference === "string" ? reference : reference.image_url;
    if (typeof url !== "string" || !url) throw new Error("invalid image reference");
    content.push({type: "image_url", image_url: {url}, role: "first_frame"});
  }
  if (!content.length) throw new Error("missing video input");
  const body = {model: "MiniMax-H3", resolution: metadata.resolution || "2K", duration: duration(req), content};
  if (metadata.ratio) body.ratio = metadata.ratio;
  else if (!content.some(item => item.type === "image_url")) {
    const ratios = {"1280x720":"16:9","1920x1080":"16:9","720x1280":"9:16","1080x1920":"9:16","1024x1024":"1:1"};
    body.ratio = ratios[req.size] || "16:9";
  }
  return {kind:"submit",model:ctx.model,action:"video",requestBody:body};
}

export function buildSubmitRequest(ctx) {
  return {url:ctx.baseUrl + "/v2/video_generation",method:"POST",headers:headers(ctx),body:ctx.requestBody};
}
export function parseSubmitResponse(ctx, resp) {
  const body = resp.body || {};
  if (!body.task_id || (body.base_resp && Number(body.base_resp.status_code))) throw new Error("MiniMax submission failed");
  return {taskId:String(body.task_id),taskData:body};
}
export function buildQueryRequest(ctx) {
  return {url:ctx.baseUrl + "/v2/query/video_generation/" + encodeURIComponent(ctx.taskId),method:"GET",headers:headers(ctx)};
}
export function parseTaskResult(ctx, body) {
  const task = body.task || {};
  if (task.status === "succeeded" && task.content && task.content.url) return {status:"SUCCESS",url:task.content.url,progress:"100%"};
  if (["failed","cancelled","canceled","expired"].includes(task.status)) return {status:"FAILURE",reason:task.status};
  if (task.status === "queued") return {status:"QUEUED"};
  return {status: task.status === "running" ? "IN_PROGRESS" : "UNKNOWN"};
}
export function extractUsage(ctx) {
  if (ctx.usagePurpose === "billing_ratios") return null;
  return {seconds:duration(ctx.requestBody)};
}
export function extractUsageOnComplete(ctx, result, data) {
  const seconds = Number((data.task || {}).duration);
  return seconds > 0 ? {seconds} : null;
}
export function listArtifacts(task) {
  return task.status === "SUCCESS" ? [{key:"video",type:"video"}] : [];
}
export function buildContentRequest(ctx) {
  if (ctx.artifactKey !== "video") throw new Error("artifact_not_found");
  return {url:ctx.data.task.content.url,method:ctx.clientRequest.method,credentialless:true};
}
export const protocols = {
  openai_video: {
    decodeRequest: decode,
    render: function (ctx, task) {
      const states = {SUCCESS:"completed",FAILURE:"failed",IN_PROGRESS:"in_progress"};
      const out = {id:task.task_id,object:"video",status:states[task.status] || "queued",model:"MiniMax-H3",created_at:task.created_at};
      if (task.status === "FAILURE") out.error = {code:"task_failed",message:task.fail_reason || "video failed"};
      return out;
    }
  }
};
