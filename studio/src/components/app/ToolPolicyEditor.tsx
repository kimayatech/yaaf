import React, { useState } from "react";
import type { ToolPolicyAction, ToolPolicyRule } from "@yaaf-ai/react";
import { AlertTriangle, CheckCircle2, Plus, ShieldAlert, ShieldBan, Trash2 } from "lucide-react";
import { Badge, Button, Field, IconButton, Input, Select, Switch, cn } from "../../ui";

export const POLICY_ACTION_META: Record<
  ToolPolicyAction,
  { label: string; short: string; tone: "success" | "info" | "warning" | "danger"; description: string }
> = {
  allow: {
    label: "Allow",
    short: "Allow",
    tone: "success",
    description: "Runs the call.",
  },
  warn: {
    label: "Warn & allow",
    short: "Warn",
    tone: "info",
    description: "Runs the call, adds a warning to the trace and records it in the audit log.",
  },
  approve: {
    label: "Require approval",
    short: "Approve",
    tone: "warning",
    description: "Pauses the run until a person approves or rejects the call in chat, Slack or Teams.",
  },
  block: {
    label: "Block",
    short: "Block",
    tone: "danger",
    description: "Stops the call and tells the model why.",
  },
};

export const PolicyActionBadge: React.FC<{ action: ToolPolicyAction; className?: string }> = ({ action, className }) => {
  const m = POLICY_ACTION_META[action] ?? POLICY_ACTION_META.allow;
  const Icon =
    action === "block"
      ? ShieldBan
      : action === "approve"
        ? ShieldAlert
        : action === "warn"
          ? AlertTriangle
          : CheckCircle2;
  return (
    <Badge tone={m.tone} className={cn("inline-flex items-center gap-1", className)}>
      <Icon className="size-3" />
      {m.short}
    </Badge>
  );
};

/** Whether a pattern is a name of the shell, whose rules can be limited to some commands. */
export const isShellPattern = (pattern: string) => ["workspace:bash", "workspace_bash", "Bash"].includes(pattern.trim());

const PRESETS: Array<{ label: string; pattern: string; command?: string; action: ToolPolicyAction; reason: string }> = [
  { label: "Block all deletes (*:delete_*)", pattern: "*:delete_*", action: "block", reason: "Destructive delete operations are blocked" },
  { label: "Approve shell (workspace:bash)", pattern: "workspace:bash", action: "approve", reason: "Shell execution requires human approval" },
  { label: "Approve git push", pattern: "workspace:bash", command: "git push", action: "approve", reason: "Pushing requires human approval" },
  { label: "Warn on writes (*:write_*)", pattern: "*:write_*", action: "warn", reason: "Flag write operations for review" },
  { label: "Approve all GitHub (github:*)", pattern: "github:*", action: "approve", reason: "Require approval for GitHub actions" },
];

export interface ToolPolicyEditorProps {
  rules: ToolPolicyRule[];
  onChange: (next: ToolPolicyRule[]) => void;
  scope: "workspace" | "agent";
  readOnly?: boolean;
  /** Optional discovered tool names (`server:tool`) shown as quick-pick suggestions. */
  suggestions?: string[];
  testIdPrefix?: string;
}

/**
 * Rule builder for pattern-based tool governance (`allow` / `warn` / `approve` / `block`).
 * Supports glob wildcards (`github:*`, `*:delete_*`, `workspace:bash`). Most restrictive
 * matching rule wins (`block` > `approve` > `warn` > `allow`).
 */
