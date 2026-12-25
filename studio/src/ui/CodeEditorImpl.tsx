import React, { useMemo } from "react";
import CodeMirror, { EditorView } from "@uiw/react-codemirror";
import { json } from "@codemirror/lang-json";
import { markdown } from "@codemirror/lang-markdown";
import { cn } from "./cn";

const yaafTheme = EditorView.theme({
  "&": {
    fontSize: "13px",
    backgroundColor: "var(--yaaf-bg-surface)",
    color: "var(--yaaf-text-primary)",
  },
  ".cm-content": { fontFamily: "var(--yaaf-font-mono)", caretColor: "var(--yaaf-accent)", padding: "8px 0" },
  ".cm-gutters": {
    backgroundColor: "var(--yaaf-bg-canvas)",
    color: "var(--yaaf-text-subtle)",
    borderRight: "1px solid var(--yaaf-border-subtle)",
  },
  ".cm-activeLine": { backgroundColor: "transparent" },
  ".cm-activeLineGutter": { backgroundColor: "var(--yaaf-bg-subtle)", color: "var(--yaaf-text-muted)" },
  "&.cm-focused .cm-selectionBackground, .cm-selectionBackground, ::selection": {
    backgroundColor: "var(--yaaf-accent-subtle) !important",
  },
  "&.cm-focused": { outline: "none" },
  ".cm-cursor": { borderLeftColor: "var(--yaaf-accent)" },
});

export interface CodeEditorProps {
  value: string;
  onChange?: (v: string) => void;
  language?: "json" | "markdown" | "text";
  readOnly?: boolean;
  minHeight?: string;
  maxHeight?: string;
  className?: string;
  lineNumbers?: boolean;
  "aria-label": string;
  "data-testid"?: string;
}

/** CodeMirror editor themed with yaaf tokens (follows light / dark). */
export const CodeEditor: React.FC<CodeEditorProps> = ({
  value,
  onChange,
  language = "text",
  readOnly,
  minHeight = "120px",
  maxHeight,
  className,
  lineNumbers = true,
  ...rest
}) => {
  const extensions = useMemo(() => {
    const ext = [yaafTheme, EditorView.lineWrapping, EditorView.contentAttributes.of({ "aria-label": rest["aria-label"] })];
    if (language === "json") ext.push(json());
    if (language === "markdown") ext.push(markdown());
    return ext;
  }, [language, rest["aria-label"]]);

  return (
    <div
      data-testid={rest["data-testid"]}
      className={cn(
        "overflow-hidden rounded-sm border border-line shadow-sm focus-within:border-accent focus-within:ring-3 focus-within:ring-accent-subtle",
        className,
      )}
    >
      <CodeMirror
        value={value}
        onChange={onChange}
        readOnly={readOnly}
        editable={!readOnly}
        theme="none"
        minHeight={minHeight}
        maxHeight={maxHeight}
        extensions={extensions}
        basicSetup={{
          lineNumbers,
          foldGutter: false,
          highlightActiveLine: !readOnly,
          highlightActiveLineGutter: !readOnly,
          autocompletion: false,
        }}
      />
    </div>
  );
};
