import React from "react";
import type { WorkStatus } from "@yaaf-ai/react";
import { Badge } from "../../ui";

const TONE = { working: "info", needs_you: "warning", ready: "success", done: "neutral", cancelled: "neutral" } as const;
const LABEL: Record<WorkStatus, string> = { working: "Working", needs_you: "Needs you", ready: "Ready", done: "Done", cancelled: "Cancelled" };

export const WorkStatusBadge: React.FC<{ status: WorkStatus }> = ({ status }) => (
  <Badge tone={TONE[status]} dot data-testid="work-status">
    {LABEL[status]}
  </Badge>
);
