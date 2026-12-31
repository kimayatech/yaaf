// Unit tests for worker-claude's confinement and policy helpers.
// Run after building: npm --workspace=@yaaf-ai/worker-claude test
import { test } from "node:test";
import assert from "node:assert/strict";
import * as fs from "node:fs";
import * as os from "node:os";
import * as path from "node:path";
import {
  checkGlobPattern,
  confinePath,
  confineToolInput,
  decideToolUse,
  globStaticPrefix,
  permit,
  preToolUseDecision,
  staticallyBlockedTools,
} from "../dist/confine.js";

function sandbox() {
  const base = fs.realpathSync(fs.mkdtempSync(path.join(os.tmpdir(), "yaaf-confine-")));
  const ws = path.join(base, "ws");
  const outside = path.join(base, "outside");
  fs.mkdirSync(ws);
  fs.mkdirSync(outside);
  fs.writeFileSync(path.join(outside, "secret"), "s");
  fs.writeFileSync(path.join(ws, "a.txt"), "a");
  return { base, ws, outside, done: () => fs.rmSync(base, { recursive: true, force: true }) };
}

test("paths inside the workspace are canonicalised", () => {
  const s = sandbox();
  try {
    fs.mkdirSync(path.join(s.ws, "sub"));
    fs.symlinkSync(path.join(s.ws, "sub"), path.join(s.ws, "inlink"));
    assert.deepEqual(confinePath(s.ws, "a.txt"), { ok: true, path: path.join(s.ws, "a.txt") });
    assert.deepEqual(confinePath(s.ws, "./sub/../a.txt"), { ok: true, path: path.join(s.ws, "a.txt") });
    assert.deepEqual(confinePath(s.ws, "inlink/new.txt"), { ok: true, path: path.join(s.ws, "sub", "new.txt") });
    assert.deepEqual(confinePath(s.ws, path.join(s.ws, "new", "deep.txt")), { ok: true, path: path.join(s.ws, "new", "deep.txt") });
  } finally {
    s.done();
  }
});

test("escapes are refused", () => {
  const s = sandbox();
  try {
    fs.symlinkSync(s.outside, path.join(s.ws, "dirlink"));
    // Dangling link: its target does not exist yet, so realpath would fail.
    fs.symlinkSync(path.join(s.outside, "authorized_keys"), path.join(s.ws, "out"));
    // A chain: link -> link -> outside.
    fs.symlinkSync(path.join(s.ws, "out"), path.join(s.ws, "chain"));
    for (const v of ["../outside/secret", "/etc/passwd", "~/.ssh/id_rsa", "~", "dirlink/secret", "out", "chain", "dirlink/new/file", "a\0b"]) {
      const r = confinePath(s.ws, v);
      assert.equal(r.ok, false, `${JSON.stringify(v)} was allowed: ${JSON.stringify(r)}`);
    }
  } finally {
    s.done();
  }
});

test("empty workspace fails closed", () => {
  assert.equal(confinePath("", "a.txt").ok, false);
  assert.equal(confineToolInput("Read", { file_path: "a.txt" }, "").ok, false);
  assert.equal(confineToolInput("Glob", { pattern: "*.ts" }, "").ok, false);
});

test("symlink loops are refused, not hung on", () => {
  const s = sandbox();
  try {
    fs.symlinkSync(path.join(s.ws, "l2"), path.join(s.ws, "l1"));
    fs.symlinkSync(path.join(s.ws, "l1"), path.join(s.ws, "l2"));
    assert.equal(confinePath(s.ws, "l1/x").ok, false);
  } finally {
    s.done();
  }
});

test("glob patterns", () => {
  for (const ok of ["**/*.ts", "src/*.js", "a?c", "[ab].txt", "*.md"]) assert.equal(checkGlobPattern(ok), null, ok);
  for (const bad of ["{..,a}/**/*", "*.ts /etc/passwd", "a,../secret", "../x", "/etc/*", "~/x", "a\\..\\b", "x/../../y", "C:/x"]) {
    assert.notEqual(checkGlobPattern(bad), null, bad);
  }
});

