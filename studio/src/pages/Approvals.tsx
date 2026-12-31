import React, { useState } from "react";
import { Link } from "@tanstack/react-router";
import { Inbox } from "lucide-react";
import type { WaitingApproval } from "@yaaf-ai/react";
import { Page, PageBody, PageHeader } from "../shell/PageHeader";
import { useAnswerApproval, useApprovals } from "../api/hooks";
import { useCan } from "../auth";
import { Badge, Button, Card, EmptyState, Input, Skeleton, useToast } from "../ui";
import { relativeTime } from "../lib/format";
import { errorStatus, friendlyMessage } from "../lib/errors";
import { ReadOnlyNotice } from "../components/app/common";
import { RefreshError, tableError } from "../components/app/ErrorState";

const ApprovalCard: React.FC<{ approval: WaitingApproval }> = ({ approval: a }) => {
  const answer = useAnswerApproval();
  const toast = useToast();
  const [rejecting, setRejecting] = useState(false);
  const [reason, setReason] = useState("");
  const send = (approved: boolean) =>
    answer.mutate(
      { runId: a.runId, callId: a.callId, approved, reason: approved ? "" : reason.trim() },
      {
        onSuccess: () => toast({ title: approved ? `Approved ${a.toolName}` : `Rejected ${a.toolName}`, tone: "success" }),
        onError: (err) =>
          toast({
            // A 404 means someone else answered it, or the run ended while it waited.
            title: errorStatus(err) === 404 ? "This approval is no longer waiting" : "Couldn't send your answer",
            description: friendlyMessage(err),
            tone: "danger",
          }),
      },
    );
  const args = a.args && Object.keys(a.args).length > 0 ? JSON.stringify(a.args, null, 2) : "";
  return (
    <Card className="flex flex-col gap-3 p-4" data-testid="approval-item">
      <div className="flex flex-wrap items-center gap-2 text-[13px]">
        <span className="font-semibold text-fg">{a.agentName || a.agentId}</span>
        <span className="text-fg-secondary">wants to call</span>
        <Badge tone="warning">
          <code>{a.toolName}</code>
        </Badge>
        <span className="ml-auto text-xs text-fg-muted">asked {relativeTime(a.requestedAt)}</span>
      </div>
      {a.reason && <p className="text-[13px] text-fg-secondary">{a.reason}</p>}
      {args && (
        <pre className="max-h-60 overflow-auto rounded-sm border border-line bg-subtle p-3 text-xs text-fg" data-testid="approval-item-args">
          {args}
        </pre>
      )}
      <div className="flex flex-wrap items-center gap-x-4 gap-y-1 text-xs text-fg-muted">
        {a.endUserId && <span>For user {a.endUserId}</span>}
        {a.accountId && <span>Account {a.accountId}</span>}
        <Link to="/threads/$threadId" params={{ threadId: a.threadId }} className="text-accent-text hover:underline">
          Open the conversation
        </Link>
        <Link to="/runs/$runId" params={{ runId: a.runId }} className="text-accent-text hover:underline">
          Open the run
        </Link>
      </div>
      {rejecting ? (
        <form
          className="flex flex-wrap items-center gap-2"
          onSubmit={(e) => {
            e.preventDefault();
            send(false);
          }}
        >
          <Input
            autoFocus
            aria-label="Reason for rejecting"
            placeholder="Reason, which the agent is told (optional)"
            value={reason}
            onChange={(e) => setReason(e.target.value)}
            className="min-w-60 flex-1"
            data-testid="approval-item-reason"
          />
          <Button type="submit" variant="danger" size="sm" loading={answer.isPending} data-testid="approval-item-reject-confirm">
            Reject
          </Button>
          <Button type="button" variant="ghost" size="sm" onClick={() => setRejecting(false)} disabled={answer.isPending}>
            Cancel
          </Button>
        </form>
      ) : (
        <div className="flex items-center gap-2">
          <Button variant="primary" size="sm" onClick={() => send(true)} loading={answer.isPending} data-testid="approval-item-approve">
            Approve
          </Button>
          <Button variant="secondary" size="sm" onClick={() => setRejecting(true)} disabled={answer.isPending} data-testid="approval-item-reject">
            Reject
          </Button>
        </div>
      )}
    </Card>
  );
};

export const ApprovalsPage: React.FC = () => {
  const can = useCan();
  const allowed = can("developer");
  const approvals = useApprovals(allowed);
  return (
    <Page>
      <PageHeader
        title="Approvals"
        description="Tool calls that wait for a person, from every conversation, schedule and background run in this workspace. The run goes on as soon as you answer."
      />
      <PageBody>
        {!allowed ? (
          <ReadOnlyNotice min="developer" what="that approvals are answered by developers and admins" />
        ) : approvals.isLoading ? (
          <Skeleton className="h-32" />
        ) : approvals.data === undefined ? (
          tableError(approvals, "approvals")
        ) : approvals.data.length > 0 ? (
          <div className="flex flex-col gap-3" data-testid="approvals-list">
            <RefreshError q={approvals} what="approvals" />
            {approvals.data.map((a) => (
              <ApprovalCard key={`${a.runId}/${a.callId}`} approval={a} />
            ))}
          </div>
        ) : approvals.isError ? (
          // The last list was empty, but it may be out of date.
          <RefreshError q={approvals} what="approvals" />
        ) : (
          <div data-testid="approvals-empty">
            <EmptyState
              icon={<Inbox />}
              title="Nothing is waiting"
              description="When a tool rule asks for approval, the call shows up here as well as in its conversation."
            />
          </div>
        )}
      </PageBody>
    </Page>
  );
};
