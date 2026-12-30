import React, { useEffect, useMemo, useRef, useState } from "react";
import { Link, useNavigate, useParams } from "@tanstack/react-router";
import type { CustomerAccount } from "@yaaf-ai/react";
import { Activity, Building2, Coins, Plus, Search, UserX, Zap } from "lucide-react";
import { useAccount, useAccounts, useDeleteAccount, useDeleteEndUser, useUpdateAccount, useWorkspace } from "../api/hooks";
import { useCan } from "../auth";
import { AccountLimitFields, accountLimitInputs, parseAccountLimits, type AccountLimitInputs } from "../components/app/accounts";
import { ReadOnlyNotice, RoleGate } from "../components/app/common";
import { ErrorState, RefreshError, tableError } from "../components/app/ErrorState";
import { RunsTable, ThreadsTable } from "../components/app/tables";
import { UsageDashboard } from "../components/app/UsageDashboard";
import { friendlyMessage } from "../lib/errors";
import { compactNum, num, relativeTime, usd } from "../lib/format";
import { DOCS } from "../shell/docs";
import { Page, PageBody, PageHeader } from "../shell/PageHeader";
import {
  Button,
  Card,
  CardBody,
  CardHeader,
  DataTable,
  Dialog,
  DialogContent,
  EmptyState,
  Field,
  IdText,
  Input,
  Skeleton,
  StatTile,
  Tabs,
  TabsContent,
  TabsList,
  TabsTrigger,
  useToast,
  type ColumnDef,
} from "../ui";

const PAGE = 25;
const ID_PATTERN = /^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$/;

const budgetShare = (a: CustomerAccount) => {
  const budget = a.effectiveLimits.monthlyBudgetUsd ?? 0;
  return budget > 0 ? Math.min(100, (a.usage.estimatedCostUsd / budget) * 100) : null;
};

const BudgetBar: React.FC<{ account: CustomerAccount }> = ({ account }) => {
  const pct = budgetShare(account);
  if (pct === null) return <span className="text-xs text-fg-muted">No budget</span>;
  return (
    <div className="flex min-w-32 flex-col gap-1">
      <div className="h-1.5 overflow-hidden rounded-full bg-subtle">
        <div className={pct >= 90 ? "h-full bg-danger" : pct >= 75 ? "h-full bg-warning" : "h-full bg-accent"} style={{ width: `${pct}%` }} />
      </div>
      <span className="text-[11px] text-fg-muted">
        {Math.round(pct)}% of {usd(account.effectiveLimits.monthlyBudgetUsd ?? 0)}
      </span>
    </div>
  );
};

