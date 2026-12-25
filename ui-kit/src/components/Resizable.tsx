import React, { useCallback, useId, useRef, useState } from "react";
import { cx } from "./cx.js";

export interface ResizableProps {
  /** "horizontal" = panes side by side (drag left/right); "vertical" = stacked. */
  direction?: "horizontal" | "vertical";
  /** Initial size of the first pane, in percent. Default 50. */
  defaultSize?: number;
  /** Controlled size of the first pane, in percent. */
  size?: number;
  onSizeChange?: (size: number) => void;
  /** Bounds for the first pane, in percent. Defaults 10 and 90. */
  minSize?: number;
  maxSize?: number;
  /** Keyboard step, in percent. Default 5. */
  step?: number;
  /** Accessible name for the drag handle. */
  handleLabel?: string;
  className?: string;
  children: [React.ReactNode, React.ReactNode];
}

/**
 * Two panes split by a draggable, keyboard-operable separator. Plain pointer
 * events with pointer capture; no dependencies.
 */
export const Resizable: React.FC<ResizableProps> = ({
  direction = "horizontal",
  defaultSize = 50,
  size,
  onSizeChange,
  minSize = 10,
  maxSize = 90,
  step = 5,
  handleLabel = "Resize panels",
  className,
  children,
}) => {
  const firstId = useId();
  const containerRef = useRef<HTMLDivElement>(null);
  const draggingRef = useRef(false);
  const [inner, setInner] = useState(defaultSize);
  const controlled = size !== undefined;

  const clamp = useCallback((v: number) => Math.min(maxSize, Math.max(minSize, v)), [minSize, maxSize]);
  const current = clamp(controlled ? size : inner);

  const commit = useCallback(
    (next: number) => {
      const v = clamp(next);
      if (!controlled) setInner(v);
      onSizeChange?.(v);
    },
    [clamp, controlled, onSizeChange],
  );

  const horizontal = direction === "horizontal";

  const onPointerDown = (e: React.PointerEvent<HTMLDivElement>) => {
    if (e.button !== 0) return;
    e.preventDefault();
    e.currentTarget.setPointerCapture(e.pointerId);
    draggingRef.current = true;
  };

  const onPointerMove = (e: React.PointerEvent<HTMLDivElement>) => {
    if (!draggingRef.current || !containerRef.current) return;
    const rect = containerRef.current.getBoundingClientRect();
    const total = horizontal ? rect.width : rect.height;
    if (total <= 0) return;
    const offset = horizontal ? e.clientX - rect.left : e.clientY - rect.top;
    commit((offset / total) * 100);
  };

  const endDrag = (e: React.PointerEvent<HTMLDivElement>) => {
    draggingRef.current = false;
    if (e.currentTarget.hasPointerCapture(e.pointerId)) e.currentTarget.releasePointerCapture(e.pointerId);
  };

  const onKeyDown = (e: React.KeyboardEvent<HTMLDivElement>) => {
    const dec = horizontal ? "ArrowLeft" : "ArrowUp";
    const inc = horizontal ? "ArrowRight" : "ArrowDown";
    let next: number | null = null;
    if (e.key === dec) next = current - step;
    else if (e.key === inc) next = current + step;
    else if (e.key === "Home") next = minSize;
    else if (e.key === "End") next = maxSize;
    if (next !== null) {
      e.preventDefault();
      commit(next);
    }
  };

  // The split position is data, passed as a custom property; layout lives in CSS.
  const vars = { ["--yaaf-resizable-size" as string]: `${current}%` } as React.CSSProperties;

  return (
    <div ref={containerRef} className={cx("yaaf-resizable", className)} data-direction={direction} style={vars}>
      <div id={firstId} className="yaaf-resizable-pane yaaf-resizable-first">
        {children[0]}
      </div>
      <div
        role="separator"
        tabIndex={0}
        aria-label={handleLabel}
        aria-controls={firstId}
        aria-orientation={horizontal ? "vertical" : "horizontal"}
        aria-valuenow={Math.round(current)}
        aria-valuemin={minSize}
        aria-valuemax={maxSize}
        className="yaaf-resizable-handle"
        onPointerDown={onPointerDown}
        onPointerMove={onPointerMove}
        onPointerUp={endDrag}
        onPointerCancel={endDrag}
        onKeyDown={onKeyDown}
      />
      <div className="yaaf-resizable-pane yaaf-resizable-second">{children[1]}</div>
    </div>
  );
};
