import React from "react";
import { cn } from "./cn";

/** Placeholder block shown while content loads. */
export const Skeleton: React.FC<React.HTMLAttributes<HTMLDivElement>> = ({ className, ...props }) => (
  <div aria-hidden className={cn("animate-pulse rounded-sm bg-subtle", className)} {...props} />
);

export interface EmptyStateProps {
  icon?: React.ReactNode;
  title: string;
  description?: React.ReactNode;
  /** Primary next step, usually a Button. */
  action?: React.ReactNode;
  className?: string;
}

/** Explains why a view is empty and offers the next step. */
export const EmptyState: React.FC<EmptyStateProps> = ({ icon, title, description, action, className }) => (
  <div className={cn("flex flex-col items-center justify-center gap-3 px-6 py-12 text-center", className)}>
    {icon ? (
      <div className="flex size-10 items-center justify-center rounded-md border border-line bg-surface text-fg-muted shadow-sm [&_svg]:size-5">
        {icon}
      </div>
    ) : null}
    <div className="flex max-w-sm flex-col gap-1">
      <h3 className="text-sm font-semibold text-fg">{title}</h3>
      {description ? <p className="text-[13px] text-fg-secondary">{description}</p> : null}
    </div>
    {action ? <div className="mt-1">{action}</div> : null}
  </div>
);

/** Keyboard key hint, e.g. <Kbd>⌘K</Kbd>. */
export const Kbd: React.FC<{ children: React.ReactNode; className?: string }> = ({ children, className }) => (
  <kbd
    className={cn(
      "inline-flex h-5 min-w-5 items-center justify-center rounded-xs border border-line bg-subtle px-1",
      "font-mono text-[11px] text-fg-muted",
      className,
    )}
  >
    {children}
  </kbd>
);
