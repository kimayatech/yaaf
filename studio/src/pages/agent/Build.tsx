import React, { useEffect, useRef, useState } from "react";
import { Panel, PanelGroup } from "react-resizable-panels";
import { AlertCircle, Braces, FileCode2, FormInput, Info } from "lucide-react";
import type { AgentSpec } from "@yaaf-ai/react";
import { useCan } from "../../auth";
import { CodeEditor, CopyButton, Segmented } from "../../ui";
import { ReadOnlyNotice } from "../../components/app/common";
import { ErrorBoundary } from "../../components/app/ErrorState";
import { normalizeSpec, specsEqual, toYaml, validateSpecShape } from "../../lib/spec";
import { useAgentWorkspace } from "./context";
import { SpecForm } from "./SpecForm";
import { PreviewChat, ResizeHandle } from "./Preview";

const SECTIONS = [
  ["section-general", "General"],
  ["section-model", "Harness & model"],
  ["section-instructions", "Instructions"],
  ["section-tools", "Tools"],
  ["section-policies", "Policies"],
  ["section-channels", "Channels"],
] as const;

type Mode = "form" | "json" | "yaml";

export const BuildTab: React.FC = () => {
  const ws = useAgentWorkspace();
  const [mode, setMode] = useState<Mode>("form");
  // Problems in the JSON text. While there are any, the user stays in JSON mode so the
  // invalid text is never silently dropped.
  const [jsonErrors, setJsonErrors] = useState<string[]>([]);
  const [switchBlocked, setSwitchBlocked] = useState(false);

  const changeMode = (m: Mode) => {
    if (mode === "json" && m !== "json" && jsonErrors.length > 0) {
      setSwitchBlocked(true);
      return;
    }
    setSwitchBlocked(false);
    if (m !== "json") setJsonErrors([]);
    setMode(m);
  };

  // A link such as Home's "Add a tool" names a section. The form renders after the
  // agent loads, which is later than the router looks for the element, so scroll here.
  useEffect(() => {
    const id = window.location.hash.slice(1);
    if (mode === "form" && SECTIONS.some(([section]) => section === id)) {
      document.getElementById(id)?.scrollIntoView({ block: "start" });
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, []);

  return (
    <PanelGroup direction="horizontal" autoSaveId="yaaf.build" className="h-full">
      <Panel defaultSize={58} minSize={35}>
        <div className="flex h-full min-h-0 flex-col">
          <div className="flex h-10 shrink-0 items-center justify-between gap-3 border-b border-line bg-surface px-4">
            <nav aria-label="Spec sections" className="hidden gap-3 overflow-x-auto text-xs text-fg-muted lg:flex">
              {mode === "form" &&
                SECTIONS.map(([id, label]) => (
                  <a
                    key={id}
                    href={`#${id}`}
                    onClick={(e) => {
                      e.preventDefault();
                      document.getElementById(id)?.scrollIntoView({ behavior: "smooth", block: "start" });
                    }}
                    className="whitespace-nowrap hover:text-fg"
                  >
                    {label}
                  </a>
                ))}
            </nav>
            <Segmented
              label="Editor mode"
              value={mode}
              onChange={changeMode}
              className="ml-auto"
              options={[
                { value: "form", label: "Form", icon: <FormInput className="size-3.5" />, testId: "editor-mode-form" },
                { value: "json", label: "JSON", icon: <Braces className="size-3.5" />, testId: "editor-mode-json" },
                { value: "yaml", label: "YAML", icon: <FileCode2 className="size-3.5" />, testId: "editor-mode-yaml" },
              ]}
            />
          </div>
          <div className="min-h-0 flex-1 overflow-y-auto bg-canvas">
            <div className="mx-auto flex max-w-3xl flex-col gap-4 px-5 py-5">
              <ReadOnlyNotice min="developer" what="this agent's configuration" />
              <ErrorBoundary area="the spec editor" resetKey={mode}>
                {mode === "form" ? (
                  <SpecForm spec={ws.draft} onChange={ws.setDraft} />
                ) : mode === "json" ? (
                  <JsonEditor
                    spec={ws.draft}
                    onChange={ws.setDraft}
                    onErrors={(e) => {
                      setJsonErrors(e);
                      if (e.length === 0) setSwitchBlocked(false);
                    }}
                    switchBlocked={switchBlocked}
                  />
                ) : (
                  <YamlView spec={ws.draft} />
                )}
              </ErrorBoundary>
            </div>
          </div>
        </div>
      </Panel>
      <ResizeHandle />
      <Panel defaultSize={42} minSize={25}>
        <ErrorBoundary area="the test panel">
          <PreviewChat />
        </ErrorBoundary>
      </Panel>
    </PanelGroup>
  );
};

const pretty = (s: AgentSpec) => JSON.stringify(s, null, 2);

/**
 * Raw JSON editing. The text the user types is kept as-is while they edit (no reformatting
 * under the cursor). Each change is parsed and shape-checked; a valid spec updates the
 * draft. The text is reformatted only on blur. External changes to the draft (discard,
 * restore, loading a newer version) replace the text.
 */
const JsonEditor: React.FC<{
  spec: AgentSpec;
  onChange: (s: AgentSpec) => void;
  onErrors: (errors: string[]) => void;
  switchBlocked: boolean;
}> = ({ spec, onChange, onErrors, switchBlocked }) => {
  const can = useCan();
  const [text, setText] = useState(() => pretty(spec));
  const [errors, setErrors] = useState<string[]>([]);
  /** The spec this editor last pushed into the draft; anything else arriving is an external change. */
  const lastEmitted = useRef<AgentSpec | null>(spec);

  useEffect(() => {
    if (lastEmitted.current && specsEqual(lastEmitted.current, spec)) return;
    lastEmitted.current = spec;
    setText(pretty(spec));
    setErrors([]);
    onErrors([]);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [spec]);

  const handle = (v: string) => {
    setText(v);
    let parsed: unknown;
    try {
      parsed = JSON.parse(v);
    } catch (e) {
      const errs = [`Invalid JSON: ${(e as Error).message}`];
      setErrors(errs);
      onErrors(errs);
      return;
    }
    const errs = validateSpecShape(parsed);
    setErrors(errs);
    onErrors(errs);
    if (errs.length) return;
    const next = normalizeSpec(parsed);
    lastEmitted.current = next;
    onChange(next);
  };

  return (
    <div
      className="flex flex-col gap-2"
      onBlur={(e) => {
        if (e.currentTarget.contains(e.relatedTarget as Node | null)) return;
        // Format on blur, only when the text is valid.
        if (errors.length === 0) setText(pretty(spec));
      }}
    >
      <CodeEditor
        aria-label="Agent spec JSON"
        data-testid="spec-json-editor"
        language="json"
        value={text}
        readOnly={!can("developer")}
        minHeight="480px"
        onChange={handle}
      />
      {errors.length > 0 && (
        <div role="alert" data-testid="spec-json-errors" className="animate-reveal flex flex-col gap-1 rounded-sm border border-danger/30 bg-danger-subtle px-3 py-2 text-xs text-danger">
          <span className="flex items-center gap-1.5 font-medium">
            <AlertCircle className="size-3.5" />
            {switchBlocked ? "Fix these problems before switching views. Your text is kept." : "The draft keeps the last valid spec until these are fixed."}
          </span>
          <ul className="list-disc pl-6">
            {errors.slice(0, 6).map((e) => (
              <li key={e}>{e}</li>
            ))}
            {errors.length > 6 && <li>and {errors.length - 6} more</li>}
          </ul>
        </div>
      )}
    </div>
  );
};

/** Read-only YAML rendering of the draft, for reading and copying into GitOps repos. */
const YamlView: React.FC<{ spec: AgentSpec }> = ({ spec }) => {
  const yaml = toYaml(spec);
  return (
    <div className="flex flex-col gap-2" data-testid="spec-yaml-view">
      <div className="flex items-center justify-between gap-2 text-xs text-fg-muted">
        <span className="flex items-center gap-1.5">
          <Info className="size-3.5" /> YAML view is read-only. Edit in Form or JSON.
        </span>
        <CopyButton value={yaml} label="Copy YAML" />
      </div>
      <CodeEditor aria-label="Agent spec YAML (read-only)" language="text" value={yaml} readOnly minHeight="480px" />
    </div>
  );
};
