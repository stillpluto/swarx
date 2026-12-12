"use strict";

const $ = selector => document.querySelector(selector);
const taskStatus = {
  active: "进行中", waiting_confirmation: "待确认", waiting_merge: "待合并",
  completed: "已完成", failed: "已失败", cancelled: "已取消"
};
const memberStatus = {
  starting: "启动中", running: "执行中", idle: "空闲", waiting_permission: "等待授权",
  waiting_clarification: "等待答复", failed: "失败", quota_exhausted: "额度耗尽",
  stopped: "已停止", completed: "已完成"
};
const roles = { fixer: "实现", verifier: "验证", general: "协作" };
const eventTypes = {
  brief: "任务说明", assignment: "分派", progress: "进展", submit_verify: "送验",
  integration_snapshot: "集成快照", verify_pass: "验证通过", verify_fail: "验证失败",
  review_pass: "审查通过", review_fail: "审查未通过", task_completed: "完成",
  task_reopened: "任务重开", clarification: "提问", reply: "答复", escalation: "请求介入", monitor_ping: "状态探测"
};
const evidenceKinds = new Set(["submit_verify", "integration_snapshot", "verify_pass", "verify_fail", "review_pass", "review_fail"]);
const clients = new Map([["codex", "Codex"], ["agy", "Antigravity"], ["claude", "Claude Code"]]);
const activityTypes = {
  message_chunk: "生成回复", thought_chunk: "思考", tool_call: "调用工具", tool_result: "工具返回",
  status: "状态更新", diff: "更新改动", error: "发生错误"
};
const app = window.swarxApp;
const appMode = Boolean(app) || document.documentElement.hasAttribute("data-swarx-app");

let detail;
let selected = "";
let evidenceOnly = false;

// Data from the agent and the workspace is always rendered as text.
function el(tag, className, ...children) {
  const node = document.createElement(tag);
  node.className = className;
  node.append(...children);
  return node;
}

function icon(id) {
  const svg = document.createElementNS("http://www.w3.org/2000/svg", "svg");
  const use = document.createElementNS(svg.namespaceURI, "use");
  use.setAttribute("href", "#" + id);
  svg.setAttribute("aria-hidden", "true");
  svg.append(use);
  return svg;
}

function timestamp(value) {
  const date = new Date(value);
  if (!(date.getTime() > 0)) return "";
  const today = date.toDateString() === new Date().toDateString();
  const options = { hour: "2-digit", minute: "2-digit", hour12: false };
  if (!today) Object.assign(options, { month: "numeric", day: "numeric" });
  const time = el("time", "", date.toLocaleString("zh-CN", options));
  time.dateTime = date.toISOString();
  time.title = date.toLocaleString("zh-CN");
  return time;
}

function member(id) {
  return detail.workers.find(w => w.id === id || w.name === id);
}

function recipientName(id) {
  return id.trim().replace(/^@/, "");
}

function nameOf(id) {
  if (id === "lead") return clients.get(detail.task.lead_agent) || detail.task.lead_agent || "负责人";
  if (id === "user") return "你";
  if (id === "monitor") return "监控";
  if (id === "all") return "全员";
  return member(id)?.name || id;
}

function color(id) {
  if (id === "lead") return "orange";
  const i = detail.workers.indexOf(member(id));
  return i < 0 ? "neutral" : ["blue", "teal", "violet", "gold"][i % 4];
}

function showAttention() {
  const box = $("#attention");
  const requests = detail.pending_permissions.map(p => nameOf(p.worker_id) + " · " + p.tool_name);
  box.hidden = requests.length === 0;
  box.replaceChildren(icon("warning"), el("p", "", "待授权  " + requests.join("、") + "（在对话中处理）"));
}

function renderTeam() {
  const { workers, task } = detail;
  $(".team").classList.toggle("solo", !workers.length);
  $("#round").textContent = task.round > 1 ? "第 " + task.round + " 轮" : "";
  $("#lead").replaceChildren(icon("avatar"), el("b", "", nameOf("lead")), el("span", "", "负责人"));
  const tree = $("#members");
  tree.classList.toggle("many", workers.length > 3);
  const nodes = workers.map(worker => {
    const status = worker.waiting_on ? "等待 " + nameOf(worker.waiting_on) : memberStatus[worker.status] || worker.status;
    const button = el("button", "member " + color(worker.id),
      icon("avatar"), el("b", "", worker.name), el("span", "status " + worker.status, status));
    button.dataset.worker = worker.id;
    button.title = "查看 " + worker.name + " 的动态";
    button.onclick = () => selectMember(selected === worker.id ? "" : worker.id);
    return button;
  });
  const focused = document.activeElement?.dataset.worker;
  tree.replaceChildren(...nodes);
  if (focused) nodes.find(n => n.dataset.worker === focused)?.focus({ preventScroll: true });
}

