import React from "react";
import { Dialog, DialogContent, Kbd } from "../ui";
import { ALL_NAV_ITEMS } from "./nav";

const GENERAL: [string, string][] = [
  ["⌘ K", "Open command palette"],
  ["?", "Show keyboard shortcuts"],
  ["[", "Collapse or expand sidebar"],
  ["⌘ S", "Publish a new version (agent Build tab)"],
  ["⌘ Enter", "Send message (chat)"],
];

export const ShortcutsDialog: React.FC<{ open: boolean; onOpenChange: (o: boolean) => void }> = ({ open, onOpenChange }) => (
  <Dialog open={open} onOpenChange={onOpenChange}>
    <DialogContent title="Keyboard shortcuts" size="md" data-testid="shortcuts-dialog">
      <div className="grid gap-6 sm:grid-cols-2">
        <section>
          <h3 className="mb-2 text-xs font-medium uppercase tracking-wide text-fg-muted">General</h3>
          <ul className="flex flex-col gap-1.5">
            {GENERAL.map(([k, l]) => (
              <li key={k} className="flex items-center justify-between gap-3 text-[13px] text-fg-secondary">
                <span>{l}</span>
                <Kbd>{k}</Kbd>
              </li>
            ))}
          </ul>
        </section>
        <section>
          <h3 className="mb-2 text-xs font-medium uppercase tracking-wide text-fg-muted">Go to</h3>
          <ul className="flex flex-col gap-1.5">
            {ALL_NAV_ITEMS.filter((n) => n.key).map((n) => (
              <li key={n.to} className="flex items-center justify-between gap-3 text-[13px] text-fg-secondary">
                <span>{n.label}</span>
                <Kbd>G {n.key!.toUpperCase()}</Kbd>
              </li>
            ))}
          </ul>
        </section>
      </div>
    </DialogContent>
  </Dialog>
);
