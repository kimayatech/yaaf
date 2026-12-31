import React, { useRef, useState } from "react";
import { Link, useNavigate, useParams } from "@tanstack/react-router";
import { ChevronRight, FileText, FolderGit2, Globe, Pencil, Plus, RefreshCw, Search, Trash2, Upload } from "lucide-react";
import type { KnowledgeDocument, KnowledgeHit, KnowledgeSource, KnowledgeSourceInput } from "@yaaf-ai/react";
import {
  useAccountChoices,
  useCollection,
  useCreateSource,
  useDeleteCollection,
  useDeleteDocument,
  useDeleteSource,
  useDocument,
  useDocuments,
  useRefreshSource,
  useSearchCollection,
  useUploadDocuments,
} from "../api/hooks";
import { useCan } from "../auth";
import { Page, PageBody, PageHeader } from "../shell/PageHeader";
import { Badge, Button, Card, CardBody, CardHeader, Dialog, DialogContent, EmptyState, Field, IconButton, Input, Segmented, Select, Sheet, SheetContent, Skeleton, Textarea, useToast } from "../ui";
import { fileSize, num, relativeTime, shortId } from "../lib/format";
import { friendlyMessage, isNotFound } from "../lib/errors";
import { CollectionDialog } from "../components/app/CollectionDialog";
import { ErrorBanner, ErrorState } from "../components/app/ErrorState";

const FILES = ".pdf,.docx,.md,.markdown,.txt,.html,.htm,.csv,.tsv,.json,.yaml,.yml,.xml,.rst,.log,text/*";
const SHOWN = 50;

const documents = (n: number) => `${num(n)} ${n === 1 ? "document" : "documents"}`;

interface Opened {
  source: string;
  id: string;
  title: string;
}

const Limits: React.FC<{ source: KnowledgeSource }> = ({ source: s }) => (
  <>
    {s.accountId && <Badge title="Only runs for users of this customer account see it">{s.accountId}</Badge>}
    {s.repository && <Badge title="Only runs that work in such a repository see it">{s.repository}</Badge>}
  </>
);

const ConfirmDelete: React.FC<{ title: string; description: string; pending: boolean; onConfirm: () => void; onClose: () => void }> = ({ title, description, pending, onConfirm, onClose }) => (
  <Dialog open onOpenChange={(o) => !o && !pending && onClose()}>
    <DialogContent
      size="sm"
      title={title}
      description={description}
      footer={
        <>
          <Button onClick={onClose} disabled={pending}>
            Cancel
          </Button>
          <Button variant="danger" loading={pending} onClick={onConfirm} data-testid="confirm-delete">
            Delete
          </Button>
        </>
      }
    >
      {null}
    </DialogContent>
  </Dialog>
);

