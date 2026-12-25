import React, { createContext, useCallback, useContext, useMemo, useState } from "react";
import { Toast as T } from "radix-ui";
import { AlertTriangle, CheckCircle2, Info, X, XCircle } from "lucide-react";
import { cn } from "./cn";

export type ToastTone = "neutral" | "success" | "warning" | "danger";

export interface ToastOptions {
  title: string;
  description?: React.ReactNode;
  tone?: ToastTone;
  /** Optional action, e.g. Undo. */
  action?: { label: string; onClick: () => void };
  durationMs?: number;
}

interface ToastItem extends ToastOptions {
  id: number;
}

const ToastContext = createContext<((opts: ToastOptions) => void) | null>(null);

const ICON: Record<ToastTone, React.ReactNode> = {
  neutral: <Info className="size-4 text-info" aria-hidden />,
  success: <CheckCircle2 className="size-4 text-success" aria-hidden />,
  warning: <AlertTriangle className="size-4 text-warning" aria-hidden />,
  danger: <XCircle className="size-4 text-danger" aria-hidden />,
};

let nextId = 1;

/** Mount once near the root. Toasts stack bottom-right and are announced to screen readers. */
export const ToastProvider: React.FC<{ children: React.ReactNode }> = ({ children }) => {
  const [items, setItems] = useState<ToastItem[]>([]);

  const toast = useCallback((opts: ToastOptions) => {
    setItems((prev) => [...prev.slice(-3), { id: nextId++, ...opts }]);
  }, []);

  const remove = (id: number) => setItems((prev) => prev.filter((t) => t.id !== id));

  return (
    <ToastContext.Provider value={toast}>
      <T.Provider swipeDirection="right">
        {children}
        {items.map((t) => {
          const tone = t.tone ?? "neutral";
          return (
            <T.Root
              key={t.id}
              duration={t.durationMs ?? (tone === "danger" ? 8000 : 4000)}
              type={tone === "danger" ? "foreground" : "background"}
              onOpenChange={(open) => !open && remove(t.id)}
              data-testid="toast"
              className={cn(
                "flex w-[360px] items-start gap-3 rounded-md border border-line bg-surface p-3 shadow-popover animate-pop-in",
                "data-[swipe=move]:translate-x-[var(--radix-toast-swipe-move-x)] data-[swipe=end]:hidden",
              )}
            >
              <span className="mt-0.5">{ICON[tone]}</span>
              <div className="flex min-w-0 flex-1 flex-col gap-0.5">
                <T.Title className="text-[13px] font-medium text-fg">{t.title}</T.Title>
                {t.description ? (
                  <T.Description className="text-xs text-fg-secondary break-words">{t.description}</T.Description>
                ) : null}
              </div>
              {t.action ? (
                <T.Action altText={t.action.label} asChild>
                  <button
                    type="button"
                    onClick={t.action.onClick}
                    className="text-xs font-medium text-accent-text hover:underline cursor-pointer"
                  >
                    {t.action.label}
                  </button>
                </T.Action>
              ) : null}
              <T.Close aria-label="Dismiss" className="rounded-xs p-0.5 text-fg-muted hover:bg-subtle hover:text-fg cursor-pointer">
                <X className="size-3.5" />
              </T.Close>
            </T.Root>
          );
        })}
        <T.Viewport className="fixed bottom-4 right-4 z-[var(--yaaf-z-toast)] flex flex-col gap-2 outline-none" />
      </T.Provider>
    </ToastContext.Provider>
  );
};

export function useToast(): (opts: ToastOptions) => void {
  const ctx = useContext(ToastContext);
  if (!ctx) throw new Error("useToast must be used inside <ToastProvider>");
  return useMemo(() => ctx, [ctx]);
}
