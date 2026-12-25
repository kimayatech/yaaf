import React, { useEffect } from "react";
import { useRouter, useSearch } from "@tanstack/react-router";
import { AlertCircle, KeyRound, Loader2, ShieldCheck } from "lucide-react";
import { YaafApiError, type SSOSummary } from "@yaaf-ai/react";
import { client } from "../api/client";
import { useMe } from "../api/hooks";
import { Button } from "../ui";
import { friendlyError } from "../lib/errors";
import { ErrorDetails } from "../components/app/ErrorState";

export const SignInPage: React.FC = () => {
  const search = useSearch({ strict: false }) as { returnTo?: string; error?: string };
  const me = useMe({ fresh: true });
  const returnTo = search.returnTo && search.returnTo.startsWith("/") && !search.returnTo.startsWith("//") ? search.returnTo : "/";

  // Only leave the sign-in page on a fresh, successful check. isSuccess is false whenever the
  // latest fetch failed (even if older data is still cached), and we wait for the mount-time
  // refetch to finish so stale cache can't bounce the user back into the app (redirect loop).
  const signedIn = me.isSuccess && !me.isFetching && !!me.data;
  const router = useRouter();
  useEffect(() => {
    // returnTo is a full href (path + search), so hand it to history rather than route matching.
    if (signedIn) router.history.replace(returnTo);
  }, [signedIn, returnTo, router]);
  if (signedIn) {
    return (
      <div className="flex h-full items-center justify-center bg-canvas text-fg-muted" role="status">
        <Loader2 className="size-5 animate-spin" aria-hidden />
        <span className="sr-only">Signing you in…</span>
      </div>
    );
  }

  const sso = me.error instanceof YaafApiError ? ((me.error.body as { sso?: SSOSummary } | undefined)?.sso ?? null) : null;
  const unreachable = me.isError && !(me.error instanceof YaafApiError && me.error.status === 401);
  const checking = me.isPending || (me.isFetching && !me.isError);

  return (
    <div className="flex min-h-full items-center justify-center bg-canvas px-4 py-12">
      <div className="w-full max-w-sm">
        <div className="mb-6 flex items-center gap-2.5">
          <span className="flex size-9 items-center justify-center rounded-sm bg-accent font-mono text-base font-semibold text-on-accent">
            y
          </span>
          <span className="text-lg font-semibold tracking-tight text-fg">yaaf Studio</span>
        </div>
        <div className="rounded-md border border-line bg-surface p-6 shadow-sm" data-testid="signin-card">
          <h1 className="text-lg font-semibold text-fg">{sso?.openSignup ? "Sign in or sign up" : "Sign in"}</h1>
          <p className="mt-1 text-[13px] text-fg-secondary">
            {sso?.openSignup
              ? `Continue with ${sso.displayName || "single sign-on"} to open your workspace or create a new one.`
              : "Use your organization's single sign-on to continue."}
          </p>

          {search.error && (
            <div role="alert" className="mt-4 flex gap-2 rounded-sm border border-danger/30 bg-danger-subtle px-3 py-2 text-[13px] text-danger">
              <AlertCircle className="mt-0.5 size-4 shrink-0" />
              <span>{search.error}</span>
            </div>
          )}

          <div className="mt-5 flex flex-col gap-3">
            {checking ? (
              <div className="flex h-9 items-center justify-center text-fg-muted">
                <Loader2 className="size-4 animate-spin" />
              </div>
            ) : unreachable ? (
              <div className="flex flex-col gap-2">
                <p className="text-[13px] text-danger">{friendlyError(me.error).title}. {friendlyError(me.error).message}</p>
                <ErrorDetails details={friendlyError(me.error).details} />
                <Button onClick={() => void me.refetch()}>Retry</Button>
              </div>
            ) : sso?.enabled ? (
              <Button asChild variant="primary" size="lg" className="w-full">
                <a href={client.ssoStartUrl(returnTo)} data-testid="sso-signin-btn">
                  <ShieldCheck />
                  Continue with {sso.displayName || (sso.protocol === "saml" ? "SAML SSO" : "SSO")}
                </a>
              </Button>
            ) : (
              <div className="flex gap-2 rounded-sm border border-line bg-subtle px-3 py-2.5 text-[13px] text-fg-secondary">
                <KeyRound className="mt-0.5 size-4 shrink-0 text-fg-muted" />
                <span>
                  Single sign-on isn't configured for this workspace yet. Ask an admin to set it up in Settings, or call the API
                  with an API key.
                </span>
              </div>
            )}
          </div>
        </div>
        <p className="mt-4 text-center text-xs text-fg-muted">Your workspace role decides what you can do. The audit log records access.</p>
      </div>
    </div>
  );
};
