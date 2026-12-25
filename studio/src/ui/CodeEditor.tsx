import React, { Suspense } from "react";
import { Skeleton } from "./Feedback";
import type { CodeEditorProps } from "./CodeEditorImpl";

export type { CodeEditorProps } from "./CodeEditorImpl";

const Impl = React.lazy(() => import("./CodeEditorImpl").then((m) => ({ default: m.CodeEditor })));

/** CodeMirror editor themed with yaaf tokens; the editor bundle loads on first use. */
export const CodeEditor: React.FC<CodeEditorProps> = (props) => (
  <Suspense fallback={<Skeleton style={{ minHeight: props.minHeight ?? "120px" }} className="w-full" />}>
    <Impl {...props} />
  </Suspense>
);
