import { createYaaf } from "@yaaf-ai/client";

const post = (path, body) =>
  fetch(path, { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify(body ?? {}) });

// The product's own sign-in. The picker stands in for your login page.
const picker = document.getElementById("user");
let { user } = await (await fetch("/api/me")).json();
if (!user) ({ user } = await (await post("/api/sign-in", { user: picker.value })).json());
picker.value = user;
picker.addEventListener("change", async () => {
  await post("/api/sign-in", { user: picker.value });
  // Each user has their own conversation, so start again as the other one.
  location.reload();
});

// The product's own page: the orders of whoever is signed in.
const table = document.getElementById("orders");
async function loadOrders() {
  const { orders } = await (await fetch("/api/orders")).json();
  const current = table.querySelector("[aria-current]")?.dataset.id;
  table.replaceChildren(
    ...orders.map((o) => {
      const row = document.createElement("tr");
      row.dataset.id = o.id;
      if (o.id === current) row.setAttribute("aria-current", "true");
      for (const text of [o.id, o.item, `$${o.total}`, o.status]) {
        row.append(Object.assign(document.createElement("td"), { textContent: text }));
      }
      return row;
    }),
  );
}
await loadOrders();

const yaaf = createYaaf({
  // Called at the start and again before the session runs out.
  getSession: async () => {
    const res = await post("/api/yaaf-session");
    if (!res.ok) throw new Error("Sign in again to use the assistant");
    return res.json();
  },
});

// Carry on with the user's last conversation after a reload.
const threadKey = `thread:${user}`;
const threadId = sessionStorage.getItem(threadKey);
const { agentId } = document.querySelector("main").dataset;

const chat = yaaf.chat({
  ...(threadId ? { threadId } : { agentId }),
  actions: {
    // The agent can point at an order on this page. Its arguments come from a model, so check them.
    show_order({ id }) {
      const row = [...table.rows].find((r) => r.dataset.id === id);
      if (!row) throw new Error(`There is no order ${id} on the page`);
      table.querySelector("[aria-current]")?.removeAttribute("aria-current");
      row.setAttribute("aria-current", "true");
      row.scrollIntoView({ block: "nearest" });
      return `Order ${id} is highlighted`;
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

let finished = 0;
function render(s) {
  if (s.threadId) sessionStorage.setItem(threadKey, s.threadId);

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
  // A tool rule makes refunds wait here until the customer answers.
  for (const a of s.pending.approvals) {
    // An agent can leave its approvals to your team. Then the customer only waits.
    if (a.approvers === "staff") {
      out.push(el("p", "note", `The refund of order ${a.args?.id ?? ""} is waiting for our team.`));
      continue;
    }
    out.push(
      el("p", "note", `The assistant wants to refund order ${a.args?.id ?? ""}. `, [
        button("Refund it", () => chat.approve(a.callId)),
        " ",
        button("Don't", () => chat.reject(a.callId, "The customer said no")),
      ]),
    );
  }
  messages.replaceChildren(...out);
  messages.scrollTop = messages.scrollHeight;

  stop.hidden = s.status === "idle";
  status.textContent =
    s.connection === "reconnecting" ? "Reconnecting…"
    : s.connection === "closed" ? (s.error?.message ?? "Disconnected")
    : s.status === "working" ? "Working…"
    : "";

  // The agent may have changed an order: load the product's own data again after each turn.
  const done = s.turns.filter((t) => ["completed", "failed", "cancelled"].includes(t.status)).length;
  if (done !== finished) {
    finished = done;
    void loadOrders();
  }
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