export const ToolPolicyEditor: React.FC<ToolPolicyEditorProps> = ({
  rules,
  onChange,
  scope,
  readOnly = false,
  suggestions = [],
  testIdPrefix = "policy",
}) => {
  const [pattern, setPattern] = useState("");
  const [command, setCommand] = useState("");
  const [action, setAction] = useState<ToolPolicyAction>("approve");
  const [reason, setReason] = useState("");

  const addRule = (p = pattern, a = action, r = reason, c = command) => {
    const clean = p.trim();
    if (!clean) return;
    const nextRule: ToolPolicyRule = {
      id: `rule_${Date.now().toString(36)}_${Math.random().toString(36).slice(2, 6)}`,
      pattern: clean,
      command: (isShellPattern(clean) && c.trim()) || undefined,
      action: a,
      reason: r.trim() || undefined,
      scope,
      enabled: true,
    };
    onChange([...rules, nextRule]);
    if (p === pattern) {
      setPattern("");
      setCommand("");
      setReason("");
    }
  };

  const updateAt = (index: number, patch: Partial<ToolPolicyRule>) => {
    const next = [...rules];
    next[index] = { ...next[index], ...patch };
    onChange(next);
  };

  const removeAt = (index: number) => {
    onChange(rules.filter((_, i) => i !== index));
  };

  return (
    <div className="flex flex-col gap-3" data-testid={`${testIdPrefix}-rules-editor`}>
      {!readOnly && (
        <div className="flex flex-col gap-2.5 rounded-sm border border-line bg-subtle p-3">
          <div className="grid gap-2.5 md:grid-cols-[minmax(0,1fr)_190px_minmax(0,1fr)_auto] md:items-end">
            <Field label="Tool or pattern" htmlFor={`${testIdPrefix}-new-pattern`}>
              <Input
                id={`${testIdPrefix}-new-pattern`}
                data-testid={`${testIdPrefix}-rule-pattern`}
                className="font-mono"
                placeholder="e.g. github:*, *:delete_*, workspace:bash"
                value={pattern}
                onChange={(e) => setPattern(e.target.value)}
                onKeyDown={(e) => {
                  if (e.key === "Enter") {
                    e.preventDefault();
                    addRule();
                  }
                }}
              />
            </Field>
            <Field label="Action" htmlFor={`${testIdPrefix}-new-action`}>
              <Select
                id={`${testIdPrefix}-new-action`}
                data-testid={`${testIdPrefix}-rule-action`}
                value={action}
                onChange={(e) => setAction(e.target.value as ToolPolicyAction)}
              >
                <option value="allow">Allow</option>
                <option value="warn">Warn &amp; allow</option>
                <option value="approve">Require approval</option>
                <option value="block">Block</option>
              </Select>
            </Field>
            <Field label="Reason (optional)" htmlFor={`${testIdPrefix}-new-reason`}>
              <Input
                id={`${testIdPrefix}-new-reason`}
                data-testid={`${testIdPrefix}-rule-reason`}
                placeholder="Shown in chat & audit log"
                value={reason}
                onChange={(e) => setReason(e.target.value)}
                onKeyDown={(e) => {
                  if (e.key === "Enter") {
                    e.preventDefault();
                    addRule();
                  }
                }}
              />
            </Field>
            <Button
              type="button"
              variant="secondary"
              disabled={!pattern.trim()}
              onClick={() => addRule()}
              data-testid={`${testIdPrefix}-add-rule-btn`}
            >
              <Plus /> Add rule
            </Button>
          </div>
          {isShellPattern(pattern) && (
            <Field
              label="Command (optional)"
              htmlFor={`${testIdPrefix}-new-command`}
              hint="Limits the rule to matching commands. git push also matches git push --force. Leave it empty for every command."
            >
              <Input
                id={`${testIdPrefix}-new-command`}
                data-testid={`${testIdPrefix}-rule-command`}
                className="font-mono"
                placeholder="e.g. git push, rm -rf *"
                value={command}
                onChange={(e) => setCommand(e.target.value)}
                onKeyDown={(e) => {
                  if (e.key === "Enter") {
                    e.preventDefault();
                    addRule();
                  }
                }}
              />
            </Field>
          )}
          <div className="flex flex-wrap items-center gap-1.5 text-xs text-fg-muted">
            <span>Presets:</span>
            {PRESETS.map((pr) => (
              <button
                key={pr.label}
                type="button"
                onClick={() => addRule(pr.pattern, pr.action, pr.reason, pr.command ?? "")}
                className="cursor-pointer rounded-xs border border-line bg-surface px-2 py-0.5 font-mono text-[11px] text-fg-secondary hover:border-line-strong hover:text-fg"
              >
                + {pr.label}
              </button>
            ))}
            {suggestions.slice(0, 4).map((tool) => (
              <button
                key={tool}
                type="button"
                onClick={() => setPattern(tool)}
                className="cursor-pointer rounded-xs border border-line-subtle bg-surface px-2 py-0.5 font-mono text-[11px] text-accent-text hover:border-accent"
              >
                {tool}
              </button>
            ))}
          </div>
        </div>
      )}

      {rules.length === 0 ? (
        <div className="rounded-sm border border-dashed border-line px-4 py-5 text-center text-xs text-fg-muted">
          No {scope} tool rules yet. Tools that no rule matches get the default action.
        </div>
      ) : (
        <ul className="flex flex-col divide-y divide-line-subtle rounded-sm border border-line bg-surface" data-testid={`${testIdPrefix}-rules-list`}>
          {rules.map((r, i) => {
            const enabled = r.enabled !== false;
            return (
              <li
                key={r.id ?? `${r.pattern}-${i}`}
                data-testid={`${testIdPrefix}-rule-row`}
                className={cn("flex flex-wrap items-center gap-2.5 px-3 py-2.5", !enabled && "opacity-60")}
              >
                <PolicyActionBadge action={r.action} />
                {readOnly ? (
                  <>
                    <span className="font-mono text-[13px] font-medium text-fg">{r.pattern}</span>
                    {r.command && <span className="font-mono text-[13px] text-fg-secondary">{r.command}</span>}
                    {r.reason && <span className="min-w-0 flex-1 truncate text-xs text-fg-muted">{r.reason}</span>}
                  </>
                ) : (
                  <>
                    <Input
                      aria-label={`Pattern for rule ${i + 1}`}
                      className="w-48 font-mono"
                      value={r.pattern}
                      onChange={(e) => updateAt(i, { pattern: e.target.value })}
                    />
                    {(isShellPattern(r.pattern) || r.command) && (
                      <Input
                        aria-label={`Command for rule ${i + 1}`}
                        className="w-40 font-mono"
                        placeholder="Any command"
                        value={r.command ?? ""}
                        onChange={(e) => updateAt(i, { command: e.target.value || undefined })}
                      />
                    )}
                    <Select
                      aria-label={`Action for rule ${i + 1}`}
                      className="w-44"
                      value={r.action}
                      onChange={(e) => updateAt(i, { action: e.target.value as ToolPolicyAction })}
                    >
                      <option value="allow">Allow</option>
                      <option value="warn">Warn &amp; allow</option>
                      <option value="approve">Require approval</option>
                      <option value="block">Block</option>
                    </Select>
                    <Input
                      aria-label={`Reason for rule ${i + 1}`}
                      className="min-w-36 flex-1"
                      placeholder="Reason…"
                      value={r.reason ?? ""}
                      onChange={(e) => updateAt(i, { reason: e.target.value })}
                    />
                    <Switch
                      checked={enabled}
                      onCheckedChange={(v) => updateAt(i, { enabled: v })}
                      aria-label={`Enable rule ${r.pattern}`}
                    />
                    <IconButton
                      label={`Delete rule ${r.pattern}`}
                      size="sm"
                      icon={<Trash2 />}
                      onClick={() => removeAt(i)}
                    />
                  </>
                )}
              </li>
            );
          })}
        </ul>
      )}
    </div>
  );
};
