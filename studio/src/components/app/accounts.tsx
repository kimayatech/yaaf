import React from "react";
import { Link } from "@tanstack/react-router";
import type { AccountLimits } from "@yaaf-ai/react";
import { useAccounts } from "../../api/hooks";
import { parseLimit } from "../../lib/limits";
import { Field, Input, Select } from "../../ui";

const ALL_ACCOUNTS = { limit: 500 };

/** The end user, with their customer account below if they have one. */
export const EndUserCell: React.FC<{ endUserId?: string; accountId?: string }> = ({ endUserId, accountId }) => (
  <div className="flex min-w-0 flex-col font-mono">
    <span className="truncate text-xs text-fg-secondary">{endUserId}</span>
    {accountId && <span className="truncate text-[11px] text-fg-muted">{accountId}</span>}
  </div>
);

export const AccountLink: React.FC<{ id: string }> = ({ id }) => (
  <Link to="/accounts/$accountId" params={{ accountId: id }} className="font-mono text-xs text-accent-text hover:underline">
    {id}
  </Link>
);

/** Narrows a list to one customer account. Hidden while the workspace has none. */
export const AccountFilter: React.FC<{ value?: string; onChange: (id: string | undefined) => void }> = ({ value, onChange }) => {
  const accounts = useAccounts(ALL_ACCOUNTS).data?.items ?? [];
  if (!accounts.length && !value) return null;
  return (
    <Select aria-label="Customer account" className="w-48" value={value ?? ""} onChange={(e) => onChange(e.target.value || undefined)} data-testid="account-filter">
      <option value="">All accounts</option>
      {value && !accounts.some((a) => a.id === value) && <option value={value}>{value}</option>}
      {accounts.map((a) => (
        <option key={a.id} value={a.id}>
          {a.name || a.id}
        </option>
      ))}
    </Select>
  );
};

export interface AccountLimitInputs {
  perMinute: string;
  perDay: string;
  budget: string;
}

/** With `inherits`, an empty field and a 0 differ: the first takes the workspace's limit. */
export function accountLimitInputs(l: AccountLimits | undefined, inherits: boolean): AccountLimitInputs {
  const text = (v: number | undefined) => (v === undefined || (v === 0 && !inherits) ? "" : String(v));
  return { perMinute: text(l?.runsPerMinute), perDay: text(l?.runsPerDay), budget: text(l?.monthlyBudgetUsd) };
}

/** Null while one of the inputs isn't a limit. */
export function parseAccountLimits(v: AccountLimitInputs, inherits: boolean): AccountLimits | null {
  const out: AccountLimits = {};
  for (const [field, text, whole] of [
    ["runsPerMinute", v.perMinute, true],
    ["runsPerDay", v.perDay, true],
    ["monthlyBudgetUsd", v.budget, false],
  ] as const) {
    const n = parseLimit(text, whole);
    if (n === null) return null;
    if (text.trim() !== "" || !inherits) out[field] = n;
  }
  return out;
}

/** The three limits of a customer account. `inherited` is what an empty field stands for. */
export const AccountLimitFields: React.FC<{
  idPrefix: string;
  value: AccountLimitInputs;
  onChange: (v: AccountLimitInputs) => void;
  inherited?: AccountLimits;
}> = ({ idPrefix, value, onChange, inherited }) => {
  const field = (key: keyof AccountLimitInputs, label: string, whole: boolean, base: number | undefined, none: string, hint?: string) => {
    const bad = parseLimit(value[key], whole) === null;
    return (
      <Field label={label} htmlFor={`${idPrefix}-${key}`} hint={hint} error={bad ? (whole ? "Enter a whole number of 0 or more." : "Enter an amount of 0 or more.") : undefined}>
        <Input
          id={`${idPrefix}-${key}`}
          data-testid={`${idPrefix}-${key}`}
          inputMode={whole ? "numeric" : "decimal"}
          placeholder={base ? `${base} (default)` : none}
          value={value[key]}
          aria-invalid={bad || undefined}
          onChange={(e) => onChange({ ...value, [key]: e.target.value })}
        />
      </Field>
    );
  };
  return (
    <div className="grid gap-4 md:grid-cols-3">
      {field("perMinute", "Runs per minute", true, inherited?.runsPerMinute, "No limit")}
      {field("perDay", "Runs per day", true, inherited?.runsPerDay, "No limit", "Resets at midnight UTC")}
      {field("budget", "Monthly budget (USD)", false, inherited?.monthlyBudgetUsd, "No budget", "Calendar month, UTC")}
    </div>
  );
};