function selectMember(id, updateFeed = true) {
  selected = id;
  const worker = member(id);
  for (const node of $("#members").children) {
    if (node.dataset.worker) node.setAttribute("aria-pressed", node.dataset.worker === selected);
  }
  $("#selection").hidden = !worker;
  $("#activity-title").textContent = worker ? "本轮动态" : "动态";
  if (worker) {
    const info = $("#member-detail");
    const profile = [roles[worker.role], worker.driver, worker.model].filter(Boolean);
    info.replaceChildren(el("strong", "", [worker.name, ...profile].join(" · ")));
    if (worker.assignment) info.append(el("p", "", worker.assignment));
    if (worker.branch_name) info.append(el("code", "", worker.branch_name));
    if (worker.unverified_submit_sha) {
      info.append(el("p", "", "待验证 ", el("code", "", worker.unverified_submit_sha),
        worker.assigned_verifier_name ? " · " + worker.assigned_verifier_name : ""));
    }
    if (worker.verified_sha) info.append(el("p", "", "已验证 ", el("code", "", worker.verified_sha)));
    const activity = worker.last_activity;
    const activityTime = activity?.timestamp || worker.last_activity_at;
    if (activityTime) {
      const label = [activityTypes[activity?.kind], activity?.tool_name].filter(Boolean).join(" · ");
      info.append(el("p", "muted", label || "最近活动", " ", timestamp(activityTime)));
    }
  }
  if (updateFeed) renderFeed();
}

const expanded = new Set();

function message(body, key, title) {
  const text = el("p", "text", body);
  if (!title && body.length <= 80 && body.split("\n").length <= 3) return text;
  const preview = title || Array.from(body.trim().split("\n")[0]).slice(0, 36).join("") + "…";
  const summary = el("summary", "", el("span", "preview", preview), el("span", "collapse", "收起"));
  const fold = el("details", "", summary, text);
  fold.open = expanded.has(key);
  fold.ontoggle = () => {
    if (!fold.isConnected) return;
    if (fold.open) expanded.add(key);
    else expanded.delete(key);
  };
  return fold;
}

function renderPost(post) {
  const name = nameOf(post.author_id);
  const label = el("div", "post-label", el("b", "", name));
  if (post.recipients.length && post.kind !== "task_completed") {
    label.append(el("span", "muted", "→ " + post.recipients.map(recipientName).map(nameOf).join("、")));
  }
  if (post.kind !== "progress") {
    label.append(el("span", "kind " + post.kind, eventTypes[post.kind] || post.kind));
  }
  const item = el("li", color(post.author_id), el("span", "event-dot"), label);
  item.dataset.seq = post.seq;
  if (post.thread) label.append(el("span", "muted", post.thread));
  label.append(timestamp(post.created_at));
  // The runtime prefixes its completion summary with the status already shown above.
  const body = post.kind === "task_completed" ? post.body.replace(/^Task completed(?:: |$)/, "") : post.body;
  if (body) item.append(message(body, post.seq));
  if (post.ref_sha || post.submit_post_seq) {
    const version = el("div", "version", icon("version"));
    if (post.ref_sha) version.append(el("code", "", post.ref_sha));
    if (post.submit_post_seq) version.append("送验 #" + post.submit_post_seq);
    item.append(version);
  }
  if (post.failed_tests.length) item.append(el("pre", "failure", post.failed_tests.join("\n")));
  if (post.repro_steps.length) item.append(el("p", "text", "复现步骤\n" + post.repro_steps.join("\n")));
  if (evidenceKinds.has(post.kind)) label.prepend(el("span", "seq", "#" + post.seq));
  return item;
}

