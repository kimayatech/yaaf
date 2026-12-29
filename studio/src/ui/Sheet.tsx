import React from "react";
import { Dialog as D } from "radix-ui";
import { X } from "lucide-react";
import { cn } from "./cn";
import { Dialog, useDialogLayer } from "./Dialog";

/** Right-hand side panel for details (audit event, run step, member). */
export const Sheet = Dialog;

export const SheetContent: React.FC<{
  title: React.ReactNode;
  description?: React.ReactNode;
  children: React.ReactNode;
  footer?: React.ReactNode;
  className?: string;
}> = ({ title, description, children, footer, className }) => {
  const { open, opening } = useDialogLayer();
  return (
    <D.Portal key={opening}>
      <D.Overlay className="fixed inset-0 z-[var(--yaaf-z-modal)] bg-[var(--yaaf-scrim)] data-[state=open]:animate-fade-in data-[state=closed]:animate-fade-out data-[state=closed]:pointer-events-none!" />
      <D.Content
        inert={!open}
        className={cn(
          "fixed inset-y-0 right-0 z-[var(--yaaf-z-modal)] flex w-full max-w-lg flex-col border-l border-line bg-surface shadow-overlay",
          "data-[state=open]:animate-sheet-in data-[state=closed]:animate-sheet-out data-[state=closed]:pointer-events-none! focus:outline-none",
          className,
        )}
      >
        <div className="flex items-start justify-between gap-4 border-b border-line-subtle px-5 py-4">
          <div className="flex min-w-0 flex-col gap-1">
            <D.Title className="text-base font-semibold text-fg">{title}</D.Title>
            <D.Description className={cn("text-[13px] text-fg-secondary", !description && "sr-only")}>
              {description ?? "Details"}
            </D.Description>
          </div>
          <D.Close aria-label="Close" className="rounded-sm p-1 text-fg-muted hover:bg-subtle hover:text-fg cursor-pointer">
            <X className="size-4" />
          </D.Close>
        </div>
        <div className="min-h-0 flex-1 overflow-y-auto px-5 py-4">{children}</div>
        {footer ? <div className="flex justify-end gap-2 border-t border-line-subtle px-5 py-3">{footer}</div> : null}
      </D.Content>
    </D.Portal>
  );
};
