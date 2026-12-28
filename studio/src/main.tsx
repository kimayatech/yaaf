import React from "react";
import ReactDOM from "react-dom/client";
import { RouterProvider } from "@tanstack/react-router";
import { QueryClientProvider } from "@tanstack/react-query";
import "@fontsource-variable/inter";
import "@fontsource/jetbrains-mono/400.css";
import "@fontsource/jetbrains-mono/500.css";
import "./styles/studio.css";
import { router } from "./router";
import { queryClient, setUnauthorizedHandler } from "./queryClient";
import { qk } from "./api/hooks";
import { startAnalytics } from "./lib/analytics";
import { ThemeProvider } from "./theme";
import { ToastProvider, TooltipProvider } from "./ui";

// Session expired or revoked: drop the cached principal (so the sign-in page can't bounce back on
// stale data) and send the user to sign in, remembering where they were.
setUnauthorizedHandler(() => {
  const loc = router.state.location;
  if (loc.pathname.startsWith("/signin")) return;
  queryClient.removeQueries({ queryKey: qk.me });
  void router.navigate({ to: "/signin", search: { returnTo: loc.href }, replace: true });
});

void startAnalytics();

ReactDOM.createRoot(document.getElementById("root")!).render(
  <React.StrictMode>
    <QueryClientProvider client={queryClient}>
      <ThemeProvider>
        <TooltipProvider>
          <ToastProvider>
            <RouterProvider router={router} />
          </ToastProvider>
        </TooltipProvider>
      </ThemeProvider>
    </QueryClientProvider>
  </React.StrictMode>,
);
