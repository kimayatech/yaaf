import React from "react";
import { Button, type ButtonProps } from "./Button";
import { Tooltip } from "./Tooltip";

export interface IconButtonProps extends Omit<ButtonProps, "size" | "children"> {
  /** Accessible name, also shown as the tooltip. Required: icon-only buttons need a label. */
  label: string;
  icon: React.ReactNode;
  size?: "sm" | "md";
  shortcut?: string;
  tooltipSide?: "top" | "right" | "bottom" | "left";
}

export const IconButton = React.forwardRef<HTMLButtonElement, IconButtonProps>(
  ({ label, icon, size = "md", variant = "ghost", shortcut, tooltipSide, ...props }, ref) => (
    <Tooltip content={label} shortcut={shortcut} side={tooltipSide}>
      <Button ref={ref} variant={variant} size={size === "sm" ? "icon-sm" : "icon"} aria-label={label} {...props}>
        {icon}
      </Button>
    </Tooltip>
  ),
);
IconButton.displayName = "IconButton";
