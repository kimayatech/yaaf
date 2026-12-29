import { createYaaf } from "@yaaf-ai/client";
import { onScopeDispose, shallowRef } from "vue";

const yaaf = createYaaf({
  getSession: async () => {
    const res = await fetch("/api/yaaf-session", { method: "POST" });
    if (!res.ok) throw new Error("Sign in again to use the assistant");
    return res.json();
  },
});

/** A yaaf conversation as a Vue ref. The snapshot is replaced on every change. */
export function useChat(options) {
  const chat = yaaf.chat(options);
  const state = shallowRef(chat.getSnapshot());
  chat.subscribe((s) => (state.value = s));
  onScopeDispose(() => chat.destroy());
  return { chat, state };
}
