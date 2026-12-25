import React from "react";
import { cx } from "./cx.js";

export type YaafThemeName = "dark" | "light" | "system";

export interface YaafThemeProps extends React.HTMLAttributes<HTMLDivElement> {
  /** Defaults to "dark", matching YaafChat. */
  theme?: YaafThemeName;
  /** CSS custom-property overrides, e.g. { "--yaaf-accent": "#0ea5e9" }. */
  tokens?: Record<string, string>;
}

/**
 * Scopes the yaaf tokens to a subtree. Kit components used outside <YaafChat>
 * (RadioGroup, JsonViewer, Timeline, ...) need a [data-yaaf-theme] ancestor;
 * this renders one. Apps that want the tokens everywhere can instead put
 * data-yaaf-theme on <html>, as yaaf Studio does.
 */
export const YaafTheme: React.FC<YaafThemeProps> = ({ theme = "dark", tokens, className, style, children, ...rest }) => (
  <div
    {...rest}
    data-yaaf-theme={theme}
    className={cx("yaaf-theme", className)}
    style={tokens || style ? { ...(tokens as React.CSSProperties | undefined), ...style } : undefined}
  >
    {children}
  </div>
);
