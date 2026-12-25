import React from "react";
import { cn } from "./cn";

export const Card: React.FC<React.HTMLAttributes<HTMLDivElement>> = ({ className, ...props }) => (
  <div className={cn("rounded-md border border-line bg-surface shadow-sm", className)} {...props} />
);

export interface CardHeaderProps {
  title: React.ReactNode;
  description?: React.ReactNode;
  actions?: React.ReactNode;
  className?: string;
}

export const CardHeader: React.FC<CardHeaderProps> = ({ title, description, actions, className }) => (
  <div className={cn("flex items-start justify-between gap-4 border-b border-line-subtle px-4 py-3", className)}>
    <div className="flex min-w-0 flex-col gap-0.5">
      <h3 className="text-sm font-semibold text-fg">{title}</h3>
      {description ? <p className="text-xs text-fg-muted">{description}</p> : null}
    </div>
    {actions ? <div className="flex shrink-0 items-center gap-2">{actions}</div> : null}
  </div>
);

export const CardBody: React.FC<React.HTMLAttributes<HTMLDivElement>> = ({ className, ...props }) => (
  <div className={cn("p-4", className)} {...props} />
);

export interface StatTileProps {
  label: string;
  value: React.ReactNode;
  hint?: React.ReactNode;
  icon?: React.ReactNode;
  className?: string;
  "data-testid"?: string;
}

/** A single KPI with label, value and an optional hint line. */
export const StatTile: React.FC<StatTileProps> = ({ label, value, hint, icon, className, ...rest }) => (
  <Card className={cn("flex flex-col gap-1.5 p-4", className)} data-testid={rest["data-testid"]}>
    <div className="flex items-center justify-between text-xs font-medium text-fg-muted">
      <span>{label}</span>
      {icon ? <span className="text-fg-disabled [&_svg]:size-4">{icon}</span> : null}
    </div>
    <div className="font-mono text-2xl font-semibold tabular-nums tracking-tight text-fg">{value}</div>
    {hint ? <div className="text-xs text-fg-muted">{hint}</div> : null}
  </Card>
);

/** Two-column label/value list for detail panels. */
export const KeyValue: React.FC<{ items: [React.ReactNode, React.ReactNode][]; className?: string }> = ({
  items,
  className,
}) => (
  <dl className={cn("grid grid-cols-[minmax(110px,max-content)_1fr] gap-x-6 gap-y-2.5 text-[13px]", className)}>
    {items.map(([k, v], i) => (
      <React.Fragment key={i}>
        <dt className="text-fg-muted">{k}</dt>
        <dd className="min-w-0 break-words text-fg">{v}</dd>
      </React.Fragment>
    ))}
  </dl>
);
