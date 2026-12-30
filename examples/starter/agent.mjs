// The agent, as the setup script creates it. Change it here and run `npm run setup` again,
// or edit it in Studio.

export function agentSpec({ harness, model, toolServer }) {
  return {
    metadata: { name: "Orders assistant", description: "Answers customers about their orders and refunds them" },
    instructions: {
      system: [
        "You help a customer of an online shop with their orders.",
        "Use the orders tools to look things up. Never guess an order's status or total.",
        "When the customer asks about one order, also show it on their page with show_order.",
        "Refund an order only when the customer asks for it, and say what will be refunded first.",
        "Keep answers short.",
      ].join(" "),
    },
    runtime: { harness, model },
    tools: {
      // The tool server from the workspace's catalog. yaaf adds its secret and the user's id.
      mcpServers: [{ id: toolServer.id, name: toolServer.name, transport: "streamable-http", url: toolServer.url, auth: toolServer.auth }],
      // A function in the page, see public/app.js.
      appActions: [
        {
          name: "show_order",
          description: "Highlight an order in the list the customer is looking at.",
          inputSchema: { type: "object", properties: { id: { type: "string", description: "Order id" } }, required: ["id"] },
        },
      ],
      builtIn: { memory: false, workspace: { enabled: false } },
    },
    policies: {
      // The customer sees the refund and its arguments, and confirms it in the chat.
      toolRules: [{ pattern: "orders:refund_order", action: "approve", reason: "Refunds move money" }],
      // Room for the customer to read and confirm: the wait counts toward the run's time.
      budgets: { sandboxTimeoutSec: 600 },
    },
    channels: { web: true },
  };
}
