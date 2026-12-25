# Embed a yaaf agent in your app

A minimal app that embeds a yaaf agent with `@yaaf-ai/react`. It has two parts:

- `server.mjs`, the piece of your backend that holds the yaaf API key. For each signed-in user it mints a short-lived end-user token scoped to one agent, and starts a thread.
- `src/main.tsx`, your frontend. It asks your backend for a session and renders `<YaafChat>` with the token. The API key never reaches the browser.

## Run it

1. Start yaaf (`yaaf dev`, or the container image) and open Studio at http://127.0.0.1:8080.
2. Create an agent. With no model key yet, pick the **Demo** harness.
3. Promote a version to **prod** (Deploy tab). End users run the prod version. To try the dev version instead, set `YAAF_ENVIRONMENT=dev` below.
4. In a terminal at the repository root:

   ```bash
   npm install && npm run build
   cd examples/embed-quickstart
   YAAF_AGENT_ID=agt_... npm run server
   ```

   When the control plane enforces authentication, also set `YAAF_API_KEY` to a developer API key (Settings → API keys).
5. In a second terminal: `npm run dev`, then open http://127.0.0.1:5174.

## In your own app

- Replace `currentUserId()` in `server.mjs` with your session lookup. The end-user id ties the user's threads, memory and connected accounts together.
- Store the thread id per user to resume conversations.
- `server.mjs` only answers pages on its own origin or listed in `ALLOWED_ORIGINS` (comma-separated; the default is the dev server, `http://127.0.0.1:5174`), and marks token responses `Cache-Control: no-store`. Set `ALLOWED_ORIGINS` to your app's origin in production.
- Tokens last an hour. Fetch a new one before then and pass it to `<YaafChat token>`; the chat reconnects with it and keeps the conversation on screen.
