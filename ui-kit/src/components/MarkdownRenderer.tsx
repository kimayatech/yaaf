import React, { useState } from "react";

interface MarkdownRendererProps {
  text: string;
}

/**
 * Lightweight, XSS-safe Markdown renderer (zero external deps for clean customer embedding).
 * Supports fenced code blocks (with copy button), inline code, bold, italic, lists, and paragraphs.
 */
export const MarkdownRenderer: React.FC<MarkdownRendererProps> = ({ text }) => {
  const blocks = splitFencedBlocks(text);

  return (
    <div className="yaaf-assistant-body">
      {blocks.map((block, idx) =>
        block.type === "code" ? (
          <CodeBlock key={idx} lang={block.lang} code={block.content} />
        ) : (
          <ProseBlock key={idx} text={block.content} />
        ),
      )}
    </div>
  );
};

interface Block {
  type: "prose" | "code";
  lang?: string;
  content: string;
}

function splitFencedBlocks(input: string): Block[] {
  const out: Block[] = [];
  const fenceRe = /```([a-zA-Z0-9_-]*)\n([\s\S]*?)```/g;
  let lastIdx = 0;
  let match: RegExpExecArray | null;
  while ((match = fenceRe.exec(input)) !== null) {
    if (match.index > lastIdx) {
      out.push({ type: "prose", content: input.slice(lastIdx, match.index) });
    }
    out.push({ type: "code", lang: match[1] || "text", content: match[2].replace(/\n$/, "") });
    lastIdx = fenceRe.lastIndex;
  }
  if (lastIdx < input.length) {
    out.push({ type: "prose", content: input.slice(lastIdx) });
  }
  return out;
}

const CodeBlock: React.FC<{ lang?: string; code: string }> = ({ lang, code }) => {
  const [copied, setCopied] = useState(false);
  const handleCopy = async () => {
    try {
      await navigator.clipboard.writeText(code);
      setCopied(true);
      setTimeout(() => setCopied(false), 1500);
    } catch {
      // ignore clipboard unavailability
    }
  };
  return (
    <div className="yaaf-md-pre">
      <div className="yaaf-md-pre-head">
        <span>{lang || "code"}</span>
        <button type="button" className="yaaf-md-copy" onClick={() => void handleCopy()}>
          {copied ? "Copied" : "Copy"}
        </button>
      </div>
      <code>{code}</code>
    </div>
  );
};

const ProseBlock: React.FC<{ text: string }> = ({ text }) => {
  const paragraphs = text.trim().split(/\n{2,}/);
  return (
    <>
      {paragraphs.map((para, pIdx) => {
        const lines = para.split("\n");
        const isUnordered = lines.every((l) => /^\s*[-*]\s+/.test(l));
        if (isUnordered) {
          return (
            <ul key={pIdx}>
              {lines.map((l, i) => (
                <li key={i}>{renderInline(l.replace(/^\s*[-*]\s+/, ""))}</li>
              ))}
            </ul>
          );
        }
        return (
          <p key={pIdx}>
            {lines.map((l, i) => (
              <React.Fragment key={i}>
                {i > 0 && <br />}
                {renderInline(l)}
              </React.Fragment>
            ))}
          </p>
        );
      })}
    </>
  );
};

function renderInline(line: string): React.ReactNode[] {
  const tokens: React.ReactNode[] = [];
  const re = /(`[^`]+`|\*\*[^*]+\*\*)/g;
  let last = 0;
  let m: RegExpExecArray | null;
  let k = 0;
  while ((m = re.exec(line)) !== null) {
    if (m.index > last) tokens.push(line.slice(last, m.index));
    const tok = m[0];
    if (tok.startsWith("`")) {
      tokens.push(<code key={k++}>{tok.slice(1, -1)}</code>);
    } else if (tok.startsWith("**")) {
      tokens.push(<strong key={k++}>{tok.slice(2, -2)}</strong>);
    }
    last = re.lastIndex;
  }
  if (last < line.length) tokens.push(line.slice(last));
  return tokens;
}
