import React from "react";
import { Slot } from "radix-ui";
import { cva, type VariantProps } from "class-variance-authority";
import { Loader2 } from "lucide-react";
import { cn } from "./cn";

export const buttonVariants = cva(
  [
    "inline-flex items-center justify-center gap-1.5 whitespace-nowrap rounded-sm font-medium select-none",
    "transition-colors duration-[var(--yaaf-duration-fast)]",
    "disabled:pointer-events-none disabled:opacity-50",
    // asChild links can't be :disabled; they get aria-disabled instead.
    "aria-disabled:pointer-events-none aria-disabled:opacity-50",
    "[&_svg]:shrink-0",
  ],
  {
    variants: {
      variant: {
        primary: "bg-accent text-on-accent shadow-sm hover:bg-accent-hover",
        secondary: "border border-line bg-surface text-fg shadow-sm hover:bg-subtle hover:border-line-strong",
        ghost: "text-fg-secondary hover:bg-subtle hover:text-fg",
        danger: "bg-danger-solid text-on-danger shadow-sm hover:bg-danger-solid-hover",
        link: "h-auto px-0 text-accent-text underline-offset-4 hover:underline",
      },
      size: {
        sm: "h-7 px-2.5 text-xs [&_svg]:size-3.5",
        md: "h-8 px-3 text-[13px] [&_svg]:size-4",
        lg: "h-9 px-4 text-sm [&_svg]:size-4",
        icon: "size-8 p-0 [&_svg]:size-4",
        "icon-sm": "size-7 p-0 [&_svg]:size-3.5",
      },
    },
    defaultVariants: { variant: "secondary", size: "md" },
  },
);

export interface ButtonProps
  extends React.ButtonHTMLAttributes<HTMLButtonElement>,
    VariantProps<typeof buttonVariants> {
  /** Render the child element (e.g. a router Link) with button styling. */
  asChild?: boolean;
  /** Show a spinner and disable the button. */
  loading?: boolean;
}

export const Button = React.forwardRef<HTMLButtonElement, ButtonProps>(
  ({ className, variant, size, asChild, loading, disabled, children, type, ...props }, ref) => {
    const Comp = asChild ? Slot.Root : "button";
    const off = Boolean(disabled || loading);
    // A disabled link (asChild) must look disabled, leave the tab order and not
    // navigate. The capture handler runs before the link's own click handler,
    // so a router Link sees the default prevented and stays put.
    const linkDisabledProps =
      asChild && off
        ? {
            "aria-disabled": true as const,
            tabIndex: -1,
            onClickCapture: (e: React.MouseEvent<HTMLButtonElement>) => {
              e.preventDefault();
              props.onClickCapture?.(e);
            },
          }
        : {};
    return (
      <Comp
        ref={ref}
        type={asChild ? undefined : (type ?? "button")}
        className={cn(buttonVariants({ variant, size }), className)}
        disabled={off}
        aria-busy={loading || undefined}
        {...props}
        {...linkDisabledProps}
      >
        {asChild ? (
          children
        ) : (
          <>
            {loading ? <Loader2 className="animate-spin" aria-hidden /> : null}
            {children}
          </>
        )}
      </Comp>
    );
  },
);
Button.displayName = "Button";
