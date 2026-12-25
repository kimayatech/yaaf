import React from "react";
import { AlertTriangle, RotateCcw } from "lucide-react";
import { Button, EmptyState, cn } from "../../ui";
import { friendlyError } from "../../lib/errors";

/** Collapsible technical detail. Closed by default so users see the friendly text first. */
export const ErrorDetails: React.FC<{ details: string; className?: string }> = ({ details, className }) =>
  details ? (
    <details className={cn("w-full max-w-md text-left text-xs text-fg-muted", className)} data-testid="error-details">
      <summary className="cursor-pointer select-none">Details</summary>
      <pre className="mt-1.5 max-h-40 overflow-auto whitespace-pre-wrap break-all rounded-sm border border-line-subtle bg-subtle p-2 font-mono text-[11px]">
        {details}
      </pre>
    </details>
  ) : null;

/** Full error state for a view that failed to load: friendly title, message, Retry and Details. */
export const ErrorState: React.FC<{
  error: unknown;
  /** What failed to load, e.g. "agents" or "this thread". */
  what?: string;
  onRetry?: () => void;
  retrying?: boolean;
  action?: React.ReactNode;
  className?: string;
}> = ({ error, what, onRetry, retrying, action, className }) => {
  const f = friendlyError(error, what);
  return (
    <div role="alert" data-testid="error-state" className={className}>
      <EmptyState
        icon={<AlertTriangle />}
        title={what && f.title === "Something went wrong" ? `Couldn't load ${what}` : f.title}
        description={
          <span className="flex flex-col items-center gap-3">
            <span>{f.message}</span>
            <ErrorDetails details={f.details} />
          </span>
        }
        action={
          onRetry || action ? (
            <div className="flex items-center gap-2">
              {onRetry && (
                <Button variant="primary" onClick={onRetry} loading={retrying} data-testid="error-retry">
                  <RotateCcw /> Retry
                </Button>
              )}
              {action}
            </div>
          ) : undefined
        }
      />
    </div>
  );
};

/** Non-blocking banner for a background refresh that failed while older data is still shown. */
export const ErrorBanner: React.FC<{ error: unknown; what?: string; onRetry?: () => void; className?: string }> = ({
  error,
  what,
  onRetry,
  className,
}) => {
  const f = friendlyError(error, what);
  return (
    <div
      role="status"
      data-testid="refresh-error-banner"
      className={cn(
        "flex flex-wrap items-center gap-x-3 gap-y-1 rounded-sm border border-warning/40 bg-warning-subtle px-3 py-2 text-[13px] text-fg",
        className,
      )}
    >
      <AlertTriangle className="size-4 shrink-0 text-warning" aria-hidden />
      <span className="min-w-0 flex-1">
        <span className="font-medium">Couldn't refresh{what ? ` ${what}` : ""}.</span> <span className="text-fg-secondary">{f.message} Showing the last loaded data.</span>
      </span>
      {onRetry && (
        <Button size="sm" variant="ghost" onClick={onRetry}>
          <RotateCcw /> Retry
        </Button>
      )}
      <ErrorDetails details={f.details} className="basis-full" />
    </div>
  );
};

interface BoundaryProps {
  children: React.ReactNode;
  /** Short name of the area, e.g. "the editor", shown in the fallback. */
  area?: string;
  /** Changing this value resets the boundary (e.g. the route path). */
  resetKey?: unknown;
  className?: string;
}

/** Contains a render crash to one panel so the rest of the workspace keeps working. */
export class ErrorBoundary extends React.Component<BoundaryProps, { error: unknown }> {
  state: { error: unknown } = { error: null };

  static getDerivedStateFromError(error: unknown) {
    return { error };
  }

  componentDidCatch(error: unknown, info: React.ErrorInfo) {
    // Keep the stack in the console for bug reports; users see the friendly fallback.
    console.error(`[studio] crash in ${this.props.area ?? "panel"}`, error, info.componentStack);
  }

  componentDidUpdate(prev: BoundaryProps) {
    if (this.state.error && prev.resetKey !== this.props.resetKey) this.setState({ error: null });
  }

  render() {
    if (!this.state.error) return this.props.children;
    const err = this.state.error;
    const details = err instanceof Error ? `${err.name}: ${err.message}` : String(err);
    return (
      <div role="alert" data-testid="panel-error" className={cn("flex h-full min-h-40 items-center justify-center p-4", this.props.className)}>
        <EmptyState
          icon={<AlertTriangle />}
          title={`Something went wrong in ${this.props.area ?? "this panel"}`}
          description={
            <span className="flex flex-col items-center gap-3">
              <span>The rest of Studio still works. Your draft is kept.</span>
              <ErrorDetails details={details} />
            </span>
          }
          action={
            <Button variant="primary" onClick={() => this.setState({ error: null })}>
              <RotateCcw /> Try again
            </Button>
          }
        />
      </div>
    );
  }
}

/** The parts of a TanStack Query result the error helpers need. */
interface QueryLike {
  isError: boolean;
  error: unknown;
  data?: unknown;
  isFetching: boolean;
  refetch: () => unknown;
}

/**
 * For DataTable's `error` prop: a full error state with Retry when the first load failed.
 * Undefined when there is data to show (a failed background refresh gets <RefreshError/>).
 */
export function tableError(q: QueryLike, what: string): React.ReactNode | undefined {
  if (!q.isError || q.data !== undefined) return undefined;
  return <ErrorState error={q.error} what={what} onRetry={() => void q.refetch()} retrying={q.isFetching} />;
}

/** Banner shown above already-loaded data when a background refresh failed. */
export const RefreshError: React.FC<{ q: QueryLike; what: string; className?: string }> = ({ q, what, className }) =>
  q.isError && q.data !== undefined ? <ErrorBanner error={q.error} what={what} onRetry={() => void q.refetch()} className={className} /> : null;

/** Inline variant for cards and small panels: one line plus Retry. */
export const InlineError: React.FC<{ q: QueryLike; what: string; className?: string }> = ({ q, what, className }) => {
  if (!q.isError || q.data !== undefined) return null;
  const f = friendlyError(q.error, what);
  return (
    <div role="alert" data-testid="inline-error" className={cn("flex flex-wrap items-center gap-2 text-[13px] text-fg-secondary", className)}>
      <AlertTriangle className="size-4 shrink-0 text-danger" aria-hidden />
      <span className="min-w-0 flex-1">Couldn't load {what}. {f.message}</span>
      <Button size="sm" variant="ghost" onClick={() => void q.refetch()} loading={q.isFetching} data-testid="inline-error-retry">
        <RotateCcw /> Retry
      </Button>
      <ErrorDetails details={f.details} className="basis-full" />
    </div>
  );
};