const Documents: React.FC<{ source: KnowledgeSource; canChange: boolean; onOpen: (d: Opened) => void }> = ({ source, canChange, onOpen }) => {
  const q = useDocuments(source.collectionId, source.id, source.sync?.at);
  const del = useDeleteDocument(source.collectionId, source.id);
  const toast = useToast();
  const [removing, setRemoving] = useState<KnowledgeDocument | null>(null);
  const all = q.data?.pages.flatMap((p) => p.documents) ?? [];
  if (q.isPending) return <Skeleton className="m-4 h-16" />;
  if (!q.data) return <ErrorState error={q.error} what="the documents" onRetry={() => void q.refetch()} retrying={q.isFetching} />;
  if (all.length === 0)
    return <p className="px-4 py-3 text-[13px] text-fg-muted">No documents yet.{source.kind === "files" && canChange && " Upload PDF, Word, Markdown, HTML or other text files."}</p>;
  const deletable = canChange && source.kind === "files";
  return (
    <>
      <ul className="divide-y divide-line-subtle">
        {all.map((d) => (
          <li key={d.id} className="flex items-center gap-3 px-4 py-2 text-[13px]" data-testid="document-row">
            <FileText className="size-3.5 shrink-0 text-fg-muted" />
            <button type="button" className="min-w-0 flex-1 cursor-pointer text-left" onClick={() => onOpen({ source: source.id, id: d.id, title: d.title })}>
              <span className="block truncate text-fg hover:underline">{d.title}</span>
              {d.title !== d.name && <span className="block truncate font-mono text-[11px] text-fg-muted">{d.name}</span>}
            </button>
            {d.wordsOnly && (
              <Badge tone="warning" title={`The embeddings service failed. ${source.kind === "files" ? "Upload the file again to repair it." : "yaaf tries again at the next sync."}`}>
                Found by words only
              </Badge>
            )}
            <span className="shrink-0 text-xs text-fg-muted">{fileSize(d.bytes)}</span>
            <span className="hidden shrink-0 text-xs text-fg-muted sm:inline">{relativeTime(d.updatedAt)}</span>
            {deletable && <IconButton label={`Delete ${d.name}`} size="sm" icon={<Trash2 />} onClick={() => setRemoving(d)} />}
          </li>
        ))}
      </ul>
      {q.hasNextPage && (
        <div className="border-t border-line-subtle px-4 py-2">
          <Button size="sm" loading={q.isFetchingNextPage} onClick={() => void q.fetchNextPage()}>
            Show more
          </Button>
        </div>
      )}
      {removing && (
        <ConfirmDelete
          title={`Delete ${removing.name}?`}
          description="Agents stop finding it at once."
          pending={del.isPending}
          onClose={() => setRemoving(null)}
          onConfirm={() =>
            del.mutate(removing.id, {
              onSuccess: () => setRemoving(null),
              onError: (e) => toast({ title: "Couldn't delete the document", description: friendlyMessage(e), tone: "danger" }),
            })
          }
        />
      )}
    </>
  );
};

