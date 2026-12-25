import React, { useMemo } from "react";
import type { AgentSpec } from "@yaaf-ai/react";
import { DiffView, cn } from "../../ui";
import { normalizeSpec, specFieldChanges, stripServerFields, type FieldChange } from "../../lib/spec";

/** Table of changed fields (name, model, harness, tools, …). Renders nothing when none changed. */
export const SpecFieldTable: React.FC<{ fields: FieldChange[]; beforeLabel: string; afterLabel: string }> = ({ fields, beforeLabel, afterLabel }) =>
  fields.length === 0 ? null : (
    <div className="overflow-x-auto rounded-md border border-line">
      <table className="w-full text-left text-[13px]" data-testid="spec-field-changes">
        <thead className="bg-canvas text-xs text-fg-muted">
          <tr className="border-b border-line-subtle">
            <th className="px-3 py-1.5 font-medium">Field</th>
            <th className="px-3 py-1.5 font-medium">{beforeLabel}</th>
            <th className="px-3 py-1.5 font-medium">{afterLabel}</th>
          </tr>
        </thead>
        <tbody className="divide-y divide-line-subtle">
          {fields.map((f) => (
            <tr key={f.field}>
              <td className="whitespace-nowrap px-3 py-1.5 font-medium text-fg">{f.field}</td>
              <td className="break-all px-3 py-1.5 text-fg-muted line-through decoration-danger/50">{f.before}</td>
              <td className="break-all px-3 py-1.5 text-fg">{f.after}</td>
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  );

/**
 * Readable, field-level summary of what changes between two specs: a table of changed fields,
 * a text diff of the instructions, and the full JSON diff behind a disclosure.
 */
export const SpecChanges: React.FC<{
  before?: AgentSpec;
  after?: AgentSpec;
  beforeLabel: string;
  afterLabel: string;
  className?: string;
}> = ({ before, after, beforeLabel, afterLabel, className }) => {
  const fields = useMemo(() => specFieldChanges(before, after), [before, after]);
  const insBefore = normalizeSpec(before).instructions.system;
  const insAfter = normalizeSpec(after).instructions.system;
  const insChanged = insBefore !== insAfter;
  const jsonBefore = useMemo(() => JSON.stringify(stripServerFields(before) ?? {}, null, 2), [before]);
  const jsonAfter = useMemo(() => JSON.stringify(stripServerFields(after) ?? {}, null, 2), [after]);
  const anyChange = fields.length > 0 || insChanged || jsonBefore !== jsonAfter;

  return (
    <div className={cn("flex flex-col gap-3", className)} data-testid="spec-changes">
      {!anyChange ? (
        <p className="rounded-sm border border-line-subtle bg-subtle px-3 py-4 text-center text-[13px] text-fg-muted">No differences.</p>
      ) : (
        <>
          <SpecFieldTable fields={fields} beforeLabel={beforeLabel} afterLabel={afterLabel} />
          {insChanged && (
            <div className="flex flex-col gap-1.5">
              <span className="text-xs font-medium text-fg-secondary">Instructions</span>
              <DiffView before={insBefore} after={insAfter} beforeLabel={beforeLabel} afterLabel={afterLabel} className="max-h-60" />
            </div>
          )}
          {fields.length === 0 && !insChanged && (
            <p className="text-xs text-fg-muted">Only advanced fields changed. See the full JSON diff below.</p>
          )}
          <details className="text-xs text-fg-muted">
            <summary className="cursor-pointer select-none">Full JSON diff</summary>
            <DiffView before={jsonBefore} after={jsonAfter} beforeLabel={beforeLabel} afterLabel={afterLabel} className="mt-2 max-h-72" />
          </details>
        </>
      )}
    </div>
  );
};
