// A tool server over your product: the agent's way into your API. It speaks MCP over HTTP,
// which is a JSON-RPC request per call. yaaf sends every request with the secret you stored
// in its vault and, because the server is set to send identity, the id of the user the agent
// is working for.
import { timingSafeEqual } from "node:crypto";
import { getOrder, listOrders, refundOrder } from "./orders.mjs";

const id = { type: "string", description: "Order id, for example A-1001" };

const TOOLS = [
  {
    name: "list_orders",
    description: "List the signed-in customer's orders with their status.",
    inputSchema: { type: "object", properties: {} },
    run: (user) => listOrders(user),
  },
  {
    name: "get_order",
    description: "Get one of the signed-in customer's orders.",
    inputSchema: { type: "object", properties: { id }, required: ["id"] },
    run: (user, args) => getOrder(user, String(args.id)),
  },
  {
    name: "refund_order",
    description: "Refund a delivered order in full. The customer confirms before it happens.",
    inputSchema: {
      type: "object",
      properties: { id, reason: { type: "string", description: "Why the customer wants a refund" } },
      required: ["id", "reason"],
    },
    run: (user, args) => refundOrder(user, String(args.id), args.reason),
  },
];

export function fromYaaf(req, secret) {
  const sent = Buffer.from(req.headers.authorization ?? "");
  const want = Buffer.from(`Bearer ${secret}`);
  return sent.length === want.length && timingSafeEqual(sent, want);
}

/** Answers one MCP request. `body` is the parsed JSON-RPC message. */
export function handleTools(req, body, secret) {
  // Check the secret first. Without it, the user header below could come from anyone.
  if (!fromYaaf(req, secret)) return { status: 401, body: { error: "unauthorized" } };

  const answer = (result) => ({ status: 200, body: { jsonrpc: "2.0", id: body.id, result } });
  // A notification has no id and gets no answer.
  if (body?.id === undefined) return { status: 202 };

  switch (body.method) {
    case "initialize":
      return answer({
        protocolVersion: "2025-03-26",
        capabilities: { tools: {} },
        serverInfo: { name: "orders", version: "1.0.0" },
      });
    case "tools/list":
      return answer({ tools: TOOLS.map(({ run: _run, ...tool }) => tool) });
    case "tools/call": {
      // yaaf sets this header, percent-encoded. The model can't see or change it. It is
      // missing when Studio tests the connection, which calls no tool.
      const user = decodeURIComponent(req.headers["x-yaaf-end-user-id"] ?? "");
      const tool = TOOLS.find((t) => t.name === body.params?.name);
      const text = (value, isError = false) => answer({ content: [{ type: "text", text: value }], isError });
      if (!tool) return text(`There is no tool ${body.params?.name}`, true);
      if (!user) return text("This call is for no user", true);
      try {
        return text(JSON.stringify(tool.run(user, body.params.arguments ?? {})));
      } catch (err) {
        // The agent reads this and can tell the customer.
        return text(err.message, true);
      }
    }
    default:
      return { status: 200, body: { jsonrpc: "2.0", id: body.id, error: { code: -32601, message: "method not found" } } };
  }
}
