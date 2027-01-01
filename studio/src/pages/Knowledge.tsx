import React, { useState } from "react";
import { Link, useNavigate } from "@tanstack/react-router";
import { BookOpen, Plus } from "lucide-react";
import { Page, PageBody, PageHeader } from "../shell/PageHeader";
import { DOCS } from "../shell/docs";
import { useCollections } from "../api/hooks";
import { Button, Card, EmptyState, Skeleton } from "../ui";
import { fileSize, num, relativeTime } from "../lib/format";
import { RoleGate } from "../components/app/common";
import { CollectionDialog } from "../components/app/CollectionDialog";
import { RefreshError, tableError } from "../components/app/ErrorState";

export const KnowledgePage: React.FC = () => {
  const q = useCollections();
  const navigate = useNavigate();
  const [creating, setCreating] = useState(false);
  const all = q.data?.collections ?? [];
  const usage = q.data?.usage;
  return (
    <Page>
      <PageHeader
        title="Knowledge"
        description="Documents that your agents can search. Put them in collections, then choose the collections on an agent's Build tab."
        actions={
          <RoleGate min="developer">
            <Button variant="primary" size="sm" onClick={() => setCreating(true)} data-testid="new-collection-btn">
              <Plus /> New collection
            </Button>
          </RoleGate>
        }
      />
      <PageBody>
        {q.isPending ? (
          <Skeleton className="h-48" />
        ) : !q.data ? (
          tableError(q, "the collections")
        ) : all.length === 0 ? (
          <EmptyState
            icon={<BookOpen />}
            title="No collections yet"
            description={
              <>
                Make one for a help center, your contracts or notes about a codebase.{" "}
                <a href={DOCS.knowledge} target="_blank" rel="noreferrer" className="text-accent-text hover:underline">
                  How knowledge works
                </a>
              </>
            }
          />
        ) : (
          <>
            <RefreshError q={q} what="the collections" />
            <Card>
              <table className="w-full text-[13px]">
                <thead className="border-b border-line-subtle text-left text-xs text-fg-muted">
                  <tr>
                    <th className="px-4 py-2 font-medium">Collection</th>
                    <th className="px-4 py-2 font-medium">Changed</th>
                  </tr>
                </thead>
                <tbody className="divide-y divide-line-subtle">
                  {all.map((c) => (
                    <tr key={c.id} data-testid="collection-row">
                      <td className="px-4 py-2.5">
                        <Link to="/knowledge/$collectionId" params={{ collectionId: c.id }} className="font-medium text-fg hover:text-accent-text hover:underline">
                          {c.name}
                        </Link>
                        {c.description && <span className="block text-xs text-fg-muted">{c.description}</span>}
                      </td>
                      <td className="whitespace-nowrap px-4 py-2.5 text-fg-muted">{relativeTime(c.updatedAt)}</td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </Card>
            {usage && (
              <p className="text-xs text-fg-muted" data-testid="knowledge-usage">
                This workspace has {num(usage.documents)} of {num(usage.maxDocuments)} documents, with {fileSize(usage.bytes)} of {fileSize(usage.maxBytes)} of text.
              </p>
            )}
          </>
        )}
      </PageBody>
      {creating && <CollectionDialog onClose={() => setCreating(false)} onSaved={(id) => void navigate({ to: "/knowledge/$collectionId", params: { collectionId: id } })} />}
    </Page>
  );
};
