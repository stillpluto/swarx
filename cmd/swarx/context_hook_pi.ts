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
    child.once("error", () => resolve());
    child.once("close", () => resolve());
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
    const truncated = event.details?.truncated;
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
        ...(typeof truncated === "boolean" ? { truncated } : {}),
      });
    } catch {
      // A collector failure must preserve the host result.
    }
  });
}