test("tool input is rewritten to canonical paths", () => {
  const s = sandbox();
  try {
    const r = confineToolInput("Write", { file_path: "notes/../b.txt", content: "x" }, s.ws);
    assert.deepEqual(r, { ok: true, updatedInput: { file_path: path.join(s.ws, "b.txt"), content: "x" } });
    const g = confineToolInput("Glob", { pattern: "**/*.txt" }, s.ws);
    assert.equal(g.ok, true);
    assert.equal(g.updatedInput.path, s.ws, "Glob without a path is pinned to the workspace");
    assert.equal(confineToolInput("Grep", { pattern: "x", glob: "{a,../b}" }, s.ws).ok, false);
    assert.equal(confineToolInput("Grep", { pattern: "..", path: "." }, s.ws).ok, true, "Grep's regex is not a path");
    assert.equal(confineToolInput("Read", { file_path: 42 }, s.ws).ok, false);
  } finally {
    s.done();
  }
});

function agentWith(policies) {
  return { tools: { builtIn: { memory: false, workspace: { enabled: true } } }, policies };
}

test("tool policies govern built-in tools", () => {
  const s = sandbox();
  try {
    const opts = (policies, events = []) => ({
      enabledTools: ["Read", "Write", "Edit", "Glob", "Grep"],
      workspaceDir: s.ws,
      agent: agentWith(policies),
      emit: (type, payload) => events.push({ type, payload }),
    });
    const read = { file_path: "a.txt" };

    assert.equal(decideToolUse("Read", read, opts({})).behavior, "allow");
    assert.equal(decideToolUse("Bash", { command: "id" }, opts({})).behavior, "deny", "tools the spec does not enable");
    assert.equal(decideToolUse("mcp__yaaf__workspace_read_file", {}, opts({ defaultAction: "block" })).behavior, "allow", "MCP tools are governed by the proxy");

    assert.equal(decideToolUse("Read", read, opts({ blockedTools: ["Read"] })).behavior, "deny");
    assert.equal(decideToolUse("Write", { file_path: "b" }, opts({ blockedTools: ["workspace:*"] })).behavior, "deny", "workspace aliases match");
    assert.equal(decideToolUse("Read", read, opts({ allowedTools: ["Glob"] })).behavior, "deny");
    assert.equal(decideToolUse("Read", read, opts({ allowedTools: ["Read"] })).behavior, "allow", "allowlisting one name admits the tool");
    assert.equal(decideToolUse("Read", read, opts({ allowedTools: ["workspace:read_file"] })).behavior, "allow");
    assert.equal(decideToolUse("Read", read, opts({ defaultAction: "block" })).behavior, "deny");
    assert.equal(decideToolUse("Read", read, opts({ defaultAction: "block", toolRules: [{ pattern: "Read", action: "allow" }] })).behavior, "allow");
    assert.equal(
      decideToolUse("Edit", { file_path: "a.txt" }, opts({ toolRules: [{ pattern: "workspace:write_file", action: "block", scope: "workspace" }] })).behavior,
      "deny",
    );
    assert.equal(decideToolUse("Read", read, opts({ toolRules: [{ pattern: "Read", action: "block", enabled: false }] })).behavior, "allow", "disabled rules are skipped");

    const approve = decideToolUse("Write", { file_path: "b" }, opts({ approvals: { requireApprovalFor: ["Write"] } }));
    assert.equal(approve.behavior, "approve");
    assert.equal(decideToolUse("Write", { file_path: "b" }, opts({ toolRules: [{ pattern: "workspace_*", action: "approve" }] })).behavior, "approve");
    assert.equal(decideToolUse("Write", { file_path: "../b" }, opts({ approvals: { requireApprovalFor: ["Write"] } })).behavior, "deny", "nobody is asked about what can't be done");

    // The workspace default is a floor an agent allow rule cannot loosen.
    assert.equal(
      decideToolUse("Read", read, opts({ workspaceDefaultAction: "block", toolRules: [{ pattern: "Read", action: "allow", scope: "agent" }] })).behavior,
      "deny",
    );

    const events = [];
    const warned = decideToolUse("Read", read, opts({ toolRules: [{ pattern: "Read", action: "warn" }] }, events));
    assert.equal(warned.behavior, "allow");
    assert.equal(events[0]?.type, "policy.warning");
    const blockedEvents = [];
    decideToolUse("Read", read, opts({ blockedTools: ["Read"] }, blockedEvents));
    assert.equal(blockedEvents[0]?.type, "policy.blocked");
  } finally {
    s.done();
  }
});

