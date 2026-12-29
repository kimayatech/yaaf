import { useQueryClient } from "@tanstack/react-query";
import { client } from "../api/client";
import { forgetUser } from "../lib/analytics";
import { friendlyMessage } from "../lib/errors";
import { useToast } from "../ui";

export function useSignOut(): () => Promise<void> {
  const qc = useQueryClient();
  const toast = useToast();
  return async () => {
    try {
      await client.logout();
      await forgetUser();
      qc.clear();
      window.location.assign("/signin");
    } catch (e) {
      toast({ title: "Couldn't sign out", description: friendlyMessage(e), tone: "danger" });
    }
  };
}
