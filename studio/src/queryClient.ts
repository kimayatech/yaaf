import { MutationCache, QueryCache, QueryClient } from "@tanstack/react-query";
import { errorStatus } from "./lib/errors";

type Handler = (err: unknown) => void;
let onUnauthorized: Handler | null = null;

/**
 * Registers what happens when any query or mutation gets a 401 (session expired or revoked).
 * Wired up in main.tsx so this module doesn't depend on the router.
 */
export function setUnauthorizedHandler(h: Handler | null) {
  onUnauthorized = h;
}

const handleError = (err: unknown) => {
  if (errorStatus(err) === 401) onUnauthorized?.(err);
};

/** Auth and "doesn't exist" errors won't fix themselves on retry. */
const NO_RETRY = new Set([400, 401, 403, 404, 422]);

/** Shared server-state cache. 401s from any query or mutation are handled globally. */
export const queryClient = new QueryClient({
  queryCache: new QueryCache({ onError: handleError }),
  mutationCache: new MutationCache({ onError: handleError }),
  defaultOptions: {
    queries: {
      staleTime: 10_000,
      retry: (failureCount, err) => {
        const status = errorStatus(err);
        if (status !== undefined && NO_RETRY.has(status)) return false;
        return failureCount < 1;
      },
      refetchOnWindowFocus: true,
    },
    mutations: {
      retry: 0,
    },
  },
});
