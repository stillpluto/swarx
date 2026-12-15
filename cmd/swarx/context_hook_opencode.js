import { spawn } from "node:child_process";

const binary = __SWARX_BINARY__;
const maxHookBytes = 8 * 1024 * 1024;

function send(event) {
  const payload = JSON.stringify(event);
  if (Buffer.byteLength(payload) > maxHookBytes) return;
  return new Promise((resolve) => {
    const child = spawn(binary, ["context", "ingest", "--host", "opencode"], {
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

export const SwarxContext = async ({ directory }) => ({
  "shell.env": async (input, out) => {
    if (!process.env.SWARX_WORKER_TOKEN && input.sessionID) {
      out.env.SWARX_OPENCODE_SESSION_ID = input.sessionID;
    }
  },
  "tool.execute.after": async (input, out) => {
    if (process.env.SWARX_WORKER_TOKEN || !input.sessionID || !input.callID || !input.tool ||
        /^(?:task|agent|subagent|dispatch|todowrite|question)$/i.test(input.tool)) return;
    if (typeof out.output !== "string" || !out.output || out.output.length > maxHookBytes) return;
    const args = input.args ?? {};
    const written = /^(?:write|write_file|edit|edit_file|patch|apply_patch|multiedit)$/i.test(input.tool);
    const path = args.path ?? args.filePath ?? args.file_path;
    const toolInput = written ? (typeof path === "string" ? { path } : {}) : args;
    const { exit, truncated } = out.metadata ?? {};
    try {
      await send({
        hook_event_name: "PostToolUse",
        session_id: input.sessionID,
        tool_use_id: input.callID,
        tool_name: input.tool,
        tool_input: toolInput,
        tool_response: out.output,
        cwd: directory,
        ...(Number.isInteger(exit) ? { exit_code: exit } : {}),
        ...(typeof truncated === "boolean" ? { truncated } : {}),
      });
    } catch {
      // A collector failure must preserve the host result.
    }
  },
});
