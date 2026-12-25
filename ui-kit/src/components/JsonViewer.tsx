import React, { useState } from "react";
import { cx } from "./cx.js";

export interface JsonViewerProps {
  /** Any JSON-like value. Circular references are shown as [Circular]. */
  data: unknown;
  /** Levels expanded on first render. 0 = everything collapsed. Default 1. */
  defaultExpandDepth?: number;
  /** Optional label for the root node, e.g. "args". */
  rootLabel?: string;
  className?: string;
  "aria-label"?: string;
}

/** Read-only, collapsible JSON tree. Every container is a disclosure button. */
export const JsonViewer: React.FC<JsonViewerProps> = ({
  data,
  defaultExpandDepth = 1,
  rootLabel,
  className,
  ...rest
}) => (
  <div role="group" aria-label={rest["aria-label"] ?? "JSON value"} className={cx("yaaf-json", className)}>
    <ul className="yaaf-json-list yaaf-json-root">
      <JsonNode name={rootLabel} value={data} depth={0} defaultExpandDepth={defaultExpandDepth} ancestors={[]} />
    </ul>
  </div>
);

interface JsonNodeProps {
  name?: string | number;
  value: unknown;
  depth: number;
  defaultExpandDepth: number;
  ancestors: readonly object[];
}

const JsonNode: React.FC<JsonNodeProps> = ({ name, value, depth, defaultExpandDepth, ancestors }) => {
  const [open, setOpen] = useState(depth < defaultExpandDepth);

  const keyLabel =
    name === undefined ? null : (
      <>
        <span className={typeof name === "number" ? "yaaf-json-index" : "yaaf-json-key"}>
          {typeof name === "number" ? name : JSON.stringify(name)}
        </span>
        <span className="yaaf-json-punct">: </span>
      </>
    );

  const isContainer = value !== null && typeof value === "object" && !(value instanceof Date);
  if (!isContainer) {
    return (
      <li className="yaaf-json-row">
        {keyLabel}
        <JsonPrimitive value={value} />
      </li>
    );
  }

  const obj = value as object;
  if (ancestors.includes(obj)) {
    return (
      <li className="yaaf-json-row">
        {keyLabel}
        <span className="yaaf-json-circular">[Circular]</span>
      </li>
    );
  }

  const isArray = Array.isArray(obj);
  const entries: Array<[string | number, unknown]> = isArray
    ? (obj as unknown[]).map((v, i) => [i, v])
    : Object.entries(obj as Record<string, unknown>);
  const [openBracket, closeBracket] = isArray ? ["[", "]"] : ["{", "}"];

  if (entries.length === 0) {
    return (
      <li className="yaaf-json-row">
        {keyLabel}
        <span className="yaaf-json-punct">
          {openBracket}
          {closeBracket}
        </span>
      </li>
    );
  }

  const count = entries.length;
  const summary = isArray ? `${count} item${count === 1 ? "" : "s"}` : `${count} key${count === 1 ? "" : "s"}`;
  const nextAncestors = [...ancestors, obj];

  return (
    <li className="yaaf-json-row">
      <button type="button" className="yaaf-json-toggle" aria-expanded={open} onClick={() => setOpen((v) => !v)}>
        <span aria-hidden="true" className="yaaf-json-caret" data-open={open || undefined} />
        {keyLabel}
        <span className="yaaf-json-punct">{openBracket}</span>
        {open ? null : (
          <>
            <span className="yaaf-json-summary">{summary}</span>
            <span className="yaaf-json-punct">{closeBracket}</span>
          </>
        )}
      </button>
      {open ? (
        <>
          <ul className="yaaf-json-list">
            {entries.map(([k, v]) => (
              <JsonNode
                key={String(k)}
                name={k}
                value={v}
                depth={depth + 1}
                defaultExpandDepth={defaultExpandDepth}
                ancestors={nextAncestors}
              />
            ))}
          </ul>
          <span className="yaaf-json-punct yaaf-json-close">{closeBracket}</span>
        </>
      ) : null}
    </li>
  );
};

const JsonPrimitive: React.FC<{ value: unknown }> = ({ value }) => {
  if (value === null) return <span className="yaaf-json-null">null</span>;
  if (value instanceof Date) return <span className="yaaf-json-string">{JSON.stringify(value.toISOString())}</span>;
  switch (typeof value) {
    case "string":
      return <span className="yaaf-json-string">{JSON.stringify(value)}</span>;
    case "number":
    case "bigint":
      return <span className="yaaf-json-number">{String(value)}</span>;
    case "boolean":
      return <span className="yaaf-json-boolean">{String(value)}</span>;
    case "undefined":
      return <span className="yaaf-json-null">undefined</span>;
    case "function":
      return <span className="yaaf-json-null">[Function]</span>;
    default:
      return <span className="yaaf-json-null">{String(value)}</span>;
  }
};
