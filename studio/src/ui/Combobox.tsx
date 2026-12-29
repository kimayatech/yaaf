import React, { useState } from "react";
import { Popover } from "radix-ui";
import { Command } from "cmdk";
import { Check, ChevronsUpDown } from "lucide-react";
import { cn } from "./cn";
import { useFocusTriggerOnClose, useHeldWhileClosing, useOpening } from "./motion";

export interface ComboboxOption {
  value: string;
  label?: string;
  hint?: string;
}

export interface ComboboxProps {
  value: string;
  onChange: (v: string) => void;
  options: ComboboxOption[];
  placeholder?: string;
  /** Allow a value that is not in the list (e.g. a custom model id). */
  allowCustom?: boolean;
  id?: string;
  disabled?: boolean;
  mono?: boolean;
  "data-testid"?: string;
  "aria-label"?: string;
}

/** Searchable single select with optional free-text entry. */
export const Combobox: React.FC<ComboboxProps> = ({
  value,
  onChange,
  options,
  placeholder = "Select…",
  allowCustom,
  id,
  disabled,
  mono,
  ...rest
}) => {
  const [open, setOpen] = useState(false);
  const opening = useOpening(open);
  const triggerRef = React.useRef<HTMLButtonElement>(null);
  const contentRef = React.useRef<HTMLDivElement>(null);
  useFocusTriggerOnClose(open, triggerRef, contentRef);
  const [query, setQuery] = useState("");
  const current = options.find((o) => o.value === value);
  const showCustom = allowCustom && query.trim() && !options.some((o) => o.value === query.trim());

  const pick = (v: string) => {
    onChange(v);
    setOpen(false);
    setQuery("");
  };

  return (
    <Popover.Root open={open} onOpenChange={setOpen}>
      <Popover.Trigger asChild disabled={disabled}>
        <button
          ref={triggerRef}
          id={id}
          type="button"
          role="combobox"
          aria-expanded={open}
          aria-label={rest["aria-label"]}
          data-testid={rest["data-testid"]}
          data-value={value}
          className={cn(
            "flex h-8 w-full cursor-pointer items-center justify-between gap-2 rounded-sm border border-line-input bg-surface px-2.5 text-left text-[13px] text-fg shadow-sm",
            "hover:border-line-strong focus-visible:border-accent focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-focus",
            "disabled:cursor-not-allowed disabled:bg-subtle disabled:text-fg-muted",
            mono && "font-mono text-xs",
          )}
        >
          <span className={cn("truncate", !value && "text-fg-subtle")}>{current?.label ?? (value || placeholder)}</span>
          <ChevronsUpDown className="size-3.5 shrink-0 text-fg-muted" />
        </button>
      </Popover.Trigger>
      <Popover.Portal key={opening}>
        <Popover.Content
          ref={contentRef}
          inert={!open}
          onCloseAutoFocus={(e) => e.preventDefault()}
          align="start"
          sideOffset={4}
          className="z-[var(--yaaf-z-dropdown)] w-[var(--radix-popover-trigger-width)] min-w-56 rounded-md border border-line bg-surface p-1 shadow-popover origin-(--radix-popover-content-transform-origin) data-[state=open]:animate-pop-in data-[state=closed]:animate-pop-out data-[state=closed]:pointer-events-none!"
        >
          <Command loop>
            <Command.Input
              value={query}
              onValueChange={setQuery}
              placeholder={allowCustom ? "Search or type a custom value…" : "Search…"}
              className="mb-1 h-8 w-full rounded-sm border border-line-input bg-canvas px-2 text-[13px] text-fg placeholder:text-fg-subtle focus-visible:border-accent focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-focus"
              onKeyDown={(e) => {
                if (e.key === "Enter" && showCustom) {
                  e.preventDefault();
                  pick(query.trim());
                }
              }}
            />
            <Command.List className="max-h-64 overflow-y-auto">
              <Command.Empty className="px-2 py-3 text-xs text-fg-muted">No matches.</Command.Empty>
              {options.map((o) => (
                <Command.Item
                  key={o.value}
                  value={`${o.value} ${o.label ?? ""}`}
                  onSelect={() => pick(o.value)}
                  className="flex h-8 cursor-pointer items-center gap-2 rounded-sm px-2 text-[13px] text-fg data-[selected=true]:bg-subtle"
                >
                  <Check className={cn("size-3.5 text-accent", o.value === value ? "opacity-100" : "opacity-0")} />
                  <span className={cn("flex-1 truncate", mono && "font-mono text-xs")}>{o.label ?? o.value}</span>
                  {o.hint ? <span className="text-xs text-fg-muted">{o.hint}</span> : null}
                </Command.Item>
              ))}
              {showCustom ? (
                <Command.Item
                  value={`__custom ${query}`}
                  onSelect={() => pick(query.trim())}
                  className="flex h-8 cursor-pointer items-center gap-2 rounded-sm px-2 text-[13px] text-fg data-[selected=true]:bg-subtle"
                >
                  <span className="text-fg-muted">Use</span>
                  <span className="font-mono text-xs">{query.trim()}</span>
                </Command.Item>
              ) : null}
            </Command.List>
          </Command>
        </Popover.Content>
      </Popover.Portal>
    </Popover.Root>
  );
};

