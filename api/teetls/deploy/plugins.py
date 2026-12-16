"""Build instrumented rc.45 drivers from the existing Router plugin sources."""
import argparse
import json
import re
from pathlib import Path

VIDEO = ("tokenhub-vidu", "tokenhub-minimax-video", "tokenhub-pixverse",
         "bailian-video", "byteplus-seedance")
SYNC = ("bailian-tts", "tokenhub-tts", "tokenhub-hy-image")


def replace_once(source, old, new):
    if source.count(old) != 1:
        raise ValueError(f"unexpected plugin interface near {old!r}")
    return source.replace(old, new, 1)


SUBMIT = """
export function buildSubmitRequest(ctx) {
  const request = originalSubmit(ctx);
  const headers = ctx.requestHeaders || {};
  const attempt = /^application[/]json; zg-attempt=([a-f0-9]{32})$/.exec(headers.Accept || "");
  if (!attempt) throw new Error("missing TeeTLS attempt");
  request.headers["X-0G-Proof-Request-Id"] = attempt[1];
  request.headers.Accept = "application/json";
  if (ctx.publicTaskId) request.headers["X-0G-Public-Task-Id"] = ctx.publicTaskId;
  return request;
}
"""

VIDEO_QUERY = """
export function buildQueryRequest(ctx) {
  const request = originalQuery(ctx);
  request.headers["X-0G-Public-Task-Id"] = ctx.publicTaskId;
  return request;
}
"""
VIDEO_HOOKS = VIDEO_QUERY + """export function buildContentRequest(ctx) {
  const request = originalContent(ctx);
  const id = ctx.publicTaskId || ctx.taskId;
  if (!id || (ctx.artifactKey !== "video" && ctx.artifactKey !== "last_frame")) throw new Error("artifact_not_found");
  request.url = ctx.baseUrl.replace(/[/]+$/, "") + (ctx.artifactKey === "video" ? "/asset" : "/last_frame");
  request.credentialless = false;
  request.headers = { "X-0G-Public-Task-Id": id };
  return request;
}

function renderMeteredVideo(out, task) {
  if (task.status !== "SUCCESS") return out;
  const data = task.data || {};
  const inner = data.task || {};
  const usage = data.usage || inner.usage || {};
  const tokens = Number((data.tokenhub_usage || {}).total_tokens || usage.completion_tokens || usage.total_tokens);
  if (Number.isFinite(tokens) && tokens > 0) out.usage = { completion_tokens: tokens };
  const duration = Number(usage.total_seconds || usage.output_seconds || usage.output_video_duration || usage.duration || inner.duration || data.duration ||
      (data.frames && (data.fps || data.framespersecond) ? data.frames / (data.fps || data.framespersecond) : 0));
  const tier = data.resolution || inner.resolution || usage.SR || (data.output || {}).resolution;
  if (tier) out.size = String(tier) + (/^[0-9]+$/.test(String(tier)) ? "p" : "");
  const input = Number(usage.input_video_duration || 0);
  if (duration > 0 && input >= 0 && Number.isFinite(duration + input)) out.seconds = duration + input;
  return out;
}
"""


def instrument(source, name):
    match = re.search(r'version: "([0-9]+[.][0-9]+[.][0-9]+)([^"]*)"', source)
    if not match:
        raise ValueError("unknown plugin version")
    version = match.group(1) + (match.group(2) or "-0g") + (".teetls.3" if name == "byteplus-seedance" else ".teetls.2")
    source = replace_once(source, match.group(0), f'version: "{version}"')
    source = replace_once(source, "export function buildSubmitRequest(ctx)", "function originalSubmit(ctx)")
    source += SUBMIT
    if name == "openai-video":
        source = replace_once(source, "export function buildQueryRequest(ctx)", "function originalQuery(ctx)")
        return source + VIDEO_QUERY
    if name in SYNC:
        return source
    source = replace_once(source, "export function buildQueryRequest(ctx)", "function originalQuery(ctx)")
    source = replace_once(source, "export function buildContentRequest(ctx)", "function originalContent(ctx)")
    if name == "bailian-video":
        source = replace_once(source, 'const AUTO_SECONDS = -1;', """
// Legacy DashScope models use their registered wire ID for text-to-video.
for (const wire of ["happyhorse-1.0", "happyhorse-1.0-t2v", "happyhorse-1.1-t2v"]) {
  MODELS[wire] = Object.assign({}, MODELS["happyhorse-1.1"], {
    roles: {}, upstream: function () { return wire; }
  });
}
const AUTO_SECONDS = -1;""")
    if name == "byteplus-seedance":
        source = replace_once(source,
            'const SERVED_VIDEO_MODELS = { "doubao-seedance-2-5-260628": VIDEO_MODELS["doubao-seedance-2-5-260628"] };',
            'const SERVED_VIDEO_MODELS = Object.fromEntries(Object.entries(VIDEO_MODELS).filter(([id]) => id.startsWith("doubao-seedance-2-")));')
        source = replace_once(source, "return legacyRenderers.openai_video(task);",
                              "return renderMeteredVideo(legacyRenderers.openai_video(task), task);")
    else:
        start = source.index("render: function (ctx, task)")
        source = source[:start] + replace_once(source[start:], "return out;", "return renderMeteredVideo(out, task);")
    hooks = VIDEO_HOOKS
    if name == "byteplus-seedance":
        # Match extractUsageOnComplete in the upstream Seedance driver.
        hooks = replace_once(hooks, "const tier = data.resolution",
                             "const tier = (data.content || {}).resolution || data.resolution")
    return source + hooks


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("plugins", type=Path)
    parser.add_argument("output", type=Path)
    parser.add_argument("--openai-video-model", action="append", default=[])
    args = parser.parse_args()
    if args.plugins.resolve() == args.output.resolve():
        parser.error("use a separate output directory")
    sources = {name: instrument((args.plugins / (name + ".js")).read_text(), name)
               for name in VIDEO + SYNC}
    native = Path(__file__).with_name("minimax-h3.js")
    sources["minimax-h3"] = instrument(native.read_text(), "minimax-h3")
    if args.openai_video_model:
        models = args.openai_video_model
        if len(set(models)) != len(models) or any(not re.fullmatch(r"[a-zA-Z0-9][a-zA-Z0-9._/-]*", m) for m in models):
            parser.error("expected distinct explicit video model IDs")
        source = native.with_name("openai-video.js").read_text()
        source = replace_once(source, '["configured-video-model"]', json.dumps(models))
        sources["openai-video"] = instrument(source, "openai-video")
    args.output.mkdir(parents=True, exist_ok=True)
    for name, source in sources.items():
        (args.output / (name + ".js")).write_text(source)


if __name__ == "__main__":
    main()
