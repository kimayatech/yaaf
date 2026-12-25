import React from "react";
import { Dialog as D } from "radix-ui";
import { X } from "lucide-react";
import { cn } from "./cn";

export const Dialog = D.Root;
export const DialogTrigger = D.Trigger;
export const DialogClose = D.Close;

export interface DialogContentProps extends Omit<React.ComponentPropsWithoutRef<typeof D.Content>, "title"> {
  title: React.ReactNode;
  description?: React.ReactNode;
  footer?: React.ReactNode;
  size?: "sm" | "md" | "lg";
}

const WIDTH = { sm: "max-w-sm", md: "max-w-lg", lg: "max-w-2xl" } as const;

/** Modal dialog with title, optional description, body and a right-aligned footer. */
export const DialogContent = React.forwardRef<React.ComponentRef<typeof D.Content>, DialogContentProps>(
  ({ title, description, footer, size = "md", className, children, ...props }, ref) => (
    <D.Portal>
      <D.Overlay className="fixed inset-0 z-[var(--yaaf-z-modal)] bg-[var(--yaaf-scrim)] animate-fade-in" />
      <D.Content
        ref={ref}
        className={cn(
          "fixed left-1/2 top-[12vh] z-[var(--yaaf-z-modal)] w-[calc(100vw-2rem)] -translate-x-1/2",
          "flex max-h-[76vh] flex-col rounded-lg border border-line bg-surface shadow-overlay animate-pop-in",
          WIDTH[size],
          className,
        )}
        {...props}
      >
        <div className="flex items-start justify-between gap-4 px-5 pt-5">
          <div className="flex flex-col gap-1">
            <D.Title className="text-base font-semibold text-fg">{title}</D.Title>
            {description ? (
              <D.Description className="text-[13px] text-fg-secondary">{description}</D.Description>
            ) : (
              <D.Description className="sr-only">{typeof title === "string" ? title : "Dialog"}</D.Description>
            )}
          </div>
          <D.Close
            aria-label="Close"
            className="-mr-1 -mt-1 rounded-sm p-1 text-fg-muted transition-colors hover:bg-subtle hover:text-fg cursor-pointer"
          >
            <X className="size-4" />
          </D.Close>
        </div>
        <div className="min-h-0 flex-1 overflow-y-auto px-5 py-4 text-[13px] text-fg-secondary">{children}</div>
        {footer ? (
          <div className="flex items-center justify-end gap-2 border-t border-line-subtle bg-canvas px-5 py-3 rounded-b-lg">
            {footer}
          </div>
        ) : null}
      </D.Content>
    </D.Portal>
  ),
);
DialogContent.displayName = "DialogContent";
