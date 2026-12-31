// Your product's data and rules. Here it is a list in memory; in your app it is your database
// and the code you already have. The web API and the agent's tools both go through it, so the
// agent can never do more than the signed-in user can.

const orders = [
  { id: "A-1001", user: "ada", item: "Standing desk", total: 480, status: "delivered" },
  { id: "A-1002", user: "ada", item: "Monitor arm", total: 95, status: "shipped" },
  { id: "G-2001", user: "grace", item: "Mechanical keyboard", total: 140, status: "delivered" },
];

export const USERS = ["ada", "grace"];

const view = ({ user: _user, ...order }) => order;

export function listOrders(user) {
  return orders.filter((o) => o.user === user).map(view);
}

export function getOrder(user, id) {
  const order = orders.find((o) => o.user === user && o.id === id);
  // The same answer for "not yours" and "doesn't exist": don't tell one user about another's orders.
  if (!order) throw new Error(`There is no order ${id}`);
  return view(order);
}

export function refundOrder(user, id, reason) {
  const order = orders.find((o) => o.user === user && o.id === id);
  if (!order) throw new Error(`There is no order ${id}`);
  if (order.status === "refunded") throw new Error(`Order ${id} is already refunded`);
  if (order.status !== "delivered") throw new Error(`Order ${id} can't be refunded before it is delivered`);
  order.status = "refunded";
  order.refundReason = String(reason ?? "").slice(0, 200);
  return view(order);
}
