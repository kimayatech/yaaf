import React, { useState } from "react";
import type { KnowledgeCollection } from "@yaaf-ai/react";
import { useSaveCollection } from "../../api/hooks";
import { Button, Dialog, DialogContent, Field, Input, Textarea, useToast } from "../../ui";
import { friendlyMessage } from "../../lib/errors";

/** Makes a collection, or changes the name and description of `saved`. */
export const CollectionDialog: React.FC<{ saved?: KnowledgeCollection; onClose: () => void; onSaved: (id: string) => void }> = ({ saved, onClose, onSaved }) => {
  const save = useSaveCollection();
  const toast = useToast();
  const [name, setName] = useState(saved?.name ?? "");
  const [description, setDescription] = useState(saved?.description ?? "");
  const submit = (e: React.FormEvent) => {
    e.preventDefault();
    if (!name.trim() || save.isPending) return;
    save.mutate(
      { id: saved?.id, name: name.trim(), description: description.trim() },
      {
        onSuccess: (c) => onSaved(c.id),
        onError: (err) => toast({ title: "Couldn't save the collection", description: friendlyMessage(err), tone: "danger" }),
      },
    );
  };
  return (
    <Dialog open onOpenChange={(o) => !o && !save.isPending && onClose()}>
      <DialogContent
        size="sm"
        title={saved ? "Edit collection" : "New collection"}
        data-testid="collection-dialog"
        footer={
          <>
            <Button onClick={onClose} disabled={save.isPending}>
              Cancel
            </Button>
            <Button type="submit" form="collection-form" variant="primary" disabled={!name.trim()} loading={save.isPending} data-testid="save-collection-btn">
              {saved ? "Save" : "Create"}
            </Button>
          </>
        }
      >
        <form id="collection-form" className="flex flex-col gap-3" onSubmit={submit}>
          <Field label="Name" htmlFor="collection-name">
            <Input id="collection-name" autoFocus maxLength={100} value={name} onChange={(e) => setName(e.target.value)} placeholder="Help center" />
          </Field>
          <Field label="Description" htmlFor="collection-description" hint="Say what is in it. Agents read this to decide when to search.">
            <Textarea id="collection-description" rows={3} maxLength={500} value={description} onChange={(e) => setDescription(e.target.value)} placeholder="Shipping, returns and payments" />
          </Field>
        </form>
      </DialogContent>
    </Dialog>
  );
};
