<script setup>
import { ref } from "vue";
import { useChat } from "./useChat.js";

const customers = [
  { id: "ACME-7", name: "Northwind" },
  { id: "ACME-8", name: "Contoso" },
];
const opened = ref(null);
const text = ref("");

const { chat, state } = useChat({
  agentId: import.meta.env.VITE_YAAF_AGENT_ID,
  actions: {
    // The arguments come from a model, so check them.
    open_record({ id }) {
      const customer = customers.find((c) => c.id === id);
      if (!customer) throw new Error(`There is no customer ${id}`);
      opened.value = id;
      return `Opened ${customer.name}`;
    },
  },
});

function send() {
  if (!text.value.trim()) return;
  chat.send(text.value);
  text.value = "";
}
</script>

<template>
  <main>
    <section>
      <h1>Customers</h1>
      <ul>
        <li v-for="c in customers" :key="c.id" :aria-current="c.id === opened || undefined">{{ c.id }} · {{ c.name }}</li>
      </ul>
    </section>

    <section aria-label="Assistant">
      <div role="log">
        <template v-for="t in state.turns" :key="t.runId">
          <p class="user">{{ t.userText }}</p>
          <p v-if="t.assistantText">{{ t.assistantText }}</p>
          <p v-if="t.error" class="failed">{{ t.errorHint ?? t.error }}</p>
        </template>
        <template v-for="m in state.outgoing" :key="m.id">
          <p class="user">{{ m.text }}</p>
          <p v-if="m.status === 'failed'" class="failed">
            {{ m.error.message }} <button @click="chat.retry(m.id)">Try again</button>
          </p>
        </template>
        <p v-for="a in state.pending.approvals" :key="a.callId">
          The assistant wants to use {{ a.toolName }}: {{ a.args }}
          <button @click="chat.approve(a.callId)">Allow</button>
          <button @click="chat.reject(a.callId)">Refuse</button>
        </p>
        <p v-for="a in state.pending.authRequests" :key="a.provider">
          <button @click="chat.connectAccount(a.provider)">Connect {{ a.provider }}</button>
        </p>
      </div>
      <p role="status">
        <template v-if="state.connection === 'reconnecting'">Reconnecting…</template>
        <template v-else-if="state.connection === 'closed'">{{ state.error?.message ?? "Disconnected" }}</template>
        <template v-else-if="state.status === 'working'">Working…</template>
      </p>
      <form @submit.prevent="send">
        <input v-model="text" aria-label="Message" placeholder="Ask the assistant" />
        <button>Send</button>
      </form>
    </section>
  </main>
</template>

<style>
body { font: 15px/1.5 system-ui, sans-serif; margin: 0; color: #1c1917; }
main { display: grid; grid-template-columns: repeat(auto-fit, minmax(300px, 1fr)); gap: 24px; max-width: 980px; margin: 32px auto; padding: 0 16px; }
li[aria-current] { background: #fef3c7; }
p { white-space: pre-wrap; overflow-wrap: anywhere; }
.user { font-weight: 600; }
.failed { color: #b91c1c; }
</style>
