# Starter: an agent on your product's API

A small shop with an assistant in it. The assistant answers a signed-in customer about their orders and can refund one, after the customer confirms. Copy it as the starting point for your own product.

The [tutorial](../../docs-site/guides/your-api.mdx) explains each part.

| File | What it is |
| --- | --- |
| `orders.mjs` | The product's data and rules. In your app this is the code you already have. |
| `tools.mjs` | A tool server over those rules. yaaf calls it when the agent uses a tool. |
| `server.mjs` | The backend: the product's API and sign-in, the session endpoint for the chat, and the tool server at `/mcp`. |
| `public/` | The page: the customer's orders and the chat, built on [`@yaaf-ai/client`](../../clients/js). |
| `agent.mjs` | The agent: instructions, the tool server, an in-app action and a rule that makes refunds wait for the customer. |
| `setup.mjs` | Creates the secret, the tool server and the agent in yaaf through its API. |

## Run it

You need Node 20.12 or later, yaaf running, and a model key saved under **Integrations → Model providers** in Studio. The demo harness can't be used here, because it calls no tools.

```bash
git clone https://github.com/kimayatech/yaaf && cd yaaf
npm install && npm run build -w clients/js
cd examples/starter
npm run setup
npm start
```

Open http://127.0.0.1:3003 and try:

- "What did I order?"
- "Show me the monitor arm."
- "Please refund the standing desk, it arrived broken." The assistant asks, and the order changes only when you press **Refund it**.

Then switch to Grace at the top of the page. She has her own orders and her own conversation, and the assistant can't see Ada's.

### Settings

`npm run setup` and `npm start` read these from the environment. Setup writes the ids of what it made, the address of the yaaf they are in and the tool server's secret to `.env`, which both read. It updates only those, and stops if the workspace already has a tool server or secret with the same name.

| Variable | Default | Purpose |
| --- | --- | --- |
| `YAAF_URL` | `http://127.0.0.1:8080` | Where yaaf is. For yaaf Cloud, `https://app.yaaf.ai`. |
| `YAAF_API_KEY` | none | An API key with the `admin` role. A local yaaf without sign-in needs none. |
| `TOOLS_URL` | `http://127.0.0.1:3003/mcp` | Where yaaf reaches this app's tool server. |
| `YAAF_HARNESS`, `YAAF_MODEL` | the first harness with a key, and its default model | Which harness and model the agent runs on. |
| `YAAF_ENVIRONMENT` | `dev` | Set it to `prod` for `npm start` once you have promoted a version. |
| `PORT`, `HOST` | `3003`, `127.0.0.1` | Where this app listens. |

### With yaaf Cloud

yaaf Cloud calls your tool server from the internet, so the app needs a public https address. Deploy it, or open a tunnel to port 3003 while you try it. The sign-in here is a picker with no password, so anyone who finds that address can use the assistant on your model key. Take it down when you are done. Then run setup with that address:

```bash
YAAF_URL=https://app.yaaf.ai YAAF_API_KEY=... TOOLS_URL=https://your-app.example.com/mcp npm run setup
YAAF_URL=https://app.yaaf.ai YAAF_API_KEY=... HOST=0.0.0.0 npm start
```

Create the API key in Studio under **Developers**, with the `admin` role. Setup needs it to store a secret and add a tool server. `npm start` only makes sessions, so a `developer` key is enough there.

## Make it yours

- Replace `orders.mjs` with calls into your own code, and `currentUser()` in `server.mjs` with your session lookup.
- Give each tool the same checks your web API has. The tool server gets the user's id from yaaf, never from the model.
- Put a rule on every tool that changes something a customer would want to confirm.
- Promote the agent to **prod** on its Deploy tab before real users reach it.