/** The workspace's own customers, whose end users talk to its agents. */
export const CustomerAccountsPage: React.FC = () => {
  const navigate = useNavigate();
  const [q, setQ] = useState("");
  const [offset, setOffset] = useState(0);
  const [adding, setAdding] = useState(false);
  const accounts = useAccounts({ q, offset, limit: PAGE });

  const columns = useMemo<ColumnDef<CustomerAccount>[]>(
    () => [
      {
        id: "account",
        header: "Account",
        enableSorting: false,
        cell: ({ row }) => (
          <div className="flex min-w-0 flex-col">
            <span className="truncate font-medium text-fg">{row.original.name || row.original.id}</span>
            {row.original.name && <IdText id={row.original.id} className="text-[11px]" />}
          </div>
        ),
      },
      { id: "runs", header: "Runs this month", enableSorting: false, meta: { align: "right" }, cell: ({ row }) => <span className="font-mono text-xs">{num(row.original.usage.runs)}</span> },
      {
        id: "tokens",
        header: "Tokens",
        enableSorting: false,
        meta: { align: "right" },
        cell: ({ row }) => <span className="font-mono text-xs">{compactNum(row.original.usage.inputTokens + row.original.usage.outputTokens)}</span>,
      },
      { id: "cost", header: "Est. cost", enableSorting: false, meta: { align: "right" }, cell: ({ row }) => <span className="font-mono text-xs">{usd(row.original.usage.estimatedCostUsd)}</span> },
      { id: "budget", header: "Budget", enableSorting: false, cell: ({ row }) => <BudgetBar account={row.original} /> },
      { id: "created", header: "First seen", enableSorting: false, cell: ({ row }) => <span className="text-xs text-fg-muted">{relativeTime(row.original.createdAt)}</span> },
    ],
    [],
  );

  return (
    <Page>
      <PageHeader
        title="Customer accounts"
        description="The companies or teams that use your agents. Each one's conversations, memory, usage and limits are kept apart."
        actions={
          <RoleGate min="developer">
            <Button variant="primary" onClick={() => setAdding(true)} data-testid="add-account-btn">
              <Plus /> Add account
            </Button>
          </RoleGate>
        }
      />
      <PageBody wide>
        <RefreshError q={accounts} what="customer accounts" />
        <DataTable
          aria-label="Customer accounts"
          columns={columns}
          data={accounts.data?.items ?? []}
          loading={accounts.isPending}
          error={tableError(accounts, "customer accounts")}
          getRowId={(a) => a.id}
          rowTestId="account-row"
          columnPicker={false}
          onRowClick={(a) => void navigate({ to: "/accounts/$accountId", params: { accountId: a.id } })}
          serverPage={{ offset, limit: PAGE, total: accounts.data?.total ?? 0, onOffsetChange: setOffset }}
          toolbar={
            <div className="relative w-full max-w-xs">
              <Search className="pointer-events-none absolute left-2.5 top-1/2 size-4 -translate-y-1/2 text-fg-muted" />
              <Input
                aria-label="Search accounts"
                placeholder="Search name or ID"
                className="pl-8"
                value={q}
                onChange={(e) => {
                  setQ(e.target.value);
                  setOffset(0);
                }}
              />
            </div>
          }
          empty={
            <EmptyState
              icon={<Building2 />}
              title={q ? "No matching accounts" : "No customer accounts yet"}
              description={
                q ? (
                  "Search matches account names and IDs."
                ) : (
                  <>
                    Pass <code className="font-mono text-xs">accountId</code> when your server creates an end-user token, and the account appears here.{" "}
                    <a className="text-accent-text hover:underline" href={DOCS.customerAccounts} target="_blank" rel="noreferrer">
                      Read the guide
                    </a>
                  </>
                )
              }
            />
          }
        />
      </PageBody>
      <AddAccountDialog open={adding} onOpenChange={setAdding} />
    </Page>
  );
};

const AddAccountDialog: React.FC<{ open: boolean; onOpenChange: (o: boolean) => void }> = ({ open, onOpenChange }) => {
  const update = useUpdateAccount();
  const navigate = useNavigate();
  const toast = useToast();
  const [id, setId] = useState("");
  const [name, setName] = useState("");
  const valid = ID_PATTERN.test(id.trim());
  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent
        title="Add account"
        description="Accounts also appear by themselves with their first token. Add one here to set its limits first."
        footer={
          <>
            <Button onClick={() => onOpenChange(false)}>Cancel</Button>
            <Button variant="primary" type="submit" form="add-account-form" disabled={!valid} loading={update.isPending} data-testid="add-account-confirm">
              Add account
            </Button>
          </>
        }
      >
        <form
          id="add-account-form"
          className="flex flex-col gap-4"
          onSubmit={(e) => {
            e.preventDefault();
            if (!valid) return;
            // Without a name, one that the account already has stays.
            update.mutate(
              { id: id.trim(), ...(name.trim() ? { name: name.trim() } : {}) },
              {
                onSuccess: (a) => void navigate({ to: "/accounts/$accountId", params: { accountId: a.id } }),
                onError: (err) => toast({ title: "Couldn't add account", description: friendlyMessage(err), tone: "danger" }),
              },
            );
          }}
        >
          <Field
            label="Account ID"
            htmlFor="account-id"
            hint="Your own id for this customer, the same one your server sends."
            error={id && !valid ? "Use up to 128 letters, digits, dots, dashes and underscores, starting with a letter or digit." : undefined}
          >
            <Input id="account-id" data-testid="account-id" className="font-mono" autoFocus value={id} onChange={(e) => setId(e.target.value)} placeholder="globex" />
          </Field>
          <Field label="Name" htmlFor="account-name" hint="Optional. Only shown in Studio.">
            <Input id="account-name" data-testid="account-name" maxLength={200} value={name} onChange={(e) => setName(e.target.value)} placeholder="Globex Corporation" />
          </Field>
        </form>
      </DialogContent>
    </Dialog>
  );
};