function renderFeed() {
  $("#all").setAttribute("aria-pressed", !evidenceOnly);
  $("#evidence").setAttribute("aria-pressed", evidenceOnly);
  const worker = member(selected);
  // Member names may be reused after a task reopens. The full feed retains all rounds.
  const boundary = worker ? detail.posts.findLastIndex(p => p.kind === "task_reopened") : -1;
  const posts = detail.posts.filter((post, index) => {
    if (evidenceOnly && !evidenceKinds.has(post.kind)) return false;
    if (worker && (index < boundary || (post.round && detail.task.round && post.round !== detail.task.round))) return false;
    if (!worker || member(post.author_id) === worker) return true;
    return post.recipients.map(recipientName).some(id => id === "all" || member(id) === worker);
  });
  const feed = $("#feed");
  const focused = document.activeElement?.closest("#feed li")?.dataset.seq;
  $(".switch").hidden = !evidenceOnly && !posts.some(p => evidenceKinds.has(p.kind));
  const history = $("#history");
  const finished = detail.task.status === "completed" && !worker && !evidenceOnly;
  const earlier = finished ? posts.filter(p => p.kind === "progress" && p.seq < posts.at(-1).seq &&
    !p.thread && !p.recipients.length && !p.ref_sha && !p.failed_tests.length && !p.repro_steps.length) : [];
  const collapsed = history.getAttribute("aria-expanded") === "false";
  history.hidden = earlier.length < 2;
  history.textContent = collapsed ? "展开 " + earlier.length + " 条进展" : "收起进展";
  const hidden = new Set(collapsed && !history.hidden ? earlier : []);
  feed.replaceChildren(...posts.reverse().filter(p => !hidden.has(p)).map(renderPost));
  if (focused) feed.querySelector(`li[data-seq="${CSS.escape(focused)}"] summary`)?.focus({ preventScroll: true });
  if (!posts.length) {
    feed.append(el("li", "muted", evidenceOnly ? "暂无验证记录" : "暂无动态"));
  }
}

function display(next) {
  const changedTask = detail && detail.task.id !== next.task.id;
  if (changedTask) {
    if (!appMode) throw new Error("预览地址已绑定其他任务。请在原对话重新打开当前任务。");
    evidenceOnly = false;
    expanded.clear();
    $("#history").setAttribute("aria-expanded", "false");
    window.scrollTo(0, 0);
  }
  if (detail && JSON.stringify(detail) === JSON.stringify(next)) return;
  const previousSelection = selected;
  if (changedTask || detail?.task.round !== next.task.round || !next.workers.some(w => w.id === selected)) selected = "";
  const memberNames = workers => workers.map(({ id, name }) => [id, name]);
  const feedChanged = !detail || changedTask || previousSelection !== selected || detail.task.round !== next.task.round ||
    detail.task.lead_agent !== next.task.lead_agent || JSON.stringify(detail.posts) !== JSON.stringify(next.posts) ||
    JSON.stringify(memberNames(detail.workers)) !== JSON.stringify(memberNames(next.workers));
  const goalChanged = !detail || changedTask || detail.task.goal !== next.task.goal ||
    detail.task.title !== next.task.title || detail.task.status !== next.task.status;
  detail = next;
  const { task } = detail;
  document.title = task.title + " · Swarx";
  $("h1").textContent = task.title;
  if (goalChanged) {
    const goal = $("#goal");
    goal.hidden = !task.goal || task.goal === task.title;
    if (!goal.hidden) {
      goal.replaceChildren(message(task.goal, "goal", task.status === "completed" ? "任务目标" : ""));
    }
  }
  const state = $("#state");
  state.className = "status " + task.status;
  state.textContent = taskStatus[task.status] || task.status;
  showAttention();
  renderTeam();
  selectMember(selected, feedChanged);
}

const refreshButton = $("#refresh-task");
const errorBox = $("#error");
const fallbackInterval = 12000;
const changeInterval = 250;
const reconnectStart = 1000;
let refreshTimer;
let reconnectTimer;
let reconnectDelay = reconnectStart;
let stream;
let fetching = false;
let refreshAgain = false;
let sourceMode = "loading";

function streamOpen() {
  return Boolean(stream && stream.readyState === EventSource.OPEN);
}

function updateSource() {
  const mode = !errorBox.hidden ? (detail ? "stale" : "offline") :
    detail?.snapshot ? "snapshot" : appMode ? "app" : streamOpen() ? "live" : "poll";
  if (sourceMode === mode) return;
  sourceMode = mode;
  const source = $("#source");
  switch (mode) {
    case "snapshot":
      source.replaceChildren(icon("clock"), "任务快照", timestamp(detail.task.updated_at));
      break;
    case "app":
    case "live":
      source.replaceChildren(el("span", "connected"), mode === "app" ? "自动更新" : "实时更新");
      break;
    case "poll": source.textContent = "定时更新"; break;
    case "stale": source.textContent = "连接中断"; break;
    default: source.textContent = "未连接";
  }
}

