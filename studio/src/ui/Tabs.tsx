import React from "react";
import { Tabs as T } from "radix-ui";
import { cn } from "./cn";

/** Accessible tabs (arrow-key navigation, roving focus) with an underline style. */
export const Tabs = T.Root;

export const TabsList = React.forwardRef<
  React.ComponentRef<typeof T.List>,
  React.ComponentPropsWithoutRef<typeof T.List>
>(({ className, ...props }, ref) => (
  <T.List ref={ref} className={cn("flex items-center gap-4 border-b border-line", className)} {...props} />
));
TabsList.displayName = "TabsList";

export const TabsTrigger = React.forwardRef<
  React.ComponentRef<typeof T.Trigger>,
  React.ComponentPropsWithoutRef<typeof T.Trigger>
>(({ className, ...props }, ref) => (
  <T.Trigger
    ref={ref}
    className={cn(
      "-mb-px inline-flex h-9 items-center gap-1.5 border-b-2 border-transparent px-0.5 text-[13px] font-medium",
      "text-fg-muted transition-colors hover:text-fg cursor-pointer",
      "data-[state=active]:border-accent data-[state=active]:text-fg",
      "disabled:pointer-events-none disabled:opacity-50",
      className,
    )}
    {...props}
  />
));
TabsTrigger.displayName = "TabsTrigger";

export const TabsContent = React.forwardRef<
  React.ComponentRef<typeof T.Content>,
  React.ComponentPropsWithoutRef<typeof T.Content>
>(({ className, ...props }, ref) => <T.Content ref={ref} className={cn("pt-4 animate-fade-in focus-visible:outline-none", className)} {...props} />);
TabsContent.displayName = "TabsContent";

/** Small count shown inside a tab label. */
export const TabCount: React.FC<{ children: React.ReactNode }> = ({ children }) => (
  <span className="rounded-full bg-subtle px-1.5 text-[11px] font-medium text-fg-muted">{children}</span>
);
