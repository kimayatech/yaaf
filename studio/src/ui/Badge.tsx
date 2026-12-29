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

export type EnvKind = "production" | "staging" | "development" | "other";

/**
 * What sort of environment a name stands for. Hostnames and unrecognised names are "other":
 * a word in a domain (yaaf.dev, test.example.com) says nothing reliable about what runs there.
 */
export function envKind(name: string): EnvKind {
  const n = name.trim().toLowerCase();
  if (n.includes(".")) return "other";
  const words = n.split(/[^a-z]+/);
  const has = (...names: string[]) => words.some((w) => names.includes(w));
  const prod = has("prod", "prd", "production");
  if (has("stag", "stg", "stage", "staging", "preview", "preprod", "preproduction", "uat", "qa", "test", "testing") || (prod && has("pre"))) return "staging";
  if (has("dev", "develop", "development", "local", "localhost")) return "development";
  if (prod && !has("non", "not", "no")) return "production";
  return "other";
}

const ENV_CLASS: Record<EnvKind, string> = {
  production: "border-transparent bg-env-production-subtle text-env-production",
  staging: "border-transparent bg-env-staging-subtle text-env-staging",
  development: "border-line bg-subtle text-fg-secondary",
  other: "border-line bg-transparent text-fg-secondary",
};

/**
 * Names an environment, or a version running in one. An environment is a place, not a status,
 * so it never uses the status tones. Production has a filled marker and the rest a hollow one,
 * so the difference doesn't rest on colour alone. `empty` means nothing is deployed there.
 */
export const EnvBadge: React.FC<Omit<BadgeProps, "tone" | "dot"> & { env: string; empty?: boolean }> = ({ env, empty, className, children, ...props }) => {
  const kind = envKind(env);
  return (
    <Badge tone="outline" className={cn("font-mono", empty ? "text-fg-muted" : ENV_CLASS[kind], className)} data-env={kind} {...props}>
      {!empty && <span aria-hidden className={cn("size-1.5 rounded-full border border-current", kind === "production" && "bg-current")} />}
      {children ?? env}
    </Badge>
  );
};

/** Neutral badge with a harness-coloured dot. Harness colours are data colours, never chrome. */
export const HarnessBadge: React.FC<{ harness: string; className?: string }> = ({ harness, className }) => (
  <Badge tone="outline" className={cn("font-mono", className)}>
    <span aria-hidden className="size-1.5 rounded-full" style={{ background: HARNESS_COLOR[harness] ?? HARNESS_COLOR_FALLBACK }} />
    {harness}
  </Badge>
);
