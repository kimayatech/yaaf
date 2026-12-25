import React, { useCallback, useEffect, useId, useRef, useState } from "react";
import { cx } from "./cx.js";

export type PopoverPlacement = "bottom-start" | "bottom-end" | "top-start" | "top-end";

export interface PopoverProps {
  /** The element that opens the popover. It receives onClick and the ARIA wiring. */
  trigger: React.ReactElement<React.HTMLAttributes<HTMLElement>>;
  children: React.ReactNode;
  open?: boolean;
  defaultOpen?: boolean;
  onOpenChange?: (open: boolean) => void;
  placement?: PopoverPlacement;
  /** Close on outside pointer-down, focus leaving, and Escape. Default true. */
  dismissible?: boolean;
  /** Accessible name for the popover panel. */
  "aria-label"?: string;
  className?: string;
  /** Class for the positioned panel. */
  contentClassName?: string;
}

/**
 * Non-modal popover with no positioning library: the panel is absolutely
 * positioned against an inline-block anchor. It renders in place (no portal),
 * so it inherits the surrounding [data-yaaf-theme] tokens; inside a container
 * with overflow: hidden it can be clipped, so place it accordingly.
 */
export const Popover: React.FC<PopoverProps> = ({
  trigger,
  children,
  open,
  defaultOpen = false,
  onOpenChange,
  placement = "bottom-start",
  dismissible = true,
  className,
  contentClassName,
  ...rest
}) => {
  const contentId = useId();
  const anchorRef = useRef<HTMLDivElement>(null);
  const panelRef = useRef<HTMLDivElement>(null);
  const [inner, setInner] = useState(defaultOpen);
  const controlled = open !== undefined;
  const isOpen = controlled ? open : inner;

  const setOpen = useCallback(
    (next: boolean) => {
      if (!controlled) setInner(next);
      onOpenChange?.(next);
    },
    [controlled, onOpenChange],
  );

  const focusTrigger = () => {
    const el = anchorRef.current?.querySelector<HTMLElement>("[data-yaaf-popover-trigger]");
    el?.focus();
  };

  // Move focus into the panel when it opens so keyboard and screen-reader users land in it.
  useEffect(() => {
    if (isOpen) panelRef.current?.focus();
  }, [isOpen]);

  useEffect(() => {
    if (!isOpen || !dismissible) return;
    const onPointerDown = (e: PointerEvent) => {
      if (anchorRef.current && !anchorRef.current.contains(e.target as Node)) setOpen(false);
    };
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key === "Escape") {
        e.stopPropagation();
        setOpen(false);
        focusTrigger();
      }
    };
    document.addEventListener("pointerdown", onPointerDown);
    document.addEventListener("keydown", onKeyDown);
    return () => {
      document.removeEventListener("pointerdown", onPointerDown);
      document.removeEventListener("keydown", onKeyDown);
    };
  }, [isOpen, dismissible, setOpen]);

  const triggerProps = {
    "aria-expanded": isOpen,
    "aria-controls": isOpen ? contentId : undefined,
    "aria-haspopup": "dialog",
    "data-yaaf-popover-trigger": "",
    onClick: (e: React.MouseEvent<HTMLElement>) => {
      trigger.props.onClick?.(e);
      if (!e.defaultPrevented) setOpen(!isOpen);
    },
  };

  return (
    <div
      ref={anchorRef}
      className={cx("yaaf-popover-anchor", className)}
      onBlur={(e) => {
        if (!dismissible || !isOpen) return;
        const next = e.relatedTarget as Node | null;
        if (next && !e.currentTarget.contains(next)) setOpen(false);
      }}
    >
      {React.cloneElement(trigger, triggerProps as unknown as Partial<React.HTMLAttributes<HTMLElement>>)}
      {isOpen ? (
        <div
          ref={panelRef}
          id={contentId}
          role="dialog"
          aria-label={rest["aria-label"]}
          tabIndex={-1}
          data-placement={placement}
          className={cx("yaaf-popover", contentClassName)}
        >
          {children}
        </div>
      ) : null}
    </div>
  );
};
