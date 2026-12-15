import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import { once } from "node:events";
import { existsSync, readFileSync, renameSync, writeFileSync } from "node:fs";
import { join } from "node:path";
import { createInterface } from "node:readline";
import { setTimeout } from "node:timers/promises";

const toolName = "worker_search_context";
const send = (stream, message) => stream.write(JSON.stringify(message) + "\n");
const output = (message) => send(process.stdout, message);
const lines = (input) => createInterface({ input, crlfDelay: Infinity })[Symbol.asyncIterator]();

async function serveMCP() {
  assert.equal(process.env.SWARX_WORKER_TOKEN, "fixture-token");
  for await (const line of lines(process.stdin)) {
    const { id, method, params } = JSON.parse(line);
    let result;
    switch (method) {
      case "initialize":
        result = { protocolVersion: params.protocolVersion, capabilities: { tools: {} }, serverInfo: { name: "fixture", version: "1" } };
        break;
      case "notifications/initialized":
        continue;
      case "tools/list":
        result = { tools: [{ name: toolName, inputSchema: { type: "object", properties: { query: { type: "string" } } } }] };
        break;
      case "tools/call":
        assert.equal(params.name, toolName);
        assert.ok(params.arguments.query);
        assert.deepEqual(params.arguments, { query: process.env.SWARX_PI_TEST_QUERY });
        result = { content: [{ type: "text", text: process.env.SWARX_PI_TEST_RESULT }] };
        break;
      default:
        assert.fail(`unexpected MCP request ${method}`);
    }
    output({ jsonrpc: "2.0", id, result });
  }
}

async function withMCP(server, approve, run) {
  const child = spawn(server.command, server.args, {
    env: { ...process.env, ...server.env },
    stdio: ["pipe", "pipe", "inherit"],
  });
  await once(child, "spawn");
  const closed = once(child, "close");
  const replies = lines(child.stdout);
  let requestID = 0;
  const call = async (method, params) => {
    const id = ++requestID;
    send(child.stdin, { jsonrpc: "2.0", id, method, params });
    const reply = await replies.next();
    assert.ok(!reply.done, `MCP disconnected during ${method}`);
    const { id: replyID, result, error } = JSON.parse(reply.value);
    assert.equal(replyID, id);
    assert.equal(error, undefined);
    return result;
  };
  try {
    await call("initialize", { protocolVersion: "2025-06-18", capabilities: {}, clientInfo: { name: "pi-fixture", version: "1" } });
    send(child.stdin, { jsonrpc: "2.0", method: "notifications/initialized" });
    const { tools } = await call("tools/list");
    const names = tools.map((tool) => tool.name);
    return await run(names, async (name, args) => {
      assert.ok(names.includes(name), `worker MCP tools/list did not advertise ${name}`);
      await approve(name, args);
      const result = await call("tools/call", { name, arguments: args });
      assert.ok(!result.isError, `${name}: ${result.content[0].text}`);
      return result.content[0].text;
    });
  } finally {
    child.stdin.end();
    const [code] = await closed;
    assert.equal(code, 0, "temporary MCP server exited unsuccessfully");
  }
}

async function runContextE2E(dir, prompt, model, tools, call) {
  const record = (name, data) => {
    const path = join(dir, name + ".json");
    writeFileSync(path + ".tmp", JSON.stringify(data), { mode: 0o600 });
    renameSync(path + ".tmp", path);
  };
  const waitFor = async (name) => {
    const path = join(dir, name);
    const deadline = Date.now() + 15_000;
    while (!existsSync(path) && Date.now() < deadline) await setTimeout(15);
    assert.ok(existsSync(path), `test did not release the fixture at ${name}`);
  };
  record("initial", { prompt, model: model.provider + "/" + model.id, tools });
  await waitFor("search");
  const lookupPlan = join(dir, "lookups.json");
  if (existsSync(lookupPlan)) {
    const lookups = [];
    for (const query of JSON.parse(readFileSync(lookupPlan, "utf8"))) {
      const { results: hits } = JSON.parse(await call(toolName, { query }));
      assert.equal(hits.length, 1, `expected one observation for ${query}`);
      assert.ok(hits[0].id);
      const { results: pages } = JSON.parse(await call(toolName, { id: hits[0].id, offset: hits[0].offset }));
      assert.equal(pages.length, 1, `expected one page for ${query}`);
      lookups.push({ hit: hits[0], page: pages[0] });
    }
    record("context", lookups);
    await waitFor("finish");
    return "Looked up the captured evidence";
  }
  const search = JSON.parse(await call(toolName, { query: "TestStopBeforeCreate" }));
  assert.ok(search.results[0]?.id, "expected the test name to find persisted evidence");
  const expanded = JSON.parse(await call(toolName, { id: search.results[0].id, offset: 0 }));
  const miss = JSON.parse(await call(toolName, { query: "TestContextFixtureDoesNotExist" }));
  record("context", { search, expanded, miss });
  await waitFor("deliver");
  const submission = JSON.parse(await call("worker_submit_verify", {
    summary: "Checked the synthetic test ordering", sample_paths: ["README.md"],
  }));
  record("submission", submission);
  return "Reviewed the synthetic test";
}

