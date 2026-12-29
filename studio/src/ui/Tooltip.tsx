import React from "react";
import { Tooltip as T } from "radix-ui";
import { cn } from "./cn";

export const TooltipProvider: React.FC<{ children: React.ReactNode }> = ({ children }) => (
  <T.Provider delayDuration={300} skipDelayDuration={150}>
    {children}
  </T.Provider>
);

export interface TooltipProps {
  content: React.ReactNode;
  children: React.ReactElement;
  side?: "top" | "right" | "bottom" | "left";
  /** Optional keyboard shortcut shown beside the label. */
  shortcut?: string;
}

export const Tooltip: React.FC<TooltipProps> = ({ content, children, side = "top", shortcut }) => (
  <T.Root>
    <T.Trigger asChild>{children}</T.Trigger>
    <T.Portal>
      <T.Content
        side={side}
        sideOffset={6}
        className={cn(
          "z-[var(--yaaf-z-tooltip)] flex items-center gap-2 rounded-sm bg-inverse px-2 py-1",
          "text-xs font-medium text-fg-inverse shadow-popover animate-fade-in data-[state=closed]:animate-fade-out",
        )}
      >
        {content}
        {shortcut ? <kbd className="font-mono text-[11px] opacity-70">{shortcut}</kbd> : null}
      </T.Content>
    </T.Portal>
  </T.Root>
);
