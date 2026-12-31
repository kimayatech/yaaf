import { createYaaf } from "@yaaf-ai/client";

const yaaf = createYaaf({
  getSession: async () => {
    const res = await fetch("/api/yaaf-session", { method: "POST" });
    if (!res.ok) throw new Error("Sign in again to use the assistant");
    return res.json();
  },
});

// Carry on with the last conversation after a reload.
const threadId = sessionStorage.getItem("thread");
const { agentId } = document.querySelector("main").dataset;

const chat = yaaf.chat({
  ...(threadId ? { threadId } : { agentId }),
  actions: {
    // The agent can open a customer on this page. Its arguments come from a model, so check them.
    open_record({ id }) {
      const row = [...document.querySelectorAll("#records li")].find((li) => li.dataset.id === id);
      if (!row) throw new Error(`There is no customer ${id}`);
      document.querySelector("#records [aria-current]")?.removeAttribute("aria-current");
      row.setAttribute("aria-current", "true");
      return `Opened ${row.textContent}`;
    },
  },
});

const messages = document.getElementById("messages");
const status = document.getElementById("status");
const stop = document.getElementById("stop");
stop.addEventListener("click", () => void chat.stop());

// textContent, never innerHTML: what a model writes is not trusted markup.
function el(tag, className, text, children = []) {
  const e = document.createElement(tag);
  e.className = className;
  if (text) e.textContent = text;
  e.append(...children);
  return e;
}

function button(label, onClick) {
  const b = el("button", "", label);
  b.addEventListener("click", onClick);
  return b;
}

function render(s) {
  if (s.threadId) sessionStorage.setItem("thread", s.threadId);

  const out = [];
  for (const t of s.turns) {
    out.push(el("p", "user", t.userText));
    if (t.assistantText) out.push(el("p", "agent", t.assistantText));
    if (t.error) out.push(el("p", "failed", t.errorHint ?? t.error));
    if (t.status === "cancelled") out.push(el("p", "note", "Stopped"));
  }
  for (const m of s.outgoing) {
    out.push(el("p", "user", m.text));
    if (m.status === "failed") {
      out.push(el("p", "failed", m.error.message, [" ", button("Try again", () => chat.retry(m.id))]));
    }
  }
  for (const a of s.pending.approvals) {
    // An agent can leave its approvals to your team. Then the user only waits.
    if (a.approvers === "staff") {
      out.push(el("p", "note", `${a.toolName} is waiting for the team to approve it.`));
      continue;
    }
    out.push(
      el("p", "note", `The assistant wants to use ${a.toolName}: ${JSON.stringify(a.args)} `, [
        button("Allow", () => chat.approve(a.callId)),
        " ",
        button("Refuse", () => chat.reject(a.callId)),
      ]),
    );
  }
  for (const a of s.pending.authRequests) {
    out.push(el("p", "note", "", [button(`Connect ${a.provider}`, () => chat.connectAccount(a.provider))]));
  }
  messages.replaceChildren(...out);
  messages.scrollTop = messages.scrollHeight;

  // Something to stop: the agent works, or waits for an answer.
  stop.hidden = s.status === "idle";

  status.textContent =
    s.connection === "reconnecting" ? "Reconnecting…"
    : s.connection === "closed" ? (s.error?.message ?? "Disconnected")
    : s.status === "working" ? "Working…"
    : "";
}

chat.subscribe(render);
render(chat.getSnapshot());

document.getElementById("composer").addEventListener("submit", (e) => {
  e.preventDefault();
  const input = document.getElementById("text");
  if (!input.value.trim()) return;
  void chat.send(input.value);
  input.value = "";
});