// Emulate the Pi RPC and extension host APIs around the actual embedded bridge.
async function servePi() {
  const args = process.argv.slice(2);
  const extensions = args.flatMap((arg, i) => arg === "-e" ? [args[i + 1]] : []);
  const handlers = new Map();
  const servers = new Map();
  if (args.includes("--no-session")) {
    assert.deepEqual(extensions, []);
  } else {
    assert.equal(extensions[0], "builtin:mcp");
    assert.equal(extensions.length, 2);
    const source = readFileSync(extensions[1]);
    const bridge = await import(`data:text/javascript;base64,${source.toString("base64")}`);
    bridge.default({
      on: (event, handler) => handlers.set(event, handler),
      registerMcpServer: (name, server) => servers.set(name, server),
    });
    assert.deepEqual([...servers.keys()], ["swarx"]);
    assert.equal(servers.get("swarx").exposure, "direct");
  }

  const requests = lines(process.stdin);
  let permissionCount = 0;
  const ctx = {
    cwd: process.cwd(),
    ui: {
      notify: (message, notifyType) => output({ type: "extension_ui_request", method: "notify", message, notifyType }),
      confirm: async (title, message) => {
        const id = `fixture-permission-${++permissionCount}`;
        output({ type: "extension_ui_request", method: "confirm", id, title, message });
        const reply = JSON.parse((await requests.next()).value);
        assert.equal(reply.type, "extension_ui_response");
        assert.equal(reply.id, id);
        return reply.confirmed;
      },
    },
  };
  await handlers.get("session_start")?.({}, ctx);
  const models = [{ provider: "fixture", id: "model" }, { provider: "openrouter", id: "meta/muse-ember-1.1:free" }];
  let model = models[0];
  let toolCallCount = 0;
  for await (const line of requests) {
    const req = JSON.parse(line);
    const reply = (data) => output({ id: req.id, type: "response", command: req.type, success: true, data });
    switch (req.type) {
      case "get_state":
        reply({ model, sessionId: `pi-mcp-fixture-${process.pid}`, thinkingLevel: "off" });
        break;
      case "get_available_models":
        reply({ models });
        break;
      case "set_model":
        model = models.find(({ provider, id }) => provider === req.provider && id === req.modelId);
        assert.ok(model, `unexpected model selection: ${req.provider}, ${req.modelId}`);
        reply(model);
        break;
      case "get_available_thinking_levels":
        reply({ levels: ["off"] });
        break;
      case "prompt": {
        reply({ disposition: "started" });
        const approve = async (name, input) => {
          const blocked = await handlers.get("tool_call")({
            toolCallId: `fixture-call-${++toolCallCount}`, toolName: `mcp__swarx__${name}`, input,
          }, ctx);
          assert.equal(blocked, undefined, `${name} was blocked by the bridge`);
        };
        const text = await withMCP(servers.get("swarx"), approve, async (tools, call) => {
          if (process.env.SWARX_PI_E2E_DIR) {
            return runContextE2E(process.env.SWARX_PI_E2E_DIR, req.message, model, tools, call);
          }
          return call(toolName, { query: req.message });
        });
        output({ type: "message_end", message: { role: "assistant", stopReason: "stop", content: [{ type: "text", text }] } });
        output({ type: "agent_settled", aborted: false });
        break;
      }
      default:
        assert.fail(`unexpected Pi request ${req.type}`);
    }
  }
}

if (process.argv[2] === "--mcp-worker") {
  await serveMCP();
} else {
  await servePi();
}
