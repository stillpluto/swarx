// MCP Apps run inside a host-managed iframe. Only this adapter talks to the
// host. The page never needs a daemon socket, a browser URL or a task selector.
window.swarxApp = {
  start(onTask, onError) {
    const send = message => parent.postMessage({ jsonrpc: "2.0", ...message }, "*");
    let viewID;
    let sequence = 0;
    let sinceSeq = 0;
    let pending;
    let timer;

    function schedule(ms) {
      clearTimeout(timer);
      if (viewID && !document.hidden) timer = setTimeout(read, ms);
    }

    function read() {
      if (!viewID || document.hidden || pending) return;
      pending = ++sequence;
      send({ id: pending, method: "tools/call", params: {
        name: "swarm_view_read", arguments: { view_id: viewID, since_seq: sinceSeq }
      } });
      timer = setTimeout(() => {
        pending = undefined;
        onError("读取超时，重试中…");
        schedule(3000);
      }, 10000);
    }

    function reset() {
      clearTimeout(timer);
      viewID = pending = undefined;
      sinceSeq = 0;
      document.querySelector("main").hidden = true;
    }

    function receive(event) {
      const message = event.data;
      if (event.source !== parent || message?.jsonrpc !== "2.0") return;
      if (message.method === "ui/resource-teardown") {
        reset();
        window.removeEventListener("message", receive);
        send({ id: message.id, result: {} });
      } else if (message.id === 0) {
        if (message.error) return onError("加载失败。");
        send({ method: "ui/notifications/initialized", params: {} });
      } else if (message.method === "ui/notifications/tool-result") {
        // A host can reuse a pane for another task, even while a read is in flight.
        reset();
        viewID = message.params?._meta?.swarxView;
        if (!viewID) return onError("未绑定任务。");
        read();
      } else if (pending && message.id === pending) {
        pending = undefined;
        const detail = message.result?.structuredContent;
        if (message.error || message.result?.isError || !detail?.task) {
          onError("读取失败，请从原对话重新打开。");
          schedule(5000);
          return;
        }
        onTask(detail, sinceSeq);
        sinceSeq = detail.posts.at(-1)?.seq || sinceSeq;
        const closed = ["completed", "cancelled", "failed"].includes(detail.task.status);
        schedule(closed ? 15000 : 1500);
      }
    }

    window.addEventListener("message", receive);
    document.addEventListener("visibilitychange", () => {
      if (!document.hidden && !pending) schedule(0);
    });
    send({ id: 0, method: "ui/initialize", params: {
      appInfo: { name: "Swarx", version: "1.0.0" },
      appCapabilities: { availableDisplayModes: ["inline", "fullscreen"] },
      protocolVersion: "2026-01-26"
    } });
  }
};
