import React, { useId } from "react";
import { cx } from "./cx.js";

export interface ChartLegendItem {
  label: string;
  /** Any CSS colour, typically a token such as "var(--yaaf-harness-claude)". */
  color: string;
  value?: React.ReactNode;
}

export interface ChartContainerProps {
  title?: React.ReactNode;
  description?: React.ReactNode;
  /** Controls in the header (range picker, menu). */
  actions?: React.ReactNode;
  legend?: ChartLegendItem[];
  loading?: boolean;
  /** Show the empty state instead of children. */
  empty?: boolean;
  emptyMessage?: React.ReactNode;
  /** Shown instead of the chart when set. */
  error?: React.ReactNode;
  /** Plot area height. Number = px. Default 240. */
  height?: number | string;
  /** Text alternative for the chart, rendered visually hidden. */
  summary?: string;
  className?: string;
  /** The chart itself (SVG, canvas, or any chart library's element). */
  children?: React.ReactNode;
}

/**
 * Chart chrome only: header, legend and loading / empty / error states around
 * whatever renders the plot. No chart library is bundled.
 */
export const ChartContainer: React.FC<ChartContainerProps> = ({
  title,
  description,
  actions,
  legend,
  loading,
  empty,
  emptyMessage = "No data for this range.",
  error,
  height = 240,
  summary,
  className,
  children,
}) => {
  const titleId = useId();
  const descId = useId();
  // Data-driven geometry is passed as a CSS custom property, not as styling.
  const bodyVars = {
    ["--yaaf-chart-height" as string]: typeof height === "number" ? `${height}px` : height,
  } as React.CSSProperties;

  let body: React.ReactNode;
  if (error) {
    body = (
      <div className="yaaf-chart-state" data-state="error" role="alert">
        {error}
      </div>
    );
  } else if (loading) {
    body = (
      <div className="yaaf-chart-state" data-state="loading" role="status">
        <span className="yaaf-chart-skeleton" aria-hidden="true" />
        <span className="yaaf-sr-only">Loading chart</span>
      </div>
    );
  } else if (empty) {
    body = (
      <div className="yaaf-chart-state" data-state="empty">
        {emptyMessage}
      </div>
    );
  } else {
    body = children;
  }

  return (
    <div
      role="figure"
      aria-labelledby={title ? titleId : undefined}
      aria-describedby={description ? descId : undefined}
      aria-busy={loading || undefined}
      className={cx("yaaf-chart", className)}
    >
      {title || description || actions ? (
        <div className="yaaf-chart-head">
          <div className="yaaf-chart-heading">
            {title ? (
              <div id={titleId} className="yaaf-chart-title">
                {title}
              </div>
            ) : null}
            {description ? (
              <div id={descId} className="yaaf-chart-description">
                {description}
              </div>
            ) : null}
          </div>
          {actions ? <div className="yaaf-chart-actions">{actions}</div> : null}
        </div>
      ) : null}
      <div className="yaaf-chart-body" style={bodyVars}>
        {body}
      </div>
      {summary ? <p className="yaaf-sr-only">{summary}</p> : null}
      {legend && legend.length > 0 && !error && !loading && !empty ? (
        <ul className="yaaf-chart-legend" aria-label="Legend">
          {legend.map((item) => (
            <li key={item.label} className="yaaf-chart-legend-item">
              <span
                aria-hidden="true"
                className="yaaf-chart-swatch"
                style={{ ["--yaaf-swatch" as string]: item.color } as React.CSSProperties}
              />
              <span className="yaaf-chart-legend-label">{item.label}</span>
              {item.value !== undefined ? <span className="yaaf-chart-legend-value">{item.value}</span> : null}
            </li>
          ))}
        </ul>
      ) : null}
    </div>
  );
};
