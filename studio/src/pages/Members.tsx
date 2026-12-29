import React, { useMemo, useState } from "react";
import type { Member, Role } from "@yaaf-ai/react";
import { MoreHorizontal, Trash2, UserPlus, Users } from "lucide-react";
import { useInviteMember, useMembers, useRemoveMember, useUpdateMemberRole } from "../api/hooks";
import { ROLE_DESCRIPTION, ROLE_LABEL, useCan, useCurrentUser } from "../auth";
import { Page, PageBody, PageHeader } from "../shell/PageHeader";
import {
  Avatar,
  Badge,
  Button,
  Card,
  DataTable,
  Dialog,
  DialogContent,
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuTrigger,
  EmptyState,
  Field,
  IconButton,
  Input,
  Select,
  useToast,
  type ColumnDef,
} from "../ui";
import { relativeTime } from "../lib/format";
import { ReadOnlyNotice, RoleGate } from "../components/app/common";
import { RefreshError, tableError } from "../components/app/ErrorState";
import { friendlyMessage } from "../lib/errors";

const ROLES: Role[] = ["admin", "developer", "viewer"];

export const MembersPage: React.FC = () => {
  const members = useMembers();
  const can = useCan();
  const me = useCurrentUser();
  const update = useUpdateMemberRole();
  const remove = useRemoveMember();
  const toast = useToast();
  const [inviteOpen, setInviteOpen] = useState(false);

  const columns = useMemo<ColumnDef<Member>[]>(
    () => [
      {
        id: "member",
        header: "Member",
        accessorFn: (m) => m.name || m.email,
        cell: ({ row }) => {
          const m = row.original;
          return (
            <div className="flex items-center gap-2.5">
              <Avatar name={m.name || m.email} />
              <div className="flex min-w-0 flex-col">
                <span className="truncate font-medium text-fg">
                  {m.name || m.email}
                  {m.email === me.email && <span className="ml-1.5 text-xs font-normal text-fg-muted">(you)</span>}
                </span>
                {m.name && <span className="truncate text-xs text-fg-muted">{m.email}</span>}
              </div>
            </div>
          );
        },
      },
      {
        id: "role",
        header: "Role",
        accessorKey: "role",
        cell: ({ row }) =>
          can("admin") ? (
            <Select
              aria-label={`Role for ${row.original.email}`}
              className="h-7 w-32 text-xs"
              value={row.original.role}
              data-testid="member-role-select"
              onChange={(e) =>
                update.mutate(
                  { id: row.original.id, role: e.target.value as Role },
                  {
                    onSuccess: (m) => toast({ title: `${m.email} is now ${ROLE_LABEL[m.role]}`, tone: "success" }),
                    onError: (err) => toast({ title: "Couldn't change role", description: friendlyMessage(err), tone: "danger" }),
                  },
                )
              }
            >
              {ROLES.map((r) => (
                <option key={r} value={r}>
                  {ROLE_LABEL[r]}
                </option>
              ))}
            </Select>
          ) : (
            <Badge tone={row.original.role === "admin" ? "accent" : "neutral"}>{ROLE_LABEL[row.original.role]}</Badge>
          ),
      },
      {
        id: "status",
        header: "Status",
        accessorKey: "status",
        cell: ({ getValue }) => {
          const s = getValue<string>();
          if (s === "active") return <Badge tone="success" dot>Active</Badge>;
          return s === "suspended" ? <Badge tone="danger" dot>Suspended</Badge> : <Badge tone="warning" dot>Invited</Badge>;
        },
      },
      { id: "source", header: "Source", accessorKey: "source", cell: ({ getValue }) => <span className="text-xs text-fg-secondary">{({ sso: "SSO", scim: "SCIM", signup: "Signup" } as Record<string, string>)[getValue<string>()] ?? "Invite"}</span> },
      {
        id: "last",
        header: "Last active",
        accessorKey: "lastActiveAt",
        cell: ({ getValue }) => <span className="text-xs text-fg-muted">{relativeTime(getValue<string>())}</span>,
      },
      {
        id: "actions",
        header: () => <span className="sr-only">Actions</span>,
        enableSorting: false,
        enableHiding: false,
        cell: ({ row }) =>
          can("admin") ? (
            <div className="flex justify-end">
              <DropdownMenu>
                <DropdownMenuTrigger asChild>
                  <IconButton label={`Actions for ${row.original.email}`} size="sm" icon={<MoreHorizontal />} />
                </DropdownMenuTrigger>
                <DropdownMenuContent align="end">
                  <DropdownMenuItem
                    icon={<Trash2 />}
                    destructive
                    onSelect={() =>
                      remove.mutate(row.original.id, {
                        onSuccess: () => toast({ title: `Removed ${row.original.email}`, tone: "success" }),
                        onError: (err) => toast({ title: "Couldn't remove member", description: friendlyMessage(err), tone: "danger" }),
                      })
                    }
                  >
                    Remove from workspace
                  </DropdownMenuItem>
                </DropdownMenuContent>
              </DropdownMenu>
            </div>
          ) : null,
      },
    ],
    [can, me.email, update, remove, toast],
  );

  return (
    <Page>
      <PageHeader
        title="Members & roles"
        description="People with access to this workspace. People who sign in with SSO from an allowed domain can join without an invitation."
        actions={
          <RoleGate min="admin">
            <Button variant="primary" onClick={() => setInviteOpen(true)} data-testid="invite-member-btn">
              <UserPlus /> Invite member
            </Button>
          </RoleGate>
        }
      />
      <PageBody>
        <ReadOnlyNotice min="admin" what="members" />
        <RefreshError q={members} what="members" />
        <DataTable
          aria-label="Members"
          columns={columns}
          data={members.data ?? []}
          loading={members.isPending}
          error={tableError(members, "members")}
          getRowId={(m) => m.id}
          rowTestId="member-row"
          columnPicker={false}
          empty={<EmptyState icon={<Users />} title="No members yet" description="Invite teammates, or configure SSO so they can join with their work account." />}
        />
        <Card className="p-4">
          <h2 className="mb-3 text-sm font-semibold text-fg">Roles</h2>
          <dl className="grid gap-3 sm:grid-cols-3">
            {ROLES.map((r) => (
              <div key={r} className="flex flex-col gap-1 rounded-sm border border-line-subtle bg-subtle p-3">
                <dt className="text-[13px] font-medium text-fg">{ROLE_LABEL[r]}</dt>
                <dd className="text-xs text-fg-secondary">{ROLE_DESCRIPTION[r]}</dd>
              </div>
            ))}
          </dl>
        </Card>
      </PageBody>
      <InviteDialog open={inviteOpen} onOpenChange={setInviteOpen} />
    </Page>
  );
};