export interface ComboboxInputProps {
  value: string;
  onChange: (v: string) => void;
  options: ComboboxOption[];
  id?: string;
  placeholder?: string;
  disabled?: boolean;
  mono?: boolean;
  "data-testid"?: string;
  "aria-label"?: string;
  /** Text shown above the suggestions, e.g. "Suggested for Claude Agent SDK". */
  heading?: string;
}

/**
 * Editable combobox: a real text input (any value is allowed) with a searchable list of
 * suggestions. Keyboard: ArrowDown/ArrowUp move, Enter picks, Escape closes.
 */
export const ComboboxInput: React.FC<ComboboxInputProps> = ({
  value,
  onChange,
  options,
  id,
  placeholder,
  disabled,
  mono,
  heading,
  ...rest
}) => {
  const [open, setOpen] = useState(false);
  const [active, setActive] = useState(0);
  // Filter only by what the user typed since opening, so opening the list on an existing value shows everything.
  const [filter, setFilter] = useState("");
  const anchorRef = React.useRef<HTMLDivElement>(null);
  const inputRef = React.useRef<HTMLInputElement>(null);
  const listId = `${id ?? "combobox"}-listbox`;
  const q = filter.trim().toLowerCase();
  const matches = q
    ? options.filter((o) => o.value.toLowerCase().includes(q) || (o.label ?? "").toLowerCase().includes(q))
    : options;
  const show = open && matches.length > 0;
  const opening = useOpening(show);
  // Picking clears the filter: keep the list as it was while it fades out.
  const filtered = useHeldWhileClosing(show, matches);

  const openList = (withFilter = "") => {
    setFilter(withFilter);
    setActive(Math.max(0, options.findIndex((o) => o.value === value)));
    setOpen(true);
  };
  const pick = (v: string) => {
    onChange(v);
    setOpen(false);
    setFilter("");
    inputRef.current?.focus();
  };

  return (
    <Popover.Root open={show} onOpenChange={(o) => !o && setOpen(false)}>
      <Popover.Anchor asChild>
        <div ref={anchorRef} className="relative">
          <input
            ref={inputRef}
            id={id}
            type="text"
            role="combobox"
            aria-autocomplete="list"
            aria-expanded={show}
            aria-controls={listId}
            aria-activedescendant={show ? `${listId}-${active}` : undefined}
            aria-label={rest["aria-label"]}
            data-testid={rest["data-testid"]}
            autoComplete="off"
            spellCheck={false}
            disabled={disabled}
            placeholder={placeholder}
            value={value}
            onChange={(e) => {
              onChange(e.target.value);
              setFilter(e.target.value);
              setActive(0);
              setOpen(true);
            }}
            onBlur={(e) => {
              // Keep the list open when focus moves into it (mouse down on an option).
              const next = e.relatedTarget as Node | null;
              if (!next || !document.getElementById(listId)?.contains(next)) setOpen(false);
            }}
            onKeyDown={(e) => {
              if (e.key === "ArrowDown") {
                e.preventDefault();
                if (!show) openList();
                else setActive((i) => (i + 1) % filtered.length);
              } else if (e.key === "ArrowUp") {
                e.preventDefault();
                if (!show) openList();
                else setActive((i) => (i - 1 + filtered.length) % filtered.length);
              } else if (e.key === "Enter" && show) {
                e.preventDefault();
                const o = filtered[active];
                if (o) pick(o.value);
              } else if (e.key === "Escape" && show) {
                e.preventDefault();
                e.stopPropagation();
                setOpen(false);
              }
            }}
            className={cn(
              "h-8 w-full rounded-sm border border-line-input bg-surface pl-2.5 pr-8 text-[13px] text-fg shadow-sm placeholder:text-fg-subtle",
              "hover:border-line-strong focus-visible:border-accent focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-focus",
              "disabled:cursor-not-allowed disabled:bg-subtle disabled:text-fg-muted",
              mono && "font-mono text-xs",
            )}
          />
          <button
            type="button"
            tabIndex={-1}
            aria-label="Show suggestions"
            disabled={disabled}
            onMouseDown={(e) => e.preventDefault()}
            onClick={() => (show ? setOpen(false) : (openList(), inputRef.current?.focus()))}
            className="absolute right-1 top-1/2 flex size-6 -translate-y-1/2 cursor-pointer items-center justify-center rounded-xs text-fg-muted hover:text-fg disabled:cursor-not-allowed"
          >
            <ChevronsUpDown className="size-3.5" />
          </button>
        </div>
      </Popover.Anchor>
      <Popover.Portal key={opening}>
        <Popover.Content
          align="start"
          sideOffset={4}
          onOpenAutoFocus={(e) => e.preventDefault()}
          onCloseAutoFocus={(e) => e.preventDefault()}
          onInteractOutside={(e) => {
            if (anchorRef.current?.contains(e.target as Node)) e.preventDefault();
          }}
          className="z-[var(--yaaf-z-dropdown)] w-[var(--radix-popover-trigger-width)] min-w-56 rounded-md border border-line bg-surface p-1 shadow-popover origin-(--radix-popover-content-transform-origin) data-[state=open]:animate-pop-in data-[state=closed]:animate-pop-out data-[state=closed]:pointer-events-none!"
          style={{ width: anchorRef.current?.offsetWidth }}
        >
          {heading ? <div className="px-2 pb-1 pt-1.5 text-[11px] font-medium text-fg-muted">{heading}</div> : null}
          <ul id={listId} role="listbox" aria-label={heading ?? "Suggestions"} className="max-h-64 overflow-y-auto">
            {filtered.map((o, i) => (
              <li
                key={o.value}
                id={`${listId}-${i}`}
                role="option"
                aria-selected={i === active}
                data-testid="combobox-option"
                onMouseDown={(e) => e.preventDefault()}
                onMouseEnter={() => setActive(i)}
                onClick={() => pick(o.value)}
                className={cn(
                  "flex h-8 cursor-pointer items-center gap-2 rounded-sm px-2 text-[13px] text-fg",
                  i === active && "bg-subtle",
                )}
              >
                <Check className={cn("size-3.5 text-accent", o.value === value ? "opacity-100" : "opacity-0")} />
                <span className={cn("flex-1 truncate", mono && "font-mono text-xs")}>{o.label ?? o.value}</span>
                {o.hint ? <span className="text-xs text-fg-muted">{o.hint}</span> : null}
              </li>
            ))}
          </ul>
        </Popover.Content>
      </Popover.Portal>
    </Popover.Root>
  );
};
