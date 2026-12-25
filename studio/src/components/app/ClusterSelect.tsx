import React from "react";
import { useClusters } from "../../api/hooks";
import { Select } from "../../ui";

/** Picks where runs execute: "local" (the built-in cluster) or a fleet cluster id. */
export const ClusterSelect: React.FC<{
  id: string;
  value: string;
  onChange: (clusterId: string) => void;
  className?: string;
  "aria-label"?: string;
  "data-testid"?: string;
}> = ({ value, onChange, ...props }) => {
  const clusters = useClusters();
  const remote = (clusters.data ?? []).filter((c) => c.id !== "local");
  return (
    <Select {...props} value={value} onChange={(e) => onChange(e.target.value)}>
      <option value="local">Built-in</option>
      {/* A cluster is unlisted between a control plane restart and its reconnect. */}
      {value !== "local" && !remote.some((c) => c.id === value) && (
        <option value={value}>{clusters.data ? `${value} (not connected)` : value}</option>
      )}
      {remote.map((c) => (
        <option key={c.id} value={c.id}>
          {c.name} ({c.status})
        </option>
      ))}
    </Select>
  );
};
