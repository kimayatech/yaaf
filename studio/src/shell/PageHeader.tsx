import React from "react";
import { Link } from "@tanstack/react-router";
import { ChevronRight } from "lucide-react";
import { cn } from "../ui";

export interface Crumb {
  label: React.ReactNode;
  to?: string;
  params?: Record<string, string>;
}

export const Breadcrumbs: React.FC<{ items: Crumb[] }> = ({ items }) => (
  <nav aria-label="Breadcrumb" className="flex min-w-0 items-center gap-1 text-xs text-fg-muted">
    {items.map((c, i) => (
      <React.Fragment key={i}>
        {i > 0 && <ChevronRight className="size-3 shrink-0 text-fg-disabled" aria-hidden />}
        {c.to && i < items.length - 1 ? (
          <Link to={c.to} params={c.params as never} className="truncate hover:text-fg">
            {c.label}
          </Link>
        ) : (
          <span className="truncate" aria-current={i === items.length - 1 ? "page" : undefined}>
            {c.label}
          </span>
        )}
      </React.Fragment>
    ))}
  </nav>
);

export interface PageHeaderProps {
  title: React.ReactNode;
  description?: React.ReactNode;
  crumbs?: Crumb[];
  actions?: React.ReactNode;
  /** Badges or status shown after the title. */
  meta?: React.ReactNode;
  children?: React.ReactNode;
  className?: string;
}

/** Standard page header: breadcrumbs, title, description and right-aligned actions. */
export const PageHeader: React.FC<PageHeaderProps> = ({ title, description, crumbs, actions, meta, children, className }) => (
  <header className={cn("border-b border-line bg-surface px-6 pt-4", !children && "pb-4", className)}>
    {crumbs && crumbs.length > 0 && <Breadcrumbs items={crumbs} />}
    <div className={cn("flex flex-wrap items-start justify-between gap-4", crumbs && "mt-1.5")}>
      <div className="flex min-w-0 flex-col gap-1">
        <div className="flex min-w-0 flex-wrap items-center gap-2">
          <h1 className="truncate text-xl font-semibold tracking-tight text-fg">{title}</h1>
          {meta}
        </div>
        {description ? <p className="max-w-3xl text-[13px] text-fg-secondary">{description}</p> : null}
      </div>
      {actions ? <div className="flex shrink-0 flex-wrap items-center gap-2">{actions}</div> : null}
    </div>
    {children}
  </header>
);

/** Scrollable page body with consistent padding and max width. */
export const PageBody: React.FC<{ children: React.ReactNode; className?: string; wide?: boolean }> = ({
  children,
  className,
  wide,
}) => (
  <div className="min-h-0 flex-1 overflow-y-auto">
    <div className={cn("mx-auto flex w-full flex-col gap-6 px-6 py-6", wide ? "max-w-[1600px]" : "max-w-7xl", className)}>
      {children}
    </div>
  </div>
);

/** Full-height page wrapper used by every route under the shell. */
export const Page: React.FC<{ children: React.ReactNode; className?: string }> = ({ children, className }) => (
  <div className={cn("flex h-full min-h-0 flex-col animate-fade-in", className)}>{children}</div>
);
