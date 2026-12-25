import React from "react";
import { cx } from "./cx.js";

export type TimelineTone = "neutral" | "accent" | "success" | "warning" | "danger";

export interface TimelineItem {
  id: string;
  title: React.ReactNode;
  description?: React.ReactNode;
  /** Display time, e.g. "14:02:11" or "2 min ago". */
  time?: React.ReactNode;
  /** Machine-readable time for <time dateTime>, e.g. an ISO string. */
  dateTime?: string;
  /** Marker colour. Colour is decorative: say the status in the title or statusLabel too. */
  tone?: TimelineTone;
  /** Status announced to screen readers, e.g. "Failed". */
  statusLabel?: string;
  /** Optional icon drawn inside the marker. */
  icon?: React.ReactNode;
}

export interface TimelineProps {
  items: TimelineItem[];
  /** Rendered when items is empty. */
  empty?: React.ReactNode;
  className?: string;
  "aria-label"?: string;
}

/** Vertical, ordered list of events. */
export const Timeline: React.FC<TimelineProps> = ({ items, empty, className, ...rest }) => {
  if (items.length === 0) {
    return empty ? <div className="yaaf-timeline-empty">{empty}</div> : null;
  }
  return (
    <ol aria-label={rest["aria-label"]} className={cx("yaaf-timeline", className)}>
      {items.map((item) => (
        <li key={item.id} className="yaaf-timeline-item" data-tone={item.tone ?? "neutral"}>
          <span aria-hidden="true" className="yaaf-timeline-marker" data-has-icon={item.icon ? true : undefined}>
            {item.icon}
          </span>
          <div className="yaaf-timeline-content">
            <div className="yaaf-timeline-head">
              <span className="yaaf-timeline-title">
                {item.statusLabel ? <span className="yaaf-sr-only">{item.statusLabel}: </span> : null}
                {item.title}
              </span>
              {item.time !== undefined ? (
                item.dateTime ? (
                  <time className="yaaf-timeline-time" dateTime={item.dateTime}>
                    {item.time}
                  </time>
                ) : (
                  <span className="yaaf-timeline-time">{item.time}</span>
                )
              ) : null}
            </div>
            {item.description ? <div className="yaaf-timeline-description">{item.description}</div> : null}
          </div>
        </li>
      ))}
    </ol>
  );
};
