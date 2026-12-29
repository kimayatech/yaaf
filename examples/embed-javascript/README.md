# Embed an agent with plain JavaScript

A page with its own chat, built on [`@yaaf-ai/client`](../../clients/js) without a framework or a bundler.

- `server.mjs` is your backend. It holds the yaaf API key and gives each signed-in user a session for one agent.
- `public/app.js` is your page: messages, approvals, account sign-in and an in-app action that opens a customer in the list.

## Run it

1. Start yaaf (`yaaf dev`, or the container image) and open Studio at http://127.0.0.1:8080.
2. Create an agent. To let it open customers on the page, add this to its spec under `tools` (Build tab, JSON):

   ```json
   "appActions": [
     {
       "name": "open_record",
       "description": "Open a customer on the page the user is looking at. Use it when the user asks to see a customer.",
       "inputSchema": {
         "type": "object",
         "properties": { "id": { "type": "string", "description": "Customer id, for example ACME-7" } },
         "required": ["id"]
       }
     }
   ]
   ```

3. In a terminal at the repository root:

   ```bash
   npm install && npm run build
   cd examples/embed-javascript
   YAAF_ENVIRONMENT=dev YAAF_AGENT_ID=agt_... npm start
   ```

   Leave out `YAAF_ENVIRONMENT=dev` once you have promoted a version to **prod**. When yaaf enforces sign-in, also set `YAAF_API_KEY` to a developer API key.
4. Open http://127.0.0.1:3002 and ask the agent to open ACME-7.

Before you use this in your own app, replace `currentUserId()` in `server.mjs` with your session lookup. It decides whose conversations, memory and connected accounts the agent can use.