export const CustomerAccountPage: React.FC = () => {
  const { accountId } = useParams({ from: "/shell/accounts/$accountId" });
  const account = useAccount(accountId);
  const a = account.data;
  return (
    <Page>
      <PageHeader title={a?.name || accountId} description={a?.name ? <span className="font-mono text-xs">{accountId}</span> : "Customer account"} />
      <PageBody wide>
        <Link to="/accounts" className="w-fit text-xs text-accent-text hover:underline">
          All customer accounts
        </Link>
        {!a && account.isError ? (
          <ErrorState error={account.error} what="this account" onRetry={() => void account.refetch()} retrying={account.isFetching} />
        ) : !a ? (
          <Skeleton className="h-64" />
        ) : (
          <>
            <RefreshError q={account} what="this account" />
            <div className="grid grid-cols-1 gap-4 sm:grid-cols-3">
              <StatTile label="Estimated cost" icon={<Coins />} value={usd(a.usage.estimatedCostUsd)} hint="This month (UTC)" data-testid="account-cost" />
              <StatTile label="Tokens" icon={<Zap />} value={compactNum(a.usage.inputTokens + a.usage.outputTokens)} hint="This month (UTC)" />
              <StatTile label="Runs" icon={<Activity />} value={num(a.usage.runs)} hint="This month (UTC)" />
            </div>
            <Tabs defaultValue="threads">
              <TabsList>
                <TabsTrigger value="threads">Threads</TabsTrigger>
                <TabsTrigger value="runs">Runs</TabsTrigger>
                <TabsTrigger value="usage">Usage</TabsTrigger>
                <TabsTrigger value="settings" data-testid="account-tab-settings">
                  Limits & data
                </TabsTrigger>
              </TabsList>
              <TabsContent value="threads" className="pt-6">
                <ThreadsTable filter={{ accountId }} />
              </TabsContent>
              <TabsContent value="runs" className="pt-6">
                <RunsTable filter={{ accountId }} />
              </TabsContent>
              <TabsContent value="usage" className="pt-6">
                <UsageDashboard accountId={accountId} />
              </TabsContent>
              <TabsContent value="settings" className="pt-6">
                <AccountSettings account={a} />
              </TabsContent>
            </Tabs>
          </>
        )}
      </PageBody>
    </Page>
  );
};

const AccountSettings: React.FC<{ account: CustomerAccount }> = ({ account }) => {
  const update = useUpdateAccount();
  const ws = useWorkspace();
  const can = useCan();
  const toast = useToast();
  const [name, setName] = useState(account.name ?? "");
  const [limits, setLimits] = useState<AccountLimitInputs>(() => accountLimitInputs(account.limits, true));
  // What the inputs were last synced to. A refetch replaces only those that nobody edited.
  const saved = useMemo(() => ({ name: account.name ?? "", limits: accountLimitInputs(account.limits, true) }), [account.name, account.limits]);
  const baseline = useRef(saved);
  useEffect(() => {
    const prev = baseline.current;
    baseline.current = saved;
    setName((cur) => (cur === prev.name ? saved.name : cur));
    setLimits((cur) => {
      const next = { ...cur };
      for (const k of ["perMinute", "perDay", "budget"] as const) if (cur[k] === prev.limits[k]) next[k] = saved.limits[k];
      return next;
    });
  }, [saved]);
  const parsed = parseAccountLimits(limits, true);
  const dirty = name.trim() !== saved.name || JSON.stringify(parsed) !== JSON.stringify(parseAccountLimits(saved.limits, true));

  return (
    <div className="flex max-w-3xl flex-col gap-6">
      <ReadOnlyNotice min="developer" what="account settings" />
      <form
        onSubmit={(e) => {
          e.preventDefault();
          if (!parsed) return;
          update.mutate(
            { id: account.id, name: name.trim(), limits: parsed },
            {
              onSuccess: () => toast({ title: "Account saved", tone: "success" }),
              onError: (err) => toast({ title: "Couldn't save", description: friendlyMessage(err), tone: "danger" }),
            },
          );
        }}
      >
        <fieldset disabled={!can("developer")}>
          <Card>
            <CardHeader
              title="Name and limits"
              description="Limits cover all of this account's users together. An empty field uses the workspace default. 0 means no limit."
            />
            <CardBody className="flex flex-col gap-4">
              <Field label="Name" htmlFor="account-name-edit">
                <Input id="account-name-edit" data-testid="account-name-edit" className="max-w-sm" maxLength={200} value={name} onChange={(e) => setName(e.target.value)} placeholder={account.id} />
              </Field>
              <AccountLimitFields idPrefix="account-limit" value={limits} onChange={setLimits} inherited={ws.data?.accountLimits} />
              <div className="flex items-center justify-between gap-4">
                <BudgetBar account={account} />
                <Button type="submit" variant="primary" disabled={!dirty || !parsed} loading={update.isPending} data-testid="save-account">
                  Save
                </Button>
              </div>
            </CardBody>
          </Card>
        </fieldset>
      </form>
      <DeleteData account={account} />
    </div>
  );
};

