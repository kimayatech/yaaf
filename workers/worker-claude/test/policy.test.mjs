// Unit tests for @yaaf-ai/worker-sdk's tool policy evaluation, checked against
// spec/policy.go (EvaluateToolPolicy). Run after building the workers.
import { test } from "node:test";
import assert from "node:assert/strict";
import { evaluateToolPolicy } from "@yaaf-ai/worker-sdk";

// Each row was produced by spec.EvaluateToolPolicy("Read", workspaceRules,
// agent, defaultAction); the TS evaluator must give the same action and source.
const GO_TABLE = [
  { ws: "allow", def: "block", want: ["block", "default"] },
  { ws: "allow", def: "approve", want: ["approve", "default"] },
  { ws: "allow", def: "warn", want: ["warn", "default"] },
  { ws: "allow", def: "", want: ["allow", "default"] },
  { ws: "approve", def: "allow", want: ["approve", "workspace"] },
  { ws: "approve", def: "block", want: ["block", "default"] },
  { ws: "approve", def: "", want: ["approve", "workspace"] },
  { ws: "approve", def: "", rules: [{ pattern: "Read", action: "allow" }], want: ["approve", "workspace"] },
  { ws: "approve", def: "", rules: [{ pattern: "Read", action: "block" }], want: ["block", "agent"] },
  { ws: "approve", def: "block", rules: [{ pattern: "Read", action: "allow" }], want: ["approve", "workspace"] },
  { ws: "block", def: "allow", rules: [{ pattern: "Read", action: "allow", scope: "workspace" }], want: ["allow", "workspace"] },
  { ws: "allow", def: "block", rules: [{ pattern: "Read", action: "warn" }], want: ["warn", "agent"] },
];

test("workspace default floor matches spec/policy.go", () => {
  for (const row of GO_TABLE) {
    const agent = { policies: { workspaceDefaultAction: row.ws, defaultAction: row.def, toolRules: row.rules ?? [] } };
    const d = evaluateToolPolicy("Read", agent);
    assert.deepEqual([d.action, d.source], row.want, JSON.stringify(row));
  }
});

test("a workspace default of allow never overrides the agent's stricter default", () => {
  // The control plane sends workspaceDefaultAction on every run, usually "allow".
  for (const def of ["block", "approve"]) {
    const d = evaluateToolPolicy("Write", { policies: { workspaceDefaultAction: "allow", defaultAction: def } });
    assert.equal(d.action, def);
  }
});