test("glob patterns may not walk through a symlink out of the workspace", () => {
  const s = sandbox();
  try {
    fs.symlinkSync(s.outside, path.join(s.ws, "dirlink"));
    fs.mkdirSync(path.join(s.ws, "sub"));
    fs.symlinkSync(path.join(s.ws, "sub"), path.join(s.ws, "inlink"));
    assert.equal(globStaticPrefix("dirlink/*.txt"), "dirlink");
    assert.equal(globStaticPrefix("./a/b/**/*.ts"), "a/b");
    assert.equal(globStaticPrefix("**/x"), "");
    assert.equal(globStaticPrefix("a/b.txt"), "a/b.txt");
    for (const pattern of ["dirlink/*", "dirlink/**/*", "dirlink/secret", "./dirlink/*.txt"]) {
      assert.equal(confineToolInput("Glob", { pattern }, s.ws).ok, false, pattern);
      assert.equal(confineToolInput("Grep", { pattern: "s", glob: pattern }, s.ws).ok, false, `Grep glob ${pattern}`);
    }
    // The prefix is resolved against the confined search path.
    assert.equal(confineToolInput("Glob", { pattern: "../outside/*", path: "sub" }, s.ws).ok, false);
    assert.equal(confineToolInput("Glob", { pattern: "inlink/*", path: "." }, s.ws).ok, true, "links inside the workspace are fine");
    assert.equal(confineToolInput("Glob", { pattern: "sub/*.txt" }, s.ws).ok, true);
    assert.equal(confineToolInput("Glob", { pattern: "**/*.txt" }, s.ws).ok, true);
  } finally {
    s.done();
  }
});

test("the PreToolUse hook enforces policy and confinement on every call", () => {
  const s = sandbox();
  try {
    const opts = (policies, events = []) => ({
      enabledTools: ["Read", "Write", "Edit", "Glob", "Grep", "Bash"],
      workspaceDir: s.ws,
      agent: agentWith(policies),
      emit: (type, payload) => events.push({ type, payload }),
    });
    const events = [];
    const blocked = preToolUseDecision("Read", { file_path: "a.txt" }, opts({ toolRules: [{ pattern: "Read", action: "block" }] }, events));
    assert.equal(blocked.hookSpecificOutput.permissionDecision, "deny");
    assert.match(blocked.hookSpecificOutput.permissionDecisionReason, /blocked by policy/);
    assert.equal(events[0]?.type, "policy.blocked");

    const escape = preToolUseDecision("Read", { file_path: "/etc/passwd" }, opts({}));
    assert.equal(escape.hookSpecificOutput.permissionDecision, "deny");
    const grep = preToolUseDecision("Grep", { pattern: "x", path: "/etc" }, opts({}));
    assert.equal(grep.hookSpecificOutput.permissionDecision, "deny");
    assert.equal(preToolUseDecision("WebFetch", { url: "https://example.com" }, opts({})).hookSpecificOutput.permissionDecision, "deny");
    assert.equal(
      preToolUseDecision("Bash", { command: "ls" }, opts({ toolRules: [{ pattern: "workspace:bash", action: "block" }] })).hookSpecificOutput.permissionDecision,
      "deny",
      "read-only Bash is checked too",
    );
    // A workspace default of allow does not loosen the agent's default.
    assert.equal(
      preToolUseDecision("Glob", { pattern: "*" }, opts({ workspaceDefaultAction: "allow", defaultAction: "block" })).hookSpecificOutput.permissionDecision,
      "deny",
    );

    // Allowed calls go on to canUseTool with canonical paths.
    const ok = preToolUseDecision("Read", { file_path: "./a.txt" }, opts({}));
    assert.equal(ok.hookSpecificOutput.permissionDecision, "ask");
    assert.deepEqual(ok.hookSpecificOutput.updatedInput, { file_path: path.join(s.ws, "a.txt") });
    // yaaf's MCP tools are left to the proxy.
    assert.deepEqual(preToolUseDecision("mcp__yaaf__workspace_read_file", { path: "a.txt" }, opts({ defaultAction: "block" })), {});
  } finally {
    s.done();
  }
});