const DeleteData: React.FC<{ account: CustomerAccount }> = ({ account }) => {
  const can = useCan();
  const toast = useToast();
  const navigate = useNavigate();
  const delAccount = useDeleteAccount();
  const delUser = useDeleteEndUser();
  const [open, setOpen] = useState<"user" | "account" | null>(null);
  const [user, setUser] = useState("");
  const [typed, setTyped] = useState("");
  const close = () => {
    setOpen(null);
    setUser("");
    setTyped("");
  };
  if (!can("developer")) return null;
  return (
    <Card className="border-danger/40">
      <CardHeader title="Delete data" description="Deleting removes conversations, files, memories, connected accounts and schedules. Usage records and the audit log stay." />
      <CardBody className="flex flex-wrap items-center gap-3">
        <Button onClick={() => setOpen("user")} data-testid="delete-user-btn">
          <UserX /> Delete one user's data
        </Button>
        <RoleGate min="admin">
          <Button variant="danger" onClick={() => setOpen("account")} data-testid="delete-account-btn">
            Delete account
          </Button>
        </RoleGate>
      </CardBody>
      <Dialog open={open === "user"} onOpenChange={(o) => !o && close()}>
        <DialogContent
          size="sm"
          title="Delete one user's data"
          description={`Deletes everything stored for a user of ${account.name || account.id}. Tokens they already have stop working.`}
          footer={
            <>
              <Button onClick={close}>Cancel</Button>
              <Button
                variant="danger"
                disabled={!user.trim()}
                loading={delUser.isPending}
                data-testid="delete-user-confirm"
                onClick={() =>
                  delUser.mutate(
                    { id: user.trim(), accountId: account.id },
                    {
                      onSuccess: (r) => {
                        toast({ title: r.threads ? `Deleted ${user.trim()} and ${r.threads} thread${r.threads === 1 ? "" : "s"}` : `No threads found for ${user.trim()}`, tone: "success" });
                        close();
                      },
                      onError: (e) => toast({ title: "Not deleted yet", description: friendlyMessage(e), tone: "danger" }),
                    },
                  )
                }
              >
                Delete permanently
              </Button>
            </>
          }
        >
          <Field label="End-user ID" htmlFor="delete-user-id" hint="Your own id for the user, as it shows in Threads.">
            <Input id="delete-user-id" data-testid="delete-user-id" className="font-mono" autoFocus value={user} onChange={(e) => setUser(e.target.value)} />
          </Field>
        </DialogContent>
      </Dialog>
      <Dialog open={open === "account"} onOpenChange={(o) => !o && close()}>
        <DialogContent
          size="sm"
          title={`Delete ${account.name || account.id}?`}
          description="This permanently deletes the account and what is stored for all its users. Tokens they already have stop working."
          footer={
            <>
              <Button onClick={close}>Cancel</Button>
              <Button
                variant="danger"
                disabled={typed !== account.id}
                loading={delAccount.isPending}
                data-testid="delete-account-confirm"
                onClick={() =>
                  delAccount.mutate(account.id, {
                    onSuccess: () => {
                      toast({ title: `Deleted ${account.name || account.id}`, tone: "success" });
                      void navigate({ to: "/accounts" });
                    },
                    onError: (e) => toast({ title: "Not deleted yet", description: friendlyMessage(e), tone: "danger" }),
                  })
                }
              >
                Delete permanently
              </Button>
            </>
          }
        >
          <Field label={`Type ${account.id} to confirm`} htmlFor="delete-account-id">
            <Input id="delete-account-id" data-testid="delete-account-id" className="font-mono" autoFocus value={typed} onChange={(e) => setTyped(e.target.value)} />
          </Field>
        </DialogContent>
      </Dialog>
    </Card>
  );
};
