import { useCallback } from "react";
import { useCanGoBack, useNavigate, useRouter } from "@tanstack/react-router";

/**
 * Leaves a full-page wizard: back to where the person came from when that page
 * is in this tab's history, otherwise to the fallback (e.g. on a direct link).
 */
export function useWizardClose(fallback: string, search?: Record<string, unknown>): () => void {
  const router = useRouter();
  const canGoBack = useCanGoBack();
  const navigate = useNavigate();
  return useCallback(() => {
    if (canGoBack) router.history.back();
    else void navigate({ to: fallback as never, search: search as never });
  }, [canGoBack, router, navigate, fallback, search]);
}
