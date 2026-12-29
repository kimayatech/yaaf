import React, { useState } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { qk, useRenameOrganization } from "../api/hooks";
import { useCurrentUser } from "../auth";
import { friendlyMessage } from "../lib/errors";
import { useSignOut } from "./useSignOut";
import { Button, Field, Input } from "../ui";

export const MAX_ORG_NAME = 80;

/** Mail providers whose domain says nothing about where someone works. */
const PERSONAL_MAIL = new Set(
  ("gmail googlemail outlook hotmail live msn yahoo ymail icloud me mac aol proton protonmail pm gmx zoho mail fastmail hey " +
    "yandex qq 163 126 naver rediffmail duck tutanota web").split(" "),
);

/** "alice@acme.com" gives "Acme"; a personal address gives the name signup used. */
export function suggestedName(email: string, fallback: string): string {
  const label = (email.split("@")[1] ?? "").toLowerCase().split(".")[0];
  if (!label || PERSONAL_MAIL.has(label)) return fallback;
  return label.charAt(0).toUpperCase() + label.slice(1);
}

/** Asked once, right after signup: what the new organization is called. */
export const NameOrganization: React.FC = () => {
  const me = useCurrentUser();
  const [name, setName] = useState(() => suggestedName(me.email, me.organization?.name ?? ""));
  const rename = useRenameOrganization();
  const qc = useQueryClient();
  const signOut = useSignOut();
  return (
    <main className="flex h-full items-center justify-center overflow-y-auto bg-canvas px-4 py-12">
      <form
        className="w-full max-w-md rounded-md border border-line bg-surface p-6 shadow-sm"
        data-testid="name-organization"
        onSubmit={(e) => {
          e.preventDefault();
          rename.mutate({ orgId: me.orgId ?? "", name: name.trim() }, { onSuccess: () => qc.invalidateQueries({ queryKey: qk.me }) });
        }}
      >
        <h1 className="text-lg font-semibold text-fg">Name your organization</h1>
        <p className="mb-5 mt-1 text-[13px] text-fg-secondary">
          Your workspaces, team and clusters belong to it. Usually this is your company. You can change the name later in Settings.
        </p>
        <Field label="Organization name" htmlFor="org-name" error={rename.isError ? friendlyMessage(rename.error) : undefined}>
          <Input id="org-name" autoFocus maxLength={MAX_ORG_NAME} value={name} onChange={(e) => setName(e.target.value)} data-testid="org-name-input" />
        </Field>
        <Button type="submit" variant="primary" className="mt-5 w-full" disabled={!name.trim()} loading={rename.isPending} data-testid="org-name-save">
          Continue
        </Button>
        <p className="mt-4 break-words text-center text-xs text-fg-muted">
          You're signed in as {me.email}.{" "}
          <button type="button" className="cursor-pointer text-accent-text underline underline-offset-2" onClick={() => void signOut()} data-testid="org-name-sign-out">
            Sign out
          </button>
        </p>
      </form>
    </main>
  );
};