test("statically blocked built-in tools are disallowed up front", () => {
  const tools = ["Read", "Glob", "Grep", "Write", "Edit", "Bash"];
  assert.deepEqual(staticallyBlockedTools(tools, agentWith({})), []);
  assert.deepEqual(staticallyBlockedTools(tools, agentWith({ toolRules: [{ pattern: "Read", action: "block" }] })), ["Read"]);
  assert.deepEqual(staticallyBlockedTools(tools, agentWith({ blockedTools: ["workspace:read_file"] })), ["Read", "Grep"]);
  assert.deepEqual(staticallyBlockedTools(tools, agentWith({ toolRules: [{ pattern: "Write", action: "approve" }] })), [], "approval is not a static block");
  assert.deepEqual(staticallyBlockedTools(tools, agentWith({ defaultAction: "block", workspaceDefaultAction: "allow" })), tools);
});

test("a call that needs approval waits for the agent plane's answer", async () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "yaaf-permit-"));
  try {
    const root = fs.realpathSync(dir);
    const asked = [];
    const opts = { enabledTools: ["Bash", "Write"], workspaceDir: dir, agent: agentWith({ approvals: { requireApprovalFor: ["workspace_bash", "Write"] } }) };
    const say = (verdict) => async (names, input) => {
      asked.push([names, input]);
      if (verdict instanceof Error) throw verdict;
      return verdict;
    };
    const bash = { command: "make" };
    assert.deepEqual(await permit("Bash", bash, opts, say({ allowed: true })), { behavior: "allow", updatedInput: bash });
    assert.deepEqual(asked, [[["Bash", "workspace_bash"], bash]]);
    assert.deepEqual(await permit("Bash", bash, opts, say({ allowed: true, args: { command: "make -n" } })), { behavior: "allow", updatedInput: { command: "make -n" } });
    assert.deepEqual(await permit("Bash", bash, opts, say({ allowed: false, message: "not today" })), { behavior: "deny", message: "not today" });
    assert.match((await permit("Bash", bash, opts, say(new Error("gone")))).message, /asking for it failed: gone/);
    const write = { file_path: "a.txt", content: "x" };
    assert.deepEqual((await permit("Write", write, opts, say({ allowed: true }))).updatedInput, { ...write, file_path: path.join(root, "a.txt") });
    assert.equal((await permit("Write", write, opts, say({ allowed: true, args: { ...write, file_path: "/etc/passwd" } }))).behavior, "deny", "an edited path is confined too");
    asked.length = 0;
    assert.equal((await permit("Bash", bash, { ...opts, agent: agentWith({}) }, say({ allowed: false }))).behavior, "allow");
    assert.equal((await permit("Bash", bash, { ...opts, agent: agentWith({ blockedTools: ["Bash"] }) }, say({ allowed: true }))).behavior, "deny");
    assert.deepEqual(asked, [], "only asked when the rules want approval");
  } finally {
    fs.rmSync(dir, { recursive: true, force: true });
  }
});

test("the agent plane decides about each command when rules name some", () => {
  const rule = (action, more) => ({ pattern: "workspace:bash", action, ...more });
  const opts = (toolRules) => ({ enabledTools: ["Bash", "Read"], workspaceDir: os.tmpdir(), agent: agentWith({ toolRules }) });
  const bash = (rules) => decideToolUse("Bash", { command: "git push" }, opts(rules)).behavior;
  assert.equal(bash([rule("block", { command: "git push" })]), "approve");
  assert.equal(bash([rule("block"), rule("allow", { command: "ls" })]), "approve");
  assert.equal(bash([rule("block", { command: "git push", enabled: false })]), "allow");
  assert.equal(decideToolUse("Read", { file_path: "a" }, opts([{ pattern: "*", command: "ls", action: "block" }])).behavior, "allow");
  assert.deepEqual(staticallyBlockedTools(["Bash"], agentWith({ toolRules: [rule("block"), rule("allow", { command: "ls" })] })), []);
  assert.deepEqual(staticallyBlockedTools(["Bash"], agentWith({ toolRules: [rule("block")] })), ["Bash"]);
});
