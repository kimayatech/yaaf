import React, { useState } from "react";
import { Panel, PanelGroup } from "react-resizable-panels";
import { YaafChat, type HarnessName } from "@yaaf-ai/react";
import { Columns3, MessageSquare, RotateCcw, Send } from "lucide-react";
import { API_BASE, client } from "../../api/client";
import { useTheme } from "../../theme";
import { useCan } from "../../auth";
import { Button, Checkbox, Input, Segmented, Skeleton } from "../../ui";
import { ErrorBoundary } from "../../components/app/ErrorState";
import { friendlyMessage } from "../../lib/errors";
import { HARNESS_COLOR, HARNESS_DEFAULT_MODEL, HARNESS_LABEL } from "../../lib/format";
import { Inspector } from "../../components/app/Inspector";
import { ProviderSetupNotice } from "../../components/app/ProviderSetup";
import { useAgentWorkspace } from "./context";
import { PreviewChat, ResizeHandle } from "./Preview";

const ALL_TARGETS = (Object.keys(HARNESS_LABEL) as HarnessName[]).map((h) => ({ harness: h, model: HARNESS_DEFAULT_MODEL[h] }));

export const TestTab: React.FC = () => {
  const ws = useAgentWorkspace();
  const can = useCan();
  const [mode, setMode] = useState<"single" | "compare">("single");
  return (
    <div className="flex h-full min-h-0 flex-col">
      <div className="flex h-11 shrink-0 items-center justify-between gap-3 border-b border-line bg-surface px-4">
        <Segmented
          label="Playground mode"
          value={mode}
          onChange={setMode}
          options={[
            { value: "single", label: "Single", icon: <MessageSquare className="size-3.5" />, testId: "single-mode-toggle" },
            { value: "compare", label: "Compare harnesses", icon: <Columns3 className="size-3.5" />, testId: "compare-mode-toggle" },
          ]}
        />
        <span className="hidden flex-1 text-right text-xs text-fg-muted md:block">
          {mode === "single"
            ? ws.dirty
              ? "Runs your unsaved draft's harness and model. Instruction and tool changes apply after publish."
              : `Chat with v${ws.agent.latestVersion}. Switching harness keeps the thread.`
            : "Send one prompt to several harnesses at once, each on its own thread."}
        </span>
      </div>
      {mode === "single" && (
        <ProviderSetupNotice
          className="m-3 mb-0"
          harness={ws.draft.runtime.harness}
          clusterId={ws.draft.runtime.clusterId}
          onUseDemo={!can("developer") ? undefined : () => {
            const next = structuredClone(ws.draft);
            next.runtime.harness = "demo";
            next.runtime.model = "demo";
            next.runtime.providerBaseUrl = "";
            ws.setDraft(next);
          }}
        />
      )}
      <div className="min-h-0 flex-1">
        {mode === "single" ? (
          <PanelGroup direction="horizontal" autoSaveId="yaaf.test" className="h-full">
            <Panel defaultSize={62} minSize={35}>
              <PreviewChat title="Playground" showInspector={false} />
            </Panel>
            <ResizeHandle />
            <Panel defaultSize={38} minSize={22} className="bg-surface">
              <ErrorBoundary area="the inspector">
                <Inspector events={ws.events} className="h-full" />
              </ErrorBoundary>
            </Panel>
          </PanelGroup>
        ) : (
          <CompareView />
        )}
      </div>
    </div>
  );
};

type ColumnState = { status: "idle" } | { status: "starting" } | { status: "error"; error: unknown; prompt: string };

