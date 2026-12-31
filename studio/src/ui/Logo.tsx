import React from "react";
import { useTheme } from "../theme";

/** The full yaaf logo: brand/logo-light.svg and logo-dark.svg in one. Never shorter than 20 px. */
export const Logo: React.FC<{ className?: string }> = ({ className }) => {
  const dark = useTheme().theme === "dark";
  return (
    <svg viewBox="7 -10 162 70" role="img" aria-label="yaaf" className={className}>
      <path fill={dark ? "#6366F1" : "#818CF8"} d="M7 8H22L30 24L22.5 39Z" />
      <path fill={dark ? "#A5B4FC" : "#4F46E5"} d="M42 8H57L31 60H16Z" />
      <g fill="none" stroke={dark ? "#FFFFFF" : "#17153B"} strokeWidth="11">
        <circle cx="77.5" cy="27" r="13.5" />
        <path d="M91 8V46" />
        <circle cx="120" cy="27" r="13.5" />
        <path d="M133.5 8V46M152 46V7Q152 -4.5 163.5 -4.5H169M143 13.5H168" />
      </g>
    </svg>
  );
};
