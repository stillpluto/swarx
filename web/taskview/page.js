"use strict";

const $ = selector => document.querySelector(selector);
const labels = {
  not_started: "Not started", interrupted: "Interrupted", ready_to_complete: "Ready to complete",
  needs_attention: "Needs attention", archived: "Archived",
  active: "In progress", waiting_confirmation: "Awaiting confirmation", waiting_merge: "Awaiting merge",
  completed: "Completed", failed: "Failed", cancelled: "Cancelled", starting: "Starting",
  running: "Running", idle: "Idle", waiting_clarification: "Awaiting clarification",
  quota_exhausted: "Quota exceeded", stopped: "Stopped", pending: "Pending review",
  unverified: "Unverified", mixed: "Mixed results", passed: "Passed",
  open: "Awaiting submission", pass: "Approved", fail: "Changes requested",
  discard: "Discarded", superseded: "Superseded", fixer: "Implementer",
  verifier: "Reviewer", general: "Generalist", review: "Review", implementation: "Execution",
  commit: "Commit", tree: "Git tree", report: "Report", unversioned: "Unversioned",
};
let closed = false;
function label(key) {
  if (closed && key === "pending") return "Not individually reviewed";
  if (closed && key === "open") return "Not submitted";
  return labels[key] || key;
}

function taskLabel(task) {
  return label(task.phase || task.status) + (task.stale ? " · Inactive for 24h+" : "");
}

function el(tag, text, style) {
  const node = document.createElement(tag);
  if (text) node.textContent = text;
  if (style) node.className = style;
  return node;
}

function timestamp(value) {
  const date = new Date(value);
  const time = el("time", date.toLocaleTimeString("en-GB", { hour: "2-digit", minute: "2-digit" }));
  time.dateTime = value;
  time.title = date.toLocaleString("en-GB");
  return time;
}

// Messages are untrusted. Render Markdown locally without raw HTML, embedded
// images or relative links that could issue requests to the observation server.
const md = markdownit({ html: false, breaks: true });
md.validateLink = url => /^https?:\/\//i.test(url);
md.renderer.rules.image = (tokens, i) => md.utils.escapeHtml(tokens[i].content);
md.renderer.rules.link_open = (tokens, i, options, env, renderer) => {
  tokens[i].attrSet("target", "_blank");
  tokens[i].attrSet("rel", "noopener noreferrer");
  return renderer.renderToken(tokens, i, options);
};