const CompareView: React.FC = () => {
  const ws = useAgentWorkspace();
  const { theme } = useTheme();
  const [selected, setSelected] = useState<HarnessName[]>(["claude-agent-sdk", "openai-agents-sdk", "pi"]);
  // Compare threads are created lazily on the first broadcast, one per harness.
  const [threads, setThreads] = useState<Record<string, string>>({});
  const [columns, setColumns] = useState<Record<string, ColumnState>>({});
  const [text, setText] = useState("");
  const [busy, setBusy] = useState(false);
  const targets = ALL_TARGETS.filter((t) => selected.includes(t.harness));

  const runOn = async (t: (typeof ALL_TARGETS)[number], prompt: string) => {
    setColumns((c) => ({ ...c, [t.harness]: { status: "starting" } }));
    try {
      let id = threads[t.harness];
      if (!id) {
        id = (await client.createThread(ws.agent.id, `compare-${t.harness}`)).id;
        setThreads((m) => ({ ...m, [t.harness]: id }));
      }
      await client.sendMessage(id, prompt, { harness: t.harness, model: t.model });
      setColumns((c) => ({ ...c, [t.harness]: { status: "idle" } }));
    } catch (error) {
      setColumns((c) => ({ ...c, [t.harness]: { status: "error", error, prompt } }));
    }
  };

  const broadcast = async (e: React.FormEvent) => {
    e.preventDefault();
    const prompt = text.trim();
    if (!prompt || busy) return;
    setText("");
    setBusy(true);
    try {
      await Promise.all(targets.map((t) => runOn(t, prompt)));
    } finally {
      setBusy(false);
    }
  };

  return (
    <div className="flex h-full min-h-0 flex-col gap-3 p-3">
      <div className="flex flex-wrap items-center gap-4 px-1 text-[13px]">
        <span className="text-xs font-medium text-fg-muted">Harnesses</span>
        {ALL_TARGETS.map((t) => (
          <label key={t.harness} className="flex cursor-pointer items-center gap-2 text-fg-secondary">
            <Checkbox
              checked={selected.includes(t.harness)}
              onCheckedChange={(v) =>
                setSelected((s) => (v ? [...s, t.harness] : s.length > 1 ? s.filter((x) => x !== t.harness) : s))
              }
              aria-label={HARNESS_LABEL[t.harness]}
            />
            <span aria-hidden className="size-2 rounded-full" style={{ background: HARNESS_COLOR[t.harness] }} />
            {HARNESS_LABEL[t.harness]}
          </label>
        ))}
      </div>
      <div className="grid min-h-0 flex-1 gap-3" style={{ gridTemplateColumns: `repeat(${targets.length}, minmax(0, 1fr))` }}>
        {targets.map((t) => {
          const col = columns[t.harness] ?? { status: "idle" };
          return (
            <section key={t.harness} className="flex min-h-0 flex-col gap-1.5" aria-label={HARNESS_LABEL[t.harness]}>
              <div className="flex items-center justify-between px-1">
                <span className="flex items-center gap-1.5 text-xs font-semibold text-fg">
                  <span aria-hidden className="size-2 rounded-full" style={{ background: HARNESS_COLOR[t.harness] }} />
                  {HARNESS_LABEL[t.harness]}
                </span>
                <span className="font-mono text-[11px] text-fg-muted">{t.model}</span>
              </div>
              {col.status === "error" && (
                <div role="alert" className="flex items-center gap-2 rounded-sm border border-danger/30 bg-danger-subtle px-2.5 py-1.5 text-xs text-danger">
                  <span className="flex-1">
                    {threads[t.harness] ? "Couldn't send." : "Couldn't start a thread."} {friendlyMessage(col.error)}
                  </span>
                  <Button size="sm" onClick={() => void runOn(t, col.prompt)}>
                    <RotateCcw /> Retry
                  </Button>
                </div>
              )}
              <div className="min-h-0 flex-1">
                <ErrorBoundary area={HARNESS_LABEL[t.harness]}>
                  {threads[t.harness] ? (
                    <YaafChat
                      baseUrl={API_BASE}
                      threadId={threads[t.harness]}
                      theme={theme}
                      agentName={HARNESS_LABEL[t.harness]}
                      suggestedPrompts={[]}
                      turnOverrides={{ harness: t.harness, model: t.model }}
                      showRunDetails
                    />
                  ) : col.status === "starting" ? (
                    <Skeleton className="h-full" />
                  ) : (
                    <div className="flex h-full items-center justify-center rounded-md border border-dashed border-line px-4 text-center text-xs text-fg-muted">
                      Send a prompt below to start a thread on {HARNESS_LABEL[t.harness]}.
                    </div>
                  )}
                </ErrorBoundary>
              </div>
            </section>
          );
        })}
      </div>
      <form onSubmit={broadcast} className="flex items-center gap-2">
        <Input
          data-testid="compare-broadcast-input"
          aria-label="Prompt to broadcast"
          className="h-9 flex-1"
          value={text}
          onChange={(e) => setText(e.target.value)}
          placeholder={`Send one prompt to ${targets.length} harnesses…`}
        />
        <Button type="submit" variant="primary" size="lg" loading={busy} disabled={!text.trim()} data-testid="compare-broadcast-btn">
          <Send /> Run on {targets.length}
        </Button>
      </form>
    </div>
  );
};
