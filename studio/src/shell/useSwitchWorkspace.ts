import { useNavigate } from "@tanstack/react-router";
import { useQueryClient } from "@tanstack/react-query";
import { selectWorkspace } from "../api/client";

/** Moves Studio to another workspace and its Home page. */
export function useSwitchWorkspace(): (id: string) => Promise<void> {
  const qc = useQueryClient();
  const navigate = useNavigate();
  return async (id) => {
    selectWorkspace(id === "default" ? undefined : id);
    // Reset queries first so /v1/me immediately enters pending/fetching with the new header.
    await qc.resetQueries();
    // Pages for one workspace's agents and threads don't exist in another: start at home.
    await navigate({ to: "/" });
  };
}
