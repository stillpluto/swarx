"use strict";

const $ = selector => document.querySelector(selector);
const labels = {
  active: "进行中", waiting_confirmation: "待确认", waiting_merge: "等待合入",
  completed: "已完成", failed: "失败", cancelled: "已取消", starting: "启动中",
  running: "运行中", idle: "空闲", waiting_clarification: "等待答复",
  quota_exhausted: "额度已用完", stopped: "已停止", pending: "待处理",
  pass: "通过", fail: "退回", discard: "弃用", superseded: "已替代",
  fixer: "实施", verifier: "验证", general: "通用", review: "评审",
  implementation: "实施", commit: "提交", tree: "工作区树", report: "报告", unversioned: "未绑定版本",
};
const label = key => labels[key] || key;
function line(parent, text, style = "") {
  const p = document.createElement("p");
  p.textContent = text;
  p.className = style;
  parent.append(p);
}
function item(parent, name, status) {
  const article = document.createElement("article");
  const title = document.createElement("b");
  title.textContent = name + " · " + label(status);
  title.className = status;
  article.append(title);
  parent.append(article);
  return article;
}

function render(snapshot) {
  const { task, workers, assignments = [], deliveries = [] } = snapshot;
  $("#meta").textContent = [task.id, "第 " + task.round + " 轮", label(task.status),
    task.isolated ? "独立消息" : "共享消息"].join("  ·  ");
  $("h1").textContent = task.title;
  $("#goal").textContent = task.goal;

  const attention = $("#attention");
  attention.replaceChildren();
  if (snapshot.next_action) line(attention, "下一步　" + snapshot.next_action);
  for (const p of snapshot.pending_clarifications || []) line(attention, "待答 #" + p.seq + "　" + p.body);
  for (const m of snapshot.waiting_merge || []) line(attention, "暂停合入 " + m.worker_name + "　" + (m.message || m.reason));

  const team = $("#team");
  team.replaceChildren();
  if (!workers?.length) line(team, "尚未派工", "detail");
  for (const w of workers || []) {
    const member = item(team, w.name, w.status);
    line(member, [label(w.role), w.driver, w.model, w.branch_name].filter(Boolean).join(" · "), "detail");
    if (w.last_error) line(member, w.last_error, "failed");
    for (const a of assignments) {
      if (a.worker_id === w.id) line(member, "#" + a.seq + " " + label(a.type) + " · " + label(a.status) + "　" + a.body);
    }
  }
  const results = $("#deliveries");
  results.replaceChildren();
  if (!deliveries.length) line(results, "暂无交付", "detail");
  for (const d of deliveries) {
    const entry = item(results, "#" + d.seq + " " + (d.author_name || d.author_id), d.status);
    line(entry, d.summary);
    if (d.version_kind) line(entry, [label(d.version_kind), d.version_ref].filter(Boolean).join(" · "), "detail");
    if (d.verified_ref && d.verified_ref !== d.version_ref) line(entry, "验收版本 · " + d.verified_ref, "detail");
    if (d.verdict_note) line(entry, "裁决 #" + d.verdict_seq + "　" + d.verdict_note);
  }
  $("main").hidden = false;
}

let loading = false;
async function refresh() {
  if (loading || document.hidden) return;
  loading = true;
  try {
    const response = await fetch("/api/task", { cache: "no-store" });
    const snapshot = await response.json();
    if (!response.ok) throw new Error(snapshot.error);
    render(snapshot);
    $("#error").hidden = true;
    $("#source").textContent = "只读 · 更新于 " + new Date().toLocaleTimeString();
  } catch {
    $("#error").textContent = "无法获取最新快照，请检查终端中的观察命令与守护进程。";
    $("#error").hidden = false;
    $("#source").textContent = "刷新失败";
  } finally {
    loading = false;
  }
}
$("#refresh").addEventListener("click", refresh);
document.addEventListener("visibilitychange", refresh);
setInterval(refresh, 10000);
refresh();
