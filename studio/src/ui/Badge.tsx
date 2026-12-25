import React from "react";
import { cva, type VariantProps } from "class-variance-authority";
import { HARNESS_COLOR, HARNESS_COLOR_FALLBACK } from "@yaaf-ai/react";
import { cn } from "./cn";

export const badgeVariants = cva(
  "inline-flex items-center gap-1 whitespace-nowrap rounded-xs border px-1.5 font-medium leading-none",
  {
    variants: {
      tone: {
        neutral: "border-line bg-subtle text-fg-secondary",
        accent: "border-transparent bg-accent-subtle text-accent-text",
        success: "border-transparent bg-success-subtle text-success",
        warning: "border-transparent bg-warning-subtle text-warning",
        danger: "border-transparent bg-danger-subtle text-danger",
        info: "border-transparent bg-info-subtle text-info",
        outline: "border-line bg-transparent text-fg-secondary",
      },
      size: {
        sm: "h-5 text-[11px]",
        md: "h-6 text-xs px-2",
      },
    },
    defaultVariants: { tone: "neutral", size: "sm" },
  },
);

export interface BadgeProps extends React.HTMLAttributes<HTMLSpanElement>, VariantProps<typeof badgeVariants> {
  /** Show a leading status dot in the badge's colour. */
  dot?: boolean;
}

export const Badge: React.FC<BadgeProps> = ({ className, tone, size, dot, children, ...props }) => (
  <span className={cn(badgeVariants({ tone, size }), className)} {...props}>
    {dot ? <span aria-hidden className="size-1.5 rounded-full bg-current" /> : null}
    {children}
  </span>
);

/** Neutral badge with a harness-coloured dot. Harness colours are data colours, never chrome. */
export const HarnessBadge: React.FC<{ harness: string; className?: string }> = ({ harness, className }) => (
  <Badge tone="outline" className={cn("font-mono", className)}>
    <span aria-hidden className="size-1.5 rounded-full" style={{ background: HARNESS_COLOR[harness] ?? HARNESS_COLOR_FALLBACK }} />
    {harness}
  </Badge>
);