/** Where a source's documents come from, and what yaaf couldn't read there. */
const Origin: React.FC<{ source: KnowledgeSource }> = ({ source: s }) => {
  const y = s.sync;
  return (
    <div className="flex flex-col gap-1 border-b border-line-subtle px-4 py-3 text-xs text-fg-muted" data-testid="source-origin">
      {s.git && (
        <span className="break-all">
          <span className="font-mono text-fg-secondary">{s.git.url.replace(/^https:\/\//, "")}</span>
          {s.git.folder && (
            <>
              , folder <span className="font-mono">{s.git.folder}</span>
            </>
          )}
          {(y?.branch || s.git.branch) && (
            <>
              , branch <span className="font-mono">{y?.branch ?? s.git.branch}</span>
            </>
          )}
          {y?.commit && (
            <>
              , commit <span className="font-mono">{y.commit.slice(0, 7)}</span>
            </>
          )}
          {s.git.files && (
            <>
              , files <span className="font-mono">{s.git.files.join(" ")}</span>
            </>
          )}
        </span>
      )}
      {s.pages && <span>{s.pages.length === 1 ? "1 web page" : `${num(s.pages.length)} web pages`}</span>}
      <span>
        {y?.at ? `Read ${relativeTime(y.at)}.` : "Not read yet."} {s.kind === "git" ? "yaaf looks for changes every hour." : "yaaf looks for changes every day."}
      </span>
      {y?.error && (
        <span role="status" className="text-danger" data-testid="source-error">
          Couldn't read it: {y.error}
        </span>
      )}
      {!!y?.skipped && (
        <span role="status" className="text-warning" data-testid="source-skipped">
          {y.skipped === 1 ? `1 ${s.git ? "file" : "page"} couldn't be read.` : `${num(y.skipped)} ${s.git ? "files" : "pages"} couldn't be read.`}
          {y.skippedWhy?.map((w) => (
            <span key={w} className="block break-all">
              {w}
            </span>
          ))}
        </span>
      )}
    </div>
  );
};

const KIND_ICON = { files: null, git: FolderGit2, pages: Globe };

const SourceRow: React.FC<{ source: KnowledgeSource; canChange: boolean; startOpen: boolean; onOpen: (d: Opened) => void }> = ({ source: s, canChange, startOpen, onOpen }) => {
  const [open, setOpen] = useState(startOpen);
  const [removing, setRemoving] = useState(false);
  const input = useRef<HTMLInputElement>(null);
  const upload = useUploadDocuments(s.collectionId, s.id);
  const del = useDeleteSource(s.collectionId);
  const refresh = useRefreshSource(s.collectionId);
  const Icon = KIND_ICON[s.kind];
  const toast = useToast();
  const add = (files: File[]) => {
    if (files.length === 0 || upload.isPending) return;
    setOpen(true);
    upload.mutate(files, {
      onSuccess: (failed) => {
        if (failed.length < files.length) toast({ title: `${documents(files.length - failed.length)} uploaded`, tone: "success" });
        if (failed.length > 0)
          toast({
            title: failed.length === 1 ? `Couldn't upload ${failed[0].name}` : `Couldn't upload ${failed.length} files`,
            description: failed.length === 1 ? friendlyMessage(failed[0].error) : `${failed[0].name}: ${friendlyMessage(failed[0].error)}`,
            tone: "danger",
          });
      },
    });
  };
  return (
    <section
      aria-label={s.name}
      className="border-b border-line-subtle last:border-b-0"
      data-testid="source"
      onDragOver={(e) => canChange && s.kind === "files" && e.preventDefault()}
      onDrop={(e) => {
        if (!canChange || s.kind !== "files") return;
        e.preventDefault();
        add(Array.from(e.dataTransfer.files));
      }}
    >
      <div className="flex items-center gap-2 px-4 py-2.5">
        <button type="button" aria-expanded={open} className="flex min-w-0 flex-1 cursor-pointer flex-wrap items-center gap-2 text-left text-[13px]" onClick={() => setOpen(!open)}>
          <ChevronRight className={`size-3.5 shrink-0 text-fg-muted transition-transform ${open ? "rotate-90" : ""}`} />
          {Icon && <Icon className="size-3.5 shrink-0 text-fg-muted" />}
          <span className="font-medium text-fg">{s.name}</span>
          <Limits source={s} />
          <span className="text-xs text-fg-muted">{documents(s.documents)}</span>
          {s.sync?.error && <Badge tone="danger">Can't be read</Badge>}
        </button>
        {canChange && s.kind !== "files" && (
          <Button
            size="sm"
            loading={refresh.isPending || s.sync?.running}
            onClick={() => refresh.mutate(s.id, { onError: (e) => toast({ title: "Couldn't refresh the source", description: friendlyMessage(e), tone: "danger" }) })}
          >
            <RefreshCw /> Refresh
          </Button>
        )}
        {canChange && s.kind === "files" && (
          <>
            <input
              ref={input}
              type="file"
              multiple
              accept={FILES}
              className="hidden"
              aria-label={`Files for ${s.name}`}
              onChange={(e) => {
                add(Array.from(e.target.files ?? []));
                e.target.value = "";
              }}
            />
            <Button size="sm" loading={upload.isPending} onClick={() => input.current?.click()}>
              <Upload /> Upload
            </Button>
          </>
        )}
        {canChange && <IconButton label={`Delete ${s.name}`} size="sm" icon={<Trash2 />} onClick={() => setRemoving(true)} />}
      </div>
      {open && (
        <div className="border-t border-line-subtle bg-subtle/40">
          {s.kind !== "files" && <Origin source={s} />}
          <Documents source={s} canChange={canChange} onOpen={onOpen} />
        </div>
      )}
      {removing && (
        <ConfirmDelete
          title={`Delete ${s.name}?`}
          description={s.documents > 0 ? `This also deletes its ${documents(s.documents)}. You can't undo it.` : "It has no documents."}
          pending={del.isPending}
          onClose={() => setRemoving(false)}
          onConfirm={() => del.mutate(s.id, { onError: (e) => toast({ title: "Couldn't delete the source", description: friendlyMessage(e), tone: "danger" }) })}
        />
      )}
    </section>
  );
};

const AccountInput: React.FC<{ id: string; value: string; onChange: (v: string) => void; none: string }> = ({ id, value, onChange, none }) => {
  const accounts = useAccountChoices().data?.items ?? [];
  return (
    <Select id={id} value={value} onChange={(e) => onChange(e.target.value)}>
      <option value="">{none}</option>
      {accounts.map((a) => (
        <option key={a.id} value={a.id}>
          {a.name || a.id}
        </option>
      ))}
    </Select>
  );
};

const NewSource: React.FC<{ collection: string; onClose: () => void }> = ({ collection, onClose }) => {
  const create = useCreateSource(collection);
  const toast = useToast();
  const [kind, setKind] = useState<KnowledgeSource["kind"]>("files");
  const [url, setUrl] = useState("");
  const [branch, setBranch] = useState("");
  const [folder, setFolder] = useState("");
  const [files, setFiles] = useState("");
  const [pages, setPages] = useState("");
  const [name, setName] = useState("");
  const [accountId, setAccountId] = useState("");
  const [repository, setRepository] = useState("");
  const words = (s: string) => s.split(/[\s,]+/).filter(Boolean);
  const ready = !!name.trim() && (kind !== "git" || !!url.trim()) && (kind !== "pages" || words(pages).length > 0);
  const from: Partial<KnowledgeSourceInput> =
    kind === "git"
      ? { git: { url: url.trim(), branch: branch.trim() || undefined, folder: folder.trim() || undefined, files: words(files).length > 0 ? words(files) : undefined } }
      : kind === "pages"
        ? { pages: pages.split("\n").map((p) => p.trim()).filter(Boolean) }
        : {};
  const submit = (e: React.FormEvent) => {
    e.preventDefault();
    if (!ready || create.isPending) return;
    create.mutate(
      { name: name.trim(), kind, ...from, accountId: accountId || undefined, repository: repository.trim() || undefined },
      { onSuccess: onClose, onError: (err) => toast({ title: "Couldn't add the source", description: friendlyMessage(err), tone: "danger" }) },
    );
  };
  return (
    <Dialog open onOpenChange={(o) => !o && !create.isPending && onClose()}>
      <DialogContent
        title="Add a source"
        description="A group of documents with the same limits. You can't change these settings later."
        data-testid="source-dialog"
        footer={
          <>
            <Button onClick={onClose} disabled={create.isPending}>
              Cancel
            </Button>
            <Button type="submit" form="source-form" variant="primary" disabled={!ready} loading={create.isPending} data-testid="save-source-btn">
              Add
            </Button>
          </>
        }
      >
        <form id="source-form" className="flex flex-col gap-3" onSubmit={submit}>
          <Segmented
            label="Where the documents come from"
            value={kind}
            onChange={setKind}
            options={[
              { value: "files", label: "Files" },
              { value: "git", label: "Git repository" },
              { value: "pages", label: "Web pages" },
            ]}
          />
          <Field label="Name" htmlFor="source-name">
            <Input id="source-name" autoFocus maxLength={100} value={name} onChange={(e) => setName(e.target.value)} placeholder="Articles" />
          </Field>
          {kind === "git" && (
            <>
              <Field label="Repository to read" htmlFor="source-url" hint="yaaf reads a private one with the Git access under Integrations.">
                <Input id="source-url" className="font-mono" value={url} onChange={(e) => setUrl(e.target.value)} placeholder="github.com/acme/handbook" />
              </Field>
              <div className="grid gap-3 md:grid-cols-2">
                <Field label="Folder" htmlFor="source-folder" hint="Empty means all.">
                  <Input id="source-folder" className="font-mono" value={folder} onChange={(e) => setFolder(e.target.value)} placeholder="docs" />
                </Field>
                <Field label="Branch" htmlFor="source-branch" hint="Empty means the main one.">
                  <Input id="source-branch" className="font-mono" value={branch} onChange={(e) => setBranch(e.target.value)} placeholder="main" />
                </Field>
              </div>
              <Field label="Files" htmlFor="source-files" hint="Empty means Markdown, text and HTML files. PDF and Word files need *.pdf and *.docx.">
                <Input id="source-files" className="font-mono" value={files} onChange={(e) => setFiles(e.target.value)} placeholder="*.md *.txt" />
              </Field>
            </>
          )}
          {kind === "pages" && (
            <Field label="Addresses" htmlFor="source-pages" hint="One per line, 100 at most. yaaf reads these pages only, and doesn't follow their links.">
              <Textarea id="source-pages" className="font-mono" rows={5} value={pages} onChange={(e) => setPages(e.target.value)} placeholder="https://help.example.com/returns" />
            </Field>
          )}
          <Field label="Customer account" htmlFor="source-account" hint="Only runs for users of this account see the documents.">
            <AccountInput id="source-account" value={accountId} onChange={setAccountId} none="All" />
          </Field>
          <Field label="Only for work in" htmlFor="source-repository" hint="Only runs that work in this repository see the documents. github.com/acme/* stands for all of an owner's repositories.">
            <Input id="source-repository" className="font-mono" value={repository} onChange={(e) => setRepository(e.target.value)} placeholder="github.com/acme/shop" />
          </Field>
        </form>
      </DialogContent>
    </Dialog>
  );
};

const TrySearch: React.FC<{ collection: string; sources: KnowledgeSource[]; onOpen: (d: Opened) => void }> = ({ collection, sources, onOpen }) => {
  const search = useSearchCollection(collection);
  const [query, setQuery] = useState("");
  const [accountId, setAccountId] = useState("");
  const [repository, setRepository] = useState("");
  const hits: KnowledgeHit[] | undefined = search.data;
  const submit = (e: React.FormEvent) => {
    e.preventDefault();
    if (query.trim()) search.mutate({ query, accountId: accountId || undefined, repositories: repository.trim() ? [repository.trim()] : undefined });
  };
  return (
    <Card>
      <CardHeader title="Try a search" description="Shows the passages that an agent would get." />
      <CardBody className="flex flex-col gap-3">
        <form className="flex flex-col gap-3" onSubmit={submit}>
          <Field label="Question" htmlFor="search-query">
            <Input id="search-query" maxLength={1000} value={query} onChange={(e) => setQuery(e.target.value)} placeholder="How long can I return a lamp?" />
          </Field>
          {sources.some((s) => s.accountId) && (
            <Field label="For a user of" htmlFor="search-account">
              <AccountInput id="search-account" value={accountId} onChange={setAccountId} none="No account" />
            </Field>
          )}
          {sources.some((s) => s.repository) && (
            <Field label="Working in" htmlFor="search-repository">
              <Input id="search-repository" className="font-mono" value={repository} onChange={(e) => setRepository(e.target.value)} placeholder="No repository" />
            </Field>
          )}
          <Button type="submit" className="self-start" disabled={!query.trim()} loading={search.isPending} data-testid="search-btn">
            <Search /> Search
          </Button>
        </form>
        {search.isError && <ErrorBanner error={search.error} what="the passages" />}
        {hits?.length === 0 && (
          <p className="text-[13px] text-fg-muted" data-testid="no-hits">
            Nothing found.
          </p>
        )}
        {hits?.map((h, i) => (
          <button
            key={i}
            type="button"
            className="flex cursor-pointer flex-col gap-1 rounded-sm border border-line p-3 text-left hover:border-line-strong"
            onClick={() => onOpen({ source: h.sourceId, id: h.documentId, title: h.title })}
            data-testid="search-hit"
          >
            <span className="text-xs font-medium text-fg">{h.heading || h.title}</span>
            <span className="line-clamp-6 whitespace-pre-wrap break-words text-xs text-fg-secondary">{h.text}</span>
          </button>
        ))}
      </CardBody>
    </Card>
  );
};

const DocumentText: React.FC<{ collection: string; opened: Opened }> = ({ collection, opened }) => {
  const q = useDocument(collection, opened.source, opened.id);
  const d = q.data;
  return (
    <SheetContent title={d?.title ?? opened.title} description={d ? `${d.name}, ${fileSize(d.bytes)}` : undefined}>
      {q.isPending ? (
        <Skeleton className="h-64" />
      ) : !d ? (
        <ErrorState error={q.error} what="this document" />
      ) : (
        <div className="flex flex-col gap-3">
          {d.url && /^https?:\/\//i.test(d.url) && (
            <a href={d.url} target="_blank" rel="noopener noreferrer" className="truncate text-[13px] text-accent-text hover:underline">
              {d.url}
            </a>
          )}
          <pre className="whitespace-pre-wrap break-words font-sans text-[13px] text-fg-secondary" data-testid="document-text">
            {d.text}
          </pre>
        </div>
      )}
    </SheetContent>
  );
};

export const KnowledgeDetailPage: React.FC = () => {
  const { collectionId } = useParams({ strict: false }) as { collectionId: string };
  const q = useCollection(collectionId);
  const canChange = useCan()("developer");
  const del = useDeleteCollection();
  const navigate = useNavigate();
  const toast = useToast();
  const [dialog, setDialog] = useState<"edit" | "source" | "delete" | null>(null);
  const [opened, setOpened] = useState<Opened | null>(null);
  const [filter, setFilter] = useState("");
  const c = q.data;
  if (q.isError && !c) {
    return (
      <div className="flex h-full items-center justify-center">
        <ErrorState
          error={q.error}
          what="this collection"
          onRetry={isNotFound(q.error) ? undefined : () => void q.refetch()}
          retrying={q.isFetching}
          action={
            <Button asChild>
              <Link to="/knowledge">Back to knowledge</Link>
            </Button>
          }
        />
      </div>
    );
  }
  const wanted = filter.trim().toLowerCase();
  const sources = (c?.sources ?? []).filter((s) => [s.name, s.accountId, s.repository].some((v) => v?.toLowerCase().includes(wanted)));
  return (
    <Page>
      <PageHeader
        crumbs={[{ label: "Knowledge", to: "/knowledge" }, { label: shortId(collectionId) }]}
        title={c?.name ?? "Collection"}
        description={c?.description}
        actions={
          c && canChange ? (
            <>
              <IconButton label="Delete collection" icon={<Trash2 />} onClick={() => setDialog("delete")} />
              <IconButton label="Edit collection" icon={<Pencil />} onClick={() => setDialog("edit")} />
              <Button variant="primary" size="sm" onClick={() => setDialog("source")} data-testid="new-source-btn">
                <Plus /> Add source
              </Button>
            </>
          ) : null
        }
      />
      <PageBody wide>
        {!c ? (
          <Skeleton className="h-96" />
        ) : (
          <>
            {q.isError && <ErrorBanner error={q.error} what="this collection" onRetry={() => void q.refetch()} />}
            <div className="grid items-start gap-6 lg:grid-cols-[1fr_380px]">
              <Card>
                <CardHeader
                  title="Sources"
                  description="Each has its own documents, and can be limited to one customer account or repository."
                  actions={c.sources.length > 10 ? <Input aria-label="Find a source" placeholder="Find a source" value={filter} onChange={(e) => setFilter(e.target.value)} /> : undefined}
                />
                {c.sources.length === 0 ? (
                  <EmptyState icon={<FileText />} title="No sources yet" description={canChange ? "Add one with your files, a Git repository or web pages." : "A developer can add one."} />
                ) : (
                  sources.slice(0, SHOWN).map((s) => <SourceRow key={s.id} source={s} canChange={canChange} startOpen={c.sources.length === 1} onOpen={setOpened} />)
                )}
                {sources.length > SHOWN && (
                  <p className="border-t border-line-subtle px-4 py-3 text-xs text-fg-muted">
                    {num(SHOWN)} of {num(sources.length)} sources. Type a name, account or repository above to find another.
                  </p>
                )}
                {c.sources.length > 0 && sources.length === 0 && <p className="px-4 py-3 text-[13px] text-fg-muted">No source matches.</p>}
              </Card>
              <TrySearch collection={c.id} sources={c.sources} onOpen={setOpened} />
            </div>
          </>
        )}
      </PageBody>
      {dialog === "edit" && c && <CollectionDialog saved={c} onClose={() => setDialog(null)} onSaved={() => setDialog(null)} />}
      {dialog === "source" && <NewSource collection={collectionId} onClose={() => setDialog(null)} />}
      {dialog === "delete" && c && (
        <ConfirmDelete
          title={`Delete ${c.name}?`}
          description="This also deletes its sources and documents. Agents that use it can no longer search them. You can't undo it."
          pending={del.isPending}
          onClose={() => setDialog(null)}
          onConfirm={() =>
            del.mutate(c.id, {
              onSuccess: () => void navigate({ to: "/knowledge" }),
              onError: (e) => toast({ title: "Couldn't delete the collection", description: friendlyMessage(e), tone: "danger" }),
            })
          }
        />
      )}
      <Sheet open={!!opened} onOpenChange={(o) => !o && setOpened(null)}>
        {opened && <DocumentText collection={collectionId} opened={opened} />}
      </Sheet>
    </Page>
  );
};
