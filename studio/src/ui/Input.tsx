import React from "react";
import { ChevronDown } from "lucide-react";
import { cn } from "./cn";

const fieldBase = [
  "w-full rounded-sm border border-line-input bg-surface text-[13px] text-fg shadow-sm",
  "placeholder:text-fg-subtle",
  "transition-[border-color,box-shadow] duration-[var(--yaaf-duration-fast)]",
  "hover:border-line-strong",
  "focus-visible:border-accent focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-focus",
  "disabled:cursor-not-allowed disabled:bg-subtle disabled:text-fg-muted",
  "aria-invalid:border-danger aria-invalid:focus-visible:border-danger aria-invalid:focus-visible:outline-danger",
].join(" ");

export const Input = React.forwardRef<HTMLInputElement, React.InputHTMLAttributes<HTMLInputElement>>(
  ({ className, ...props }, ref) => <input ref={ref} className={cn(fieldBase, "h-8 px-2.5", className)} {...props} />,
);
Input.displayName = "Input";

export const Textarea = React.forwardRef<HTMLTextAreaElement, React.TextareaHTMLAttributes<HTMLTextAreaElement>>(
  ({ className, ...props }, ref) => (
    <textarea ref={ref} className={cn(fieldBase, "min-h-20 px-2.5 py-2 leading-relaxed", className)} {...props} />
  ),
);
Textarea.displayName = "Textarea";

/** Native select with yaaf styling. Use for short, fixed option lists; a searchable Combobox comes in Phase 1. */
export const Select = React.forwardRef<HTMLSelectElement, React.SelectHTMLAttributes<HTMLSelectElement>>(
  ({ className, children, ...props }, ref) => (
    <div className="relative">
      <select ref={ref} className={cn(fieldBase, "h-8 appearance-none pl-2.5 pr-8", className)} {...props}>
        {children}
      </select>
      <ChevronDown
        aria-hidden
        className="pointer-events-none absolute right-2.5 top-1/2 size-4 -translate-y-1/2 text-fg-muted"
      />
    </div>
  ),
);
Select.displayName = "Select";

export interface FieldProps {
  label: React.ReactNode;
  htmlFor?: string;
  hint?: React.ReactNode;
  error?: React.ReactNode;
  /** Right-aligned extra, e.g. a character count. */
  aside?: React.ReactNode;
  children: React.ReactNode;
  className?: string;
}

/** Label + control + hint/error, with consistent spacing. */
export const Field: React.FC<FieldProps> = ({ label, htmlFor, hint, error, aside, children, className }) => (
  <div className={cn("flex flex-col gap-1.5", className)}>
    <div className="flex items-baseline justify-between gap-2">
      <label htmlFor={htmlFor} className="text-xs font-medium text-fg-secondary">
        {label}
      </label>
      {aside ? <span className="text-xs text-fg-muted">{aside}</span> : null}
    </div>
    {children}
    {error ? (
      <p className="text-xs text-danger" role="alert">
        {error}
      </p>
    ) : hint ? (
      <p className="text-xs text-fg-muted">{hint}</p>
    ) : null}
  </div>
);
