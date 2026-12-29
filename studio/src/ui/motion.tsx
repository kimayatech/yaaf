import React, { useEffect, useLayoutEffect, useRef, useState } from "react";
import { Collapsible as C } from "radix-ui";
import { cn } from "./cn";

/**
 * Keeps the last value seen while open. Callers usually clear their state at the moment they
 * close (`open={!!item}`), so without this a panel would empty itself while it animates away.
 * Held elements keep their props, but still read context and hooks live: pass what they show as props.
 */
export function useHeldWhileClosing<T>(open: boolean, value: T): T {
  const held = useRef(value);
  if (open) held.current = value;
  return open ? value : held.current;
}

/**
 * Counts openings, for use as the `key` of a Radix portal. Reopening within the moment a layer
 * takes to animate away then mounts a new one. Reusing the old one doesn't work: it is still
 * listening for clicks outside, so the click that reopens it would close it again.
 */
export function useOpening(open: boolean): number {
  const [state, setState] = useState({ open, count: 0 });
  if (state.open !== open) setState({ open, count: state.count + (open ? 1 : 0) });
  return state.count;
}

/**
 * Gives focus back to a menu's or combobox's trigger as soon as it starts closing. Radix does it
 * once the closing animation is over, by which time the person may be typing somewhere else, so
 * content using this must also prevent `onCloseAutoFocus`.
 */
export function useFocusTriggerOnClose(
  open: boolean,
  trigger: React.RefObject<HTMLElement | null>,
  content: React.RefObject<HTMLElement | null>,
) {
  const wasOpen = useRef(open);
  useEffect(() => {
    if (wasOpen.current && !open) {
      const active = document.activeElement;
      // Focus already moved on, e.g. to a dialog the menu opened: leave it there.
      const lost = !active || active === document.body || content.current?.contains(active);
      if (lost) trigger.current?.focus({ preventScroll: true });
    }
    wasOpen.current = open;
  }, [open, trigger, content]);
}

/**
 * Shows and hides a block by animating its height, so what's below it slides instead of jumping.
 * Renders nothing until it is first opened: a long trace has thousands of these, mostly unused.
 */
export const Collapse: React.FC<{ open: boolean; children: React.ReactNode; className?: string }> = ({ open, children, className }) => {
  const shown = useHeldWhileClosing(open, children);
  // The first opening mounts it closed and opens it before paint, so that there is a change to animate.
  const [stage, setStage] = useState<"unused" | "mounting" | "ready">(open ? "ready" : "unused");
  if (open && stage === "unused") setStage("mounting");
  useLayoutEffect(() => {
    if (stage === "mounting") setStage("ready");
  }, [stage]);
  if (stage === "unused") return null;
  return (
    // The wrapper leaves the layout once closed (or with nothing in it), so it adds no gap in a flex or grid parent.
    <C.Root open={open && stage === "ready"} className={cn("shrink-0 has-[>[hidden]]:hidden has-[>:empty]:hidden", className)}>
      {/* inert: the buttons in a block that is on its way out must not be pressed a second time. */}
      <C.Content inert={!open} className="data-[state=open]:animate-expand data-[state=closed]:animate-collapse">
        {shown}
      </C.Content>
    </C.Root>
  );
};
