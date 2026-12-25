import React, { useEffect, useState } from "react";
import type { ArtifactInfo, YaafClient } from "../client.js";
import { MarkdownRenderer } from "./MarkdownRenderer.js";

function formatBytes(n: number): string {
  if (n < 1024) return `${n} B`;
  if (n < 1024 * 1024) return `${(n / 1024).toFixed(1)} KB`;
  return `${(n / (1024 * 1024)).toFixed(1)} MB`;
}

export interface ArtifactPanelProps {
  client: YaafClient;
  threadId: string;
  artifacts: ArtifactInfo[];
  selectedName: string | null;
  onSelect: (name: string) => void;
  onClose: () => void;
}

export const ArtifactPanel: React.FC<ArtifactPanelProps> = ({
  client,
  threadId,
  artifacts,
  selectedName,
  onSelect,
  onClose,
}) => {
  const active = artifacts.find((a) => a.name === selectedName) ?? artifacts[0] ?? null;
  const [content, setContent] = useState<string | null>(null);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [imageUrl, setImageUrl] = useState<string | null>(null);

  const isImage = active ? active.contentType.startsWith("image/") : false;
  const isMarkdown = active
    ? active.contentType.includes("markdown") || /\.md$/i.test(active.name)
    : false;

  // Images are fetched with the client's credentials into a blob URL: a bare
  // artifact URL in <img src> carries no API key or token.
  useEffect(() => {
    if (!active || !isImage) {
      setImageUrl(null);
      return;
    }
    let cancelled = false;
    let objectUrl: string | null = null;
    setError(null);
    client
      .fetchArtifactBlob(threadId, active.name)
      .then((blob) => {
        if (cancelled) return;
        objectUrl = URL.createObjectURL(blob);
        setImageUrl(objectUrl);
      })
      .catch((err) => {
        if (!cancelled) setError(err instanceof Error ? err.message : String(err));
      });
    return () => {
      cancelled = true;
      if (objectUrl) URL.revokeObjectURL(objectUrl);
    };
  }, [client, threadId, active?.name, active?.updatedAt, isImage]);

  const download = async () => {
    if (!active) return;
    try {
      const blob = await client.fetchArtifactBlob(threadId, active.name);
      const url = URL.createObjectURL(blob);
      const a = document.createElement("a");
      a.href = url;
      a.download = active.name.split("/").pop() || "download";
      document.body.appendChild(a);
      a.click();
      a.remove();
      setTimeout(() => URL.revokeObjectURL(url), 1000);
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err));
    }
  };

  useEffect(() => {
    if (!active || isImage) {
      setContent(null);
      setError(null);
      return;
    }
    let cancelled = false;
    setLoading(true);
    setError(null);
    client
      .fetchArtifactText(threadId, active.name)
      .then((txt) => {
        if (!cancelled) setContent(txt);
      })
      .catch((err) => {
        if (!cancelled) setError(err instanceof Error ? err.message : String(err));
      })
      .finally(() => {
        if (!cancelled) setLoading(false);
      });
    return () => {
      cancelled = true;
    };
  }, [client, threadId, active?.name, active?.updatedAt, isImage]);

  return (
    <aside className="yaaf-artifact-panel" data-testid="artifact-viewer-panel" aria-label="Thread artifacts">
      <div className="yaaf-artifact-head">
        <div>
          <div className="yaaf-artifact-title">Artifacts</div>
          <div className="yaaf-artifact-sub">
            {artifacts.length} {artifacts.length === 1 ? "file" : "files"} in thread workspace
          </div>
        </div>
        <button
          type="button"
          className="yaaf-btn-inline"
          data-testid="artifact-panel-close"
          onClick={onClose}
        >
          Close
        </button>
      </div>

      {artifacts.length === 0 ? (
        <div className="yaaf-artifact-empty">
          No files attached or generated in this thread yet. Attach a file below or ask the agent to create one.
        </div>
      ) : (
        <>
          <div className="yaaf-artifact-list">
            {artifacts.map((a) => (
              <button
                key={a.name}
                type="button"
                className="yaaf-artifact-item"
                data-active={active?.name === a.name ? "true" : "false"}
                data-testid={`artifact-item-${a.name}`}
                onClick={() => onSelect(a.name)}
              >
                <span className="yaaf-artifact-item-name">{a.name}</span>
                <span className="yaaf-artifact-item-size">{formatBytes(a.sizeBytes)}</span>
              </button>
            ))}
          </div>

          {active && (
            <div className="yaaf-artifact-preview" data-testid="artifact-preview">
              <div className="yaaf-artifact-preview-bar">
                <span className="yaaf-artifact-preview-name">{active.name}</span>
                <button
                  type="button"
                  className="yaaf-btn-inline"
                  data-testid="artifact-download"
                  onClick={() => void download()}
                >
                  Download
                </button>
              </div>
              <div className="yaaf-artifact-preview-body">
                {isImage ? (
                  error ? (
                    <div className="yaaf-args-error">{error}</div>
                  ) : imageUrl ? (
                    <img src={imageUrl} alt={active.name} className="yaaf-artifact-img" />
                  ) : (
                    <div className="yaaf-artifact-empty">Loading preview…</div>
                  )
                ) : loading ? (
                  <div className="yaaf-artifact-empty">Loading preview…</div>
                ) : error ? (
                  <div className="yaaf-args-error">{error}</div>
                ) : isMarkdown && content !== null ? (
                  <MarkdownRenderer text={content} />
                ) : (
                  <pre className="yaaf-code-inset">{content ?? ""}</pre>
                )}
              </div>
            </div>
          )}
        </>
      )}
    </aside>
  );
};
