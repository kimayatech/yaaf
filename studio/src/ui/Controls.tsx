import React, { useState } from "react";
import { Checkbox as CB, Switch as SW, Avatar as AV } from "radix-ui";
import { Check, Copy, Minus } from "lucide-react";
import { cn } from "./cn";
import { initials } from "../lib/format";

export const Switch = React.forwardRef<
  React.ComponentRef<typeof SW.Root>,
  React.ComponentPropsWithoutRef<typeof SW.Root>
>(({ className, ...props }, ref) => (
  <SW.Root
    ref={ref}
    className={cn(
      "relative inline-flex h-5 w-9 shrink-0 cursor-pointer items-center rounded-full border border-transparent bg-muted transition-colors",
      "data-[state=checked]:bg-accent disabled:cursor-not-allowed disabled:opacity-50",
      className,
    )}
    {...props}
  >
    <SW.Thumb className="pointer-events-none block size-4 translate-x-0.5 rounded-full bg-white shadow-sm transition-transform data-[state=checked]:translate-x-[18px]" />
  </SW.Root>
));
Switch.displayName = "Switch";

export const Checkbox = React.forwardRef<
  React.ComponentRef<typeof CB.Root>,
  React.ComponentPropsWithoutRef<typeof CB.Root>
>(({ className, ...props }, ref) => (
  <CB.Root
    ref={ref}
    className={cn(
      "flex size-4 shrink-0 cursor-pointer items-center justify-center rounded-xs border border-line-input bg-surface transition-colors",
      "data-[state=checked]:border-accent data-[state=checked]:bg-accent data-[state=checked]:text-on-accent",
      "data-[state=indeterminate]:border-accent data-[state=indeterminate]:bg-accent data-[state=indeterminate]:text-on-accent",
      "disabled:cursor-not-allowed disabled:opacity-50",
      className,
    )}
    {...props}
  >
    <CB.Indicator className="animate-pop-in">
      {props.checked === "indeterminate" ? (
        <Minus className="size-3" strokeWidth={3} />
      ) : (
        <Check className="size-3" strokeWidth={3} />
      )}
    </CB.Indicator>
  </CB.Root>
));
Checkbox.displayName = "Checkbox";

/** A labelled row with a switch on the right. */
export const SwitchRow: React.FC<{
  label: React.ReactNode;
  description?: React.ReactNode;
  checked: boolean;
  onCheckedChange: (v: boolean) => void;
  disabled?: boolean;
  id: string;
}> = ({ label, description, checked, onCheckedChange, disabled, id }) => (
  <div className="flex items-start justify-between gap-6 py-3">
    <label htmlFor={id} className="flex cursor-pointer flex-col gap-0.5">
      <span className="text-[13px] font-medium text-fg">{label}</span>
      {description ? <span className="text-xs text-fg-muted">{description}</span> : null}
    </label>
    <Switch id={id} checked={checked} onCheckedChange={onCheckedChange} disabled={disabled} />
  </div>
);

export const Avatar: React.FC<{ name: string; className?: string }> = ({ name, className }) => (
  <AV.Root
    className={cn(
      "inline-flex size-7 shrink-0 select-none items-center justify-center overflow-hidden rounded-full bg-accent-subtle text-[11px] font-semibold text-accent-text",
      className,
    )}
  >
    <AV.Fallback>{initials(name)}</AV.Fallback>
  </AV.Root>
);

/** Small icon button that copies text and confirms. */
export const CopyButton: React.FC<{ value: string; label?: string; className?: string }> = ({ value, label = "Copy", className }) => {
  const [done, setDone] = useState(false);
  return (
    <button
      type="button"
      aria-label={done ? "Copied" : label}
      title={done ? "Copied" : label}
      onClick={(e) => {
        e.stopPropagation();
        void navigator.clipboard?.writeText(value).then(() => {
          setDone(true);
          setTimeout(() => setDone(false), 1200);
        });
      }}
      className={cn(
        "inline-flex size-6 shrink-0 cursor-pointer items-center justify-center rounded-xs text-fg-muted transition-colors hover:bg-subtle hover:text-fg",
        className,
      )}
    >
      {done ? <Check className="size-3.5 animate-pop-in text-success" /> : <Copy className="size-3.5" />}
    </button>
  );
};

/** Monospace id with a copy button. */
export const IdText: React.FC<{ id: string; className?: string; truncate?: boolean }> = ({ id, className, truncate }) => (
  <span className={cn("inline-flex min-w-0 items-center gap-0.5 font-mono text-xs text-fg-secondary", className)}>
    <span className={cn(truncate && "truncate")}>{id}</span>
    <CopyButton value={id} label="Copy id" />
  </span>
);

export interface SegmentedOption<T extends string> {
  value: T;
  label: React.ReactNode;
  icon?: React.ReactNode;
  testId?: string;
}

/** Compact single-choice toggle group (e.g. Single / Compare, Hour / Day). */
export function Segmented<T extends string>({
  value,
  onChange,
  options,
  label,
  className,
}: {
  value: T;
  onChange: (v: T) => void;
  options: SegmentedOption<T>[];
  label: string;
  className?: string;
}) {
  return (
    <div role="radiogroup" aria-label={label} className={cn("inline-flex rounded-sm border border-line bg-subtle p-0.5", className)}>
      {options.map((o) => {
        const active = o.value === value;
        return (
          <button
            key={o.value}
            type="button"
            role="radio"
            aria-checked={active}
            data-testid={o.testId}
            onClick={() => onChange(o.value)}
            className={cn(
              "inline-flex h-6 cursor-pointer items-center gap-1.5 rounded-xs px-2 text-xs font-medium transition-colors [&_svg]:size-3.5",
              active ? "bg-surface text-fg shadow-sm" : "text-fg-muted hover:text-fg",
            )}
          >
            {o.icon}
            {o.label}
          </button>
        );
      })}
    </div>
  );
}
