# Embed an agent in a Vue app

The same page as the [plain JavaScript example](../embed-javascript), in Vue. `src/useChat.js` turns a [`@yaaf-ai/client`](../../clients/js) conversation into a Vue ref, and `src/App.vue` draws it.

1. Start the plain JavaScript example. Its server gives out the sessions.
2. In a second terminal, at the repository root:

   ```bash
   cd examples/embed-vue
   VITE_YAAF_AGENT_ID=agt_... npm run dev
   ```

3. Open http://127.0.0.1:5175.
