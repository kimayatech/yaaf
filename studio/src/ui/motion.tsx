import React, { useRef, useState } from "react";
import { Collapsible as C } from "radix-ui";
import { cn } from "./cn";

/**
 * Keeps the last value seen while open. Callers usually clear their state at the moment they
 * close (`open={!!item}`), so without this a panel would empty itself while it animates away.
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

/** Shows and hides a block by animating its height, so what's below it slides instead of jumping. */
export const Collapse: React.FC<{ open: boolean; children: React.ReactNode; className?: string }> = ({ open, children, className }) => {
  const shown = useHeldWhileClosing(open, children);
  return (
    // The wrapper leaves the layout once closed (or with nothing in it), so it adds no gap in a flex or grid parent.
    <C.Root open={open} className={cn("shrink-0 has-[>[hidden]]:hidden has-[>:empty]:hidden", className)}>
      {/* inert: the buttons in a block that is on its way out must not be pressed a second time. */}
      <C.Content inert={!open} className="data-[state=open]:animate-expand data-[state=closed]:animate-collapse">
        {shown}
      </C.Content>
    </C.Root>
  );
};