function showTask(payload, sinceSeq = 0) {
  if (!payload?.task?.id) throw new Error("任务数据不完整。");
  if (sinceSeq && detail?.task.id === payload.task.id) {
    payload.posts = detail.posts.concat(payload.posts);
  }
  display(payload);
  errorBox.hidden = true;
  $("main").hidden = false;
  refreshButton.hidden = appMode || payload.snapshot;
  updateSource();
}

function showError(message) {
  errorBox.hidden = false;
  errorBox.textContent = message || "无法读取当前任务。";
  refreshButton.hidden = appMode;
  updateSource();
}

function scheduleRefresh(delay) {
  if (document.hidden || detail?.snapshot) return;
  clearTimeout(refreshTimer);
  refreshTimer = setTimeout(refresh, delay);
}

function closeStream() {
  clearTimeout(reconnectTimer);
  reconnectTimer = undefined;
  const current = stream;
  stream = undefined;
  current?.close();
}

function connectStream() {
  if (document.hidden || detail?.snapshot || stream || reconnectTimer || !window.EventSource) return;
  const current = new EventSource("./api/events");
  stream = current;
  current.onopen = () => {
    if (stream !== current) return;
    reconnectDelay = reconnectStart;
    updateSource();
    refresh();
  };
  current.addEventListener("change", () => {
    if (stream === current && !refreshTimer) scheduleRefresh(changeInterval);
  });
  current.onerror = () => {
    if (stream !== current) return;
    closeStream();
    if (document.hidden) return;
    updateSource();
    reconnectTimer = setTimeout(() => {
      reconnectTimer = undefined;
      connectStream();
    }, reconnectDelay);
    reconnectDelay = Math.min(reconnectDelay * 2, 30000);
    if (!refreshTimer) scheduleRefresh(fallbackInterval);
  };
}

async function refresh() {
  clearTimeout(refreshTimer);
  refreshTimer = undefined;
  if (detail?.snapshot) return;
  if (fetching) {
    refreshAgain = true;
    return;
  }
  fetching = true;
  refreshButton.disabled = true;
  let received = false;
  try {
    const sinceSeq = detail?.posts.at(-1)?.seq || 0;
    const headers = sinceSeq ? { "X-Swarx-Since-Seq": String(sinceSeq) } : {};
    const response = await fetch("./api/task", { cache: "no-store", headers });
    const payload = await response.json();
    if (!response.ok) throw new Error(payload.error);
    showTask(payload, sinceSeq);
    received = true;
    if (!payload.snapshot) connectStream();
  } catch (error) {
    showError(error instanceof TypeError ? "无法连接本地任务服务。" : error.message);
  } finally {
    fetching = false;
    refreshButton.disabled = false;
    const queued = refreshAgain;
    refreshAgain = false;
    if (queued) scheduleRefresh(changeInterval);
    else if (!refreshTimer && (!received || !streamOpen())) scheduleRefresh(fallbackInterval);
  }
}

$("#deselect").onclick = () => {
  $("#members [aria-pressed=true]")?.focus({ preventScroll: true });
  selectMember("");
};
$("#history").onclick = event => {
  const button = event.currentTarget;
  button.setAttribute("aria-expanded", button.getAttribute("aria-expanded") !== "true");
  renderFeed();
};
$("#all").onclick = () => { evidenceOnly = false; renderFeed(); };
$("#evidence").onclick = () => { evidenceOnly = true; renderFeed(); };

if (appMode) {
  try {
    if (!app?.start) throw new Error("请从原对话重新打开。");
    Promise.resolve(app.start((payload, sinceSeq) => {
      try { showTask(payload, sinceSeq); } catch (error) { showError(error.message); }
    }, showError)).catch(error => showError(error.message));
  } catch (error) {
    showError(error.message);
  }
} else if (location.protocol === "file:") {
  showError("请用 swarx view 打开任务。");
  refreshButton.hidden = true;
} else {
  refreshButton.onclick = refresh;
  document.addEventListener("visibilitychange", () => {
    if (document.hidden) {
      clearTimeout(refreshTimer);
      refreshTimer = undefined;
      closeStream();
    } else {
      reconnectDelay = reconnectStart;
      refresh();
    }
  });
  refresh();
}
