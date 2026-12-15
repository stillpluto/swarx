import { spawn } from "node:child_process";

const binary = __SWARX_BINARY__;
const maxHookBytes = 8 * 1024 * 1024;

function send(event) {
  const payload = JSON.stringify(event);
  if (Buffer.byteLength(payload) > maxHookBytes) return;
  return new Promise((resolve) => {
    const child = spawn(binary, ["context", "ingest", "--host", "pi"], {
      stdio: ["pipe", "ignore", "ignore"],
      timeout: 1200,
      killSignal: "SIGKILL",
    });
    child.once("error", () => resolve(undefined));
    child.once("close", () => resolve(undefined));
    child.stdin.on("error", () => {});
    child.stdin.end(payload);
  });
}

export default function swarxContext(pi) {
  pi.on("tool_result", async (event, ctx) => {
    if (process.env.SWARX_WORKER_TOKEN || event.parentToolCallId) return;
    const name = event.toolName;
    const session = ctx.sessionManager.getSessionId();
    if (!session || !event.toolCallId || !name ||
        /^(?:task|agent|subagent|dispatch|todowrite|question)$/i.test(name)) return;

    let output = "";
    for (const block of event.content ?? []) {
      if (block.type !== "text" || typeof block.text !== "string") continue;
      if (output.length + block.text.length > maxHookBytes) return;
      output += (output ? "\n" : "") + block.text;
    }
    if (!output) return;
    const written = /^(?:write|write_file|edit|edit_file|patch|apply_patch|multiedit)$/i.test(name);
    if (written && !event.isError) return;
    const input = event.input ?? {};
    const path = input.path ?? input.filePath ?? input.file_path;
    const toolInput = written ? (typeof path === "string" ? { path } : {}) : input;
    const clip = event.details?.truncation;
    const truncated = clip?.truncated ?? event.details?.truncated;
    const shell = name === "bash" || name === "powershell";
    const result = shell ? event.structuredContent : undefined;
    let structured;
    // Pi renders only a tail, but exposes a separate bounded shell result.
    // Don't read temporary paths or replace text changed by earlier handlers.
    if (shell && truncated === true && typeof clip?.content === "string" &&
        clip.content && output.startsWith(clip.content)) {
      const footer = output.slice(clip.content.length);
      if (!footer || /^\n\n\[Showing [^\n]*\](?:\n\nCommand exited with code -?\d+)?$/.test(footer)) {
        output = clip.content;
        if (result?.truncated === false && typeof result.output === "string" &&
            Number.isSafeInteger(result.exit_code) && clip.totalBytes <= 1024 * 1024 &&
            Buffer.byteLength(result.output) === clip.totalBytes) {
          structured = { text: result.output, bytes: clip.totalBytes };
        }
      }
    }
    try {
      await send({
        hook_event_name: "PostToolUse",
        session_id: session,
        tool_use_id: event.toolCallId,
        tool_name: name,
        tool_input: toolInput,
        tool_response: output,
        cwd: ctx.cwd,
        ...(event.isError ? { is_error: true } : {}),
        ...(Number.isSafeInteger(result?.exit_code) ? { exit_code: result.exit_code } : {}),
        ...(structured ? { structured_output: structured } : {}),
        ...(typeof truncated === "boolean" ? { truncated } : {}),
      });
    } catch {
      // A collector failure must preserve the host result.
    }
  });
}