// Reports sometimes use unescaped pipes in inline code inside a table.
// Reparse only affected documents, leaving code fences and ordinary text alone.
md.core.ruler.after("block", "table_code_pipes", state => {
  if (!state.tokens.some(t => t.type === "table_open")) return;
  const lines = state.src.split("\n");
  let changed = false;
  for (const token of state.tokens) {
    if (token.type !== "tr_open") continue;
    const row = token.map[0];
    const fixed = lines[row].replace(/`[^`]*`/g, code => code.replace(/(?<!\\)\|/g, "\\|"));
    if (fixed === lines[row]) continue;
    lines[row] = fixed;
    changed = true;
  }
  if (changed) {
    state.tokens = [];
    state.md.block.parse(lines.join("\n"), state.md, state.env, state.tokens);
  }
});

// Parse math before Markdown can interpret its subscripts or backslashes.
// Code spans and fenced code are consumed separately by markdown-it.
md.inline.ruler.before("escape", "math", (state, silent) => {
  const { src, pos } = state;
  if (src[pos] !== "$") return false;
  const delimiter = src[pos + 1] === "$" ? "$$" : "$";
  const start = pos + delimiter.length;
  const end = src.indexOf(delimiter, start);
  if (end <= start || end >= state.posMax) return false;
  const formula = src.slice(start, end);
  if (delimiter === "$" && (/^\s|\s$|\n/.test(formula) || /\d/.test(src[end + 1]))) return false;
  if (!silent) {
    const token = state.push("math", "math", 0);
    token.content = formula;
    token.markup = delimiter;
  }
  state.pos = end + delimiter.length;
  return true;
});
md.renderer.rules.math = (tokens, i) => {
  const { content, markup } = tokens[i];
  try {
    return temml.renderToString(content, { displayMode: markup === "$$", trust: false, throwOnError: true });
  } catch {
    return md.utils.escapeHtml(markup + content + markup);
  }
};

function prose(text) {
  const block = el("div", "", "prose");
  // Some single-line reports contain literal paragraph and list separators.
  const source = !text.includes("\n") && text.includes("\\n- ")
    ? text.replace(/\\n\\n/g, "\n\n").replace(/\\n(?=- )/g, "\n") : text;
  block.innerHTML = md.render(source);
  return block;
}

const kinds = {
  assignment: "Assignment", revision: "Revision", progress: "Update", submit: "Submission", verdict: "Review decision",
  task_archived: "Task archived", task_restored: "Task restored", task_completed: "Task completed", task_cancelled: "Task cancelled", task_reopened: "Task reopened", clarification: "Clarification request",
  reply: "Reply", escalation: "Escalation", monitor_ping: "Reminder", merge_paused: "Merge paused",
};
const names = { lead: "Lead", all: "Everyone", monitor: "System", user: "User" };
const countLabel = (count, noun) => count + " " + noun + (count === 1 ? "" : "s");
const chat = $("#messages");
let messages = [];
let roster = [];
let showChat = true;

function displayName(id) {
  return names[id] || roster.find(w => w.id === id)?.name || id;
}

function avatar(name) {
  const img = el("img");
  img.src = "./mark.svg";
  img.alt = "";
  const index = roster.findIndex(w => w.name === name);
  if (index >= 0) img.style.filter = "hue-rotate(" + (index * 137 + 195) % 360 + "deg)";
  return img;
}

function jumpTo(seq) {
  const target = $("#message-" + seq);
  if (!target) return;
  if (target.hidden && search.value) {
    search.value = "";
    filterMessages();
  }
  if (target.hidden) clearFilters();
  target.focus({ preventScroll: true });
  target.scrollIntoView({ block: "center" });
}

function references(kind, meta) {
  if (kind === "reply") return ["In reply to", [meta.reply_to_seq]];
  if (kind === "submit" || kind === "revision") return ["Assignment", [meta.assignment_seq]];
  if (kind === "assignment") return ["Review scope", meta.covered_submits];
  if (kind === "verdict") {
    const seqs = meta.delivery_seqs?.length ? meta.delivery_seqs : [meta.delivery_seq];
    return [seqs.length === 1 ? "Submission" : "Submissions", seqs];
  }
}

// Recheck after a resize or a tab switch, when the available line width changes.
const messageSizes = new ResizeObserver(entries => {
  for (const { target } of entries) {
    if (!target.clientHeight || !target.classList.contains("clamped")) continue;
    target.nextElementSibling.hidden = target.scrollHeight <= target.clientHeight + 1;
  }
});

function appendMessage(post) {
  const { seq, kind, author_id, body, metadata = {} } = post;
  const sender = displayName(author_id);
  const recipients = (post.recipients || []).map(displayName);
  const row = el("article");
  row.id = "message-" + seq;
  row.tabIndex = -1;
  const content = el("div", "", "message");
  const heading = el("div", "", "sender");
  const author = el("b", sender);
  if (author_id === "lead") author.title = "Team Lead";
  heading.append(author);
  if (recipients.length) {
    const target = el("span", "→ " + recipients.join(", "), "recipient");
    if (post.recipients.includes("lead")) target.title = recipients.map(name => name === names.lead ? "Team Lead" : name).join(", ");
    heading.append(target);
  }
  const result = kind === "verdict" && metadata.result;
  const interrupted = kind === "task_completed" && metadata.interrupted;
  const action = interrupted ? "Task interrupted" : result ? label(result) : kinds[kind] || kind;
  heading.append(el("span", action, interrupted ? "task_cancelled" : result || kind), timestamp(post.created_at), el("span", "#" + seq));
  const bubble = el("div", "", "bubble");
  const link = references(kind, metadata);
  if (Array.isArray(link?.[1])) {
    const ref = el("div", link[0], "reference");
    for (const n of link[1]) {
      if (!Number.isInteger(n) || !$("#message-" + n)) continue;
      const button = el("button", "#" + n);
      button.onclick = () => jumpTo(n);
      ref.append(button);
    }
    if (ref.children.length) bubble.append(ref);
  }
  const reason = kind === "task_completed" && metadata.reason;
  const message = prose(body);
  const toggle = el("button", "Show more", "expand");
  bubble.append(message, toggle);
  if (typeof reason === "string" && reason) bubble.append(el("b", interrupted ? "Interruption reason" : "Completion notes"), prose(reason));
  content.append(heading, bubble);
  row.append(avatar(sender), content);
  chat.append(row);
  const item = { seq, sender, recipients, node: row, text: (row.textContent + " " + body).toLowerCase() };
  messages.push(item);
  message.classList.add("clamped");
  messageSizes.observe(message);
  toggle.setAttribute("aria-expanded", "false");
  toggle.onclick = () => {
    const collapsed = message.classList.toggle("clamped");
    toggle.textContent = collapsed ? "Show more" : "Show less";
    toggle.setAttribute("aria-expanded", !collapsed);
    if (collapsed && row.getBoundingClientRect().top < chat.getBoundingClientRect().top) {
      row.scrollIntoView({ block: "start" });
    }
  };
}

function filterMessages() {
  const name = roster.find(w => w.id === member)?.name;
  const viewpoint = name || names.lead;
  const query = search.value.trim().toLowerCase();
  const number = query.match(/^#(\d+)$/);
  for (const m of messages) {
    const related = !name || m.sender === name || m.recipients.includes(name);
    m.node.classList.toggle("outgoing", m.sender === viewpoint);
    m.node.hidden = !related || !(number ? m.seq === Number(number[1]) : m.text.includes(query));
  }
  const empty = !messages.some(m => !m.node.hidden);
  $("#empty").hidden = !empty;
  $("#empty p").textContent = messages.length ? "No matching messages" : "No messages yet this round";
  $("#empty button").hidden = !member && !query;
  $(".navigation").hidden = empty;
}

function switchView(toChat) {
  showChat = toChat;
  $("#chat-tab").setAttribute("aria-pressed", toChat);
  $("#work-tab").setAttribute("aria-pressed", !toChat);
  $("#history").hidden = toChat;
  $("#conversation").hidden = !toChat;
  applyFilters();
}

const selected = new URLSearchParams(location.search).get("task");
const taskURL = selected ? "/api/tasks/" + encodeURIComponent(selected) : "/api/task";
const boardURL = selected ? taskURL + "/messages" : "/api/messages";

async function updateMessages(snapshot) {
  const since = messages.at(-1)?.seq || 0;
  if (since >= snapshot.latest_board_seq) return;
  const response = await fetch(boardURL + "?since=" + since, { cache: "no-store" });
  if (!response.ok) throw new Error("messages");
  const { posts } = await response.json();
  const atEnd = chat.scrollHeight - chat.clientHeight - chat.scrollTop < 40;
  for (const post of posts) {
    if (post.round === snapshot.task.round && post.seq > since) appendMessage(post);
  }
  $("#chat-tab span").textContent = messages.length;
  if (showChat) {
    filterMessages();
    if (atEnd && !search.value) chat.scrollTop = chat.scrollHeight;
    else if (chat.scrollHeight - chat.clientHeight - chat.scrollTop > 40) $("#latest").textContent = "New messages ↓";
  }
}

function renderAttention(snapshot) {
  const area = $("#attention");
  area.replaceChildren();
  if (snapshot.next_action) {
    const row = el("div", "", "next");
    row.append(el("strong", "Next step"), el("span", snapshot.next_action));
    const seq = snapshot.next_action.match(/(?:delivery|assignment) #(\d+)/i)?.[1];
    if (seq && $("#entry-" + seq)) {
      const jump = el("button", "View details");
      jump.id = "jump";
      jump.onclick = () => {
        if (showChat && $("#message-" + seq)) return jumpTo(seq);
        switchView(false);
        clearFilters();
        const entry = $("#entry-" + seq);
        entry.closest("details").open = true;
        entry.focus({ preventScroll: true });
        entry.scrollIntoView({ block: "start" });
      };
      row.append(jump);
    }
    area.append(row);
  }
  for (const p of snapshot.pending_clarifications || []) {
    area.append(el("strong", "Open question #" + p.seq), prose(p.body));
  }
  for (const m of snapshot.waiting_merge || []) {
    area.append(el("strong", "Merge paused · " + m.worker_name), prose(m.message || m.reason));
  }
}

let member = "";
let filter = "all";
let records = [];
const search = $('input[type="search"]');

function selectMember(id) {
  member = id;
  applyFilters();
  if (showChat) chat.scrollTop = chat.scrollHeight;
  else $("#history").scrollTop = 0;
}

function renderTeam(workers, assignments) {
  roster = workers;
  const team = $("#team");
  team.replaceChildren();
  $("#count").textContent = workers.length;
  if (!workers.length) team.append(el("p", "No assignments yet", "empty"));
  if (!workers.some(w => w.id === member)) member = "";
  for (const w of workers) {
    const button = el("button", "", "member");
    button.id = "member-" + w.id;
    button.dataset.worker = w.id;
    const context = [label(w.role), w.driver, w.model, w.branch_name].filter(Boolean).join(" · ");
    button.title = "Filter by member · " + context;
    const jobs = assignments.filter(a => a.worker_id === w.id);
    const job = jobs.findLast(a => a.status === "pending" && !a.latest_submit_seq) || jobs.at(-1);
    const info = el("span", "", "job");
    const title = el("span", "", "job-title");
    title.append(el("b", w.name), el("span", label(w.status), "state " + w.status));
    const brief = job && prose(job.body).textContent.trim().replace(/(?:\/[\w.-]+){3,}\/([\w.-]+)/g, "…/$1");
    info.append(title, el("span", brief || "Unassigned", "brief"));
    if (job) info.append(el("small", label(job.type) + " #" + job.seq + " · " + countLabel(jobs.length, "assignment")));
    button.append(avatar(w.name), info);
    button.onclick = () => selectMember(member === w.id ? "" : w.id);
    team.append(button, el("p", context, "context"));
    if (w.last_error) team.append(el("p", w.last_error, "failed"));
  }
}

function version(container, item) {
  if (item.version_kind) container.append(el("code", [label(item.version_kind), item.version_ref].filter(Boolean).join(" · ")));
  if (item.verified_ref && item.verified_ref !== item.version_ref) container.append(el("code", "Verified revision · " + item.verified_ref));
}

function renderRecord(a, deliveries, status) {
  const details = el("details");
  const summary = el("summary");
  summary.id = "entry-" + a.seq;
  summary.onclick = () => {
    if (details.open && details.getBoundingClientRect().top < 0) details.scrollIntoView();
  };
  const head = el("span", "", "record-head");
  const latest = deliveries.find(d => d.seq === a.latest_submit_seq);
  head.append(el("b", a.worker_name || a.worker_id), el("span", label(a.type) + " #" + a.seq));
  if (latest) head.append(el("span", "Submission #" + latest.seq, "submission"));
  if (a.covered_submits?.length) head.append(el("span", countLabel(a.covered_submits.length, "submission"), "submission"));
  head.append(timestamp(latest?.created_at || a.created_at), el("span", label(status), "badge " + status));
  const description = prose(a.body);
  summary.append(head, el("span", description.textContent.trim(), "preview"));
  details.append(summary);
  const body = el("div", "", "body");
  body.append(description);
  if (a.covered_submits?.length) body.append(el("p", "Review scope · #" + a.covered_submits.join(", #")));
  version(body, a);
  for (const d of deliveries) {
    const section = el("section");
    section.id = "entry-" + d.seq;
    section.tabIndex = -1;
    const title = el("h3", "Submission #" + d.seq);
    if (d.status !== status) title.append(el("span", label(d.status), "badge " + d.status));
    title.append(timestamp(d.created_at));
    section.append(title, prose(d.summary));
    version(section, d);
    if (d.verdict_note) section.append(el("h3", "Review decision #" + d.verdict_seq), prose(d.verdict_note));
    body.append(section);
  }
  details.append(body);
  return details;
}

function renderRecords(assignments, deliveries) {
  const open = new Set(records.filter(r => r.node.open).map(r => r.seq));
  const byAssignment = new Map();
  for (const d of deliveries) {
    if (!byAssignment.has(d.assignment_seq)) byAssignment.set(d.assignment_seq, []);
    byAssignment.get(d.assignment_seq).unshift(d);
  }
  records = assignments.map(a => {
    const submissions = byAssignment.get(a.seq) || [];
    const status = a.status === "pending" && !a.latest_submit_seq ? "open" : a.status;
    const node = renderRecord(a, submissions, status);
    node.open = open.has(a.seq);
    return { node, status, seq: a.seq, worker: a.worker_id, latest: submissions[0]?.seq || a.seq,
      numbers: [a.seq, ...submissions.flatMap(d => [d.seq, d.verdict_seq])],
      text: node.textContent.toLowerCase() };
  }).sort((x, y) => y.latest - x.latest);
  $("#records").replaceChildren(...records.map(r => r.node));
  const filters = $("#filters");
  filters.replaceChildren();
  for (const key of ["all", "open", "pending", "unverified", "pass", "fail", "discard", "superseded"]) {
    const button = el("button", key === "all" ? "All" : label(key));
    button.id = "filter-" + key;
    button.dataset.status = key;
    button.append(el("span"));
    button.onclick = () => {
      filter = key;
      applyFilters();
    };
    filters.append(button);
  }
}

function applyFilters() {
  $("#reset").hidden = !member;
  for (const b of document.querySelectorAll(".member")) {
    b.setAttribute("aria-pressed", b.dataset.worker === member);
  }
  if (showChat) return filterMessages();
  const query = search.value.trim().toLowerCase();
  const number = query.match(/^#(\d+)$/);
  const matches = records.filter(r => (!member || r.worker === member) &&
    (number ? r.numbers.includes(Number(number[1])) : r.text.includes(query)));
  for (const b of document.querySelectorAll("#filters button")) {
    const key = b.dataset.status;
    const count = key === "all" ? matches.length : matches.filter(r => r.status === key).length;
    b.hidden = key !== "all" && key !== filter && !count;
    b.setAttribute("aria-pressed", key === filter);
    b.firstElementChild.textContent = count;
  }
  for (const r of records) r.node.hidden = true;
  for (const r of matches) r.node.hidden = filter !== "all" && r.status !== filter;
  $("#empty").hidden = records.some(r => !r.node.hidden);
  $("#empty p").textContent = records.length ? "No matching assignments" : "No assignments yet this round";
  $("#empty button").hidden = !records.length;
}

function clearFilters() {
  member = "";
  filter = "all";
  search.value = "";
  applyFilters();
}

let previous = "";
let previousRound;
function render(snapshot) {
  const { task, workers, assignments = [], deliveries = [] } = snapshot;
  // Activity chunks and cursors change frequently, but do not affect this view.
  const current = JSON.stringify([task, workers, assignments, deliveries, snapshot.next_action,
    snapshot.pending_clarifications, snapshot.waiting_merge]);
  if (current === previous) return;
  const focused = document.activeElement.id;
  const history = $("#history");
  const reading = records.find(r => r.node.open && !r.node.hidden &&
    r.node.getBoundingClientRect().bottom > history.getBoundingClientRect().top);
  if (previous && task.round !== previousRound) {
    messageSizes.disconnect();
    messages = [];
    chat.replaceChildren();
    $("#chat-tab span").textContent = "";
    clearFilters();
  }
  const top = reading?.node.getBoundingClientRect().top;
  closed = ["completed", "failed", "cancelled"].includes(task.status);
  currentID = task.id;
  document.title = task.title + " · Swarx";
  $("h1").textContent = task.title;
  $("#status").textContent = taskLabel(task);
  $("#status").className = "state " + (task.phase || task.status);
  $("#goal").replaceChildren(prose(task.goal));
  $("#status").hidden = false;
  const meta = [task.id, "Round " + task.round, task.isolated ? "Isolated messaging" : "Shared messaging"];
  if (snapshot.verification) meta.push("Verification: " + label(snapshot.verification));
  $("#meta").textContent = meta.join(" · ");
  $("#work-tab span").textContent = assignments.length;
  renderTeam(workers || [], assignments);
  renderRecords(assignments, deliveries);
  renderAttention(snapshot);
  applyFilters();
  $("main").hidden = false;
  if (reading && !showChat) {
    const row = $("#entry-" + reading.seq)?.parentElement;
    if (row && !row.hidden) history.scrollTop += row.getBoundingClientRect().top - top;
  }
  if (focused) document.getElementById(focused)?.focus({ preventScroll: true });
  previous = current;
  previousRound = task.round;
}

const picker = $("#tasks");
let currentID = selected;
let listing = false;
let lastList;
async function refreshTasks() {
  if (!picker.open || document.hidden || listing) return;
  listing = true;
  try {
    const response = await fetch("/api/tasks", { cache: "no-store" });
    if (!response.ok) throw new Error();
    const tasks = await response.json();
    $("#tasks-info").hidden = true;
    $("#task-list").hidden = false;
    const key = JSON.stringify([currentID, tasks]);
    if (key === lastList) return;
    const focused = picker.querySelector("a:focus")?.href;
    const ongoing = $("#ongoing"), ended = $("#closed");
    ongoing.replaceChildren();
    ended.replaceChildren();
    for (const task of tasks) {
      const link = el("a");
      link.href = "?task=" + encodeURIComponent(task.id);
      if (task.id === currentID) link.setAttribute("aria-current", "page");
      const text = el("div");
      const date = new Date(task.updated_at).toLocaleString("en-GB", { dateStyle: "medium", timeStyle: "short" });
      text.append(el("strong", task.title), el("small", task.id + " · " + date));
      link.append(text, el("span", taskLabel(task), "state " + (task.phase || task.status)));
      (task.closed ? ended : ongoing).append(link);
    }
    $("#task-list h3 span").textContent = ongoing.childElementCount;
    $("#task-list summary span").textContent = ended.childElementCount;
    if (!ongoing.childElementCount) ongoing.append(el("p", "No ongoing tasks"));
    if (!ended.childElementCount) ended.append(el("p", "No closed tasks"));
    if (focused) Array.from(picker.querySelectorAll("a")).find(a => a.href === focused)?.focus({ preventScroll: true });
    lastList = key;
  } catch {
    $("#tasks-info").textContent = "Could not refresh tasks. Retrying automatically.";
    $("#tasks-info").hidden = false;
  } finally {
    listing = false;
  }
}

$("#all-tasks").onclick = () => {
  picker.showModal();
  refreshTasks();
};
picker.onclick = event => {
  if (event.target === picker) picker.close();
};

let loading = false;
async function refresh() {
  if (loading || document.hidden) return;
  loading = true;
  try {
    const response = await fetch(taskURL, { cache: "no-store" });
    const snapshot = await response.json();
    if (!response.ok) throw new Error(snapshot.error);
    render(snapshot);
    await updateMessages(snapshot);
    $("#error").hidden = true;
    $("#source").textContent = "Read-only · Updated at " + new Date().toLocaleTimeString("en-GB");
  } catch (err) {
    $("#error").textContent = err.message === "messages" ? "Could not load messages. Retrying automatically." : "Could not refresh the task. Check that swarx view and the Swarx daemon are running.";
    $("#error").hidden = false;
    $("#source").textContent = "Refresh failed";
  } finally {
    loading = false;
  }
}
$("#chat-tab").onclick = () => switchView(true);
$("#work-tab").onclick = () => switchView(false);
$("#first").onclick = () => { chat.scrollTop = 0; };
$("#latest").onclick = () => { chat.scrollTop = chat.scrollHeight; };
chat.onscroll = () => {
  if (chat.scrollHeight - chat.clientHeight - chat.scrollTop < 40) $("#latest").textContent = "Jump to latest";
};
search.addEventListener("input", applyFilters);
$("#empty button").onclick = clearFilters;
$("#reset").onclick = () => selectMember("");
$("#refresh").addEventListener("click", refresh);
function poll() {
  refresh();
  refreshTasks();
}
document.addEventListener("visibilitychange", poll);
setInterval(poll, 10000);
refresh();