const InviteDialog: React.FC<{ open: boolean; onOpenChange: (o: boolean) => void }> = ({ open, onOpenChange }) => {
  const invite = useInviteMember();
  const toast = useToast();
  const [email, setEmail] = useState("");
  const [role, setRole] = useState<Role>("developer");
  const valid = /^[^@\s]+@[^@\s]+\.[^@\s]+$/.test(email);
  const submit = (e: React.FormEvent) => {
    e.preventDefault();
    if (!valid) return;
    invite.mutate(
      { email, role },
      {
        onSuccess: () => {
          toast({ title: `Invited ${email}`, description: `They join when they sign in at ${window.location.origin} with this address.`, tone: "success" });
          setEmail("");
          onOpenChange(false);
        },
        onError: (err) => toast({ title: "Couldn't invite", description: friendlyMessage(err), tone: "danger" }),
      },
    );
  };
  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent
        title="Invite member"
        description="They join your organization when they sign in with this address."
        footer={
          <>
            <Button onClick={() => onOpenChange(false)}>Cancel</Button>
            <Button variant="primary" type="submit" form="invite-form" disabled={!valid} loading={invite.isPending} data-testid="invite-confirm">
              Invite
            </Button>
          </>
        }
      >
        <form id="invite-form" onSubmit={submit} className="flex flex-col gap-4">
          <Field label="Work email" htmlFor="invite-email">
            <Input id="invite-email" data-testid="invite-email" type="email" autoFocus value={email} onChange={(e) => setEmail(e.target.value)} placeholder="name@company.com" />
          </Field>
          <Field label="Role" htmlFor="invite-role" hint={ROLE_DESCRIPTION[role]}>
            <Select id="invite-role" data-testid="invite-role" value={role} onChange={(e) => setRole(e.target.value as Role)}>
              {ROLES.map((r) => (
                <option key={r} value={r}>
                  {ROLE_LABEL[r]}
                </option>
              ))}
            </Select>
          </Field>
        </form>
      </DialogContent>
    </Dialog>
  );
};
