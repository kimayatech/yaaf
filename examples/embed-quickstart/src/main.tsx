import React, { useEffect, useState } from "react";
import { createRoot } from "react-dom/client";
import { YaafChat } from "@yaaf-ai/react";
import "@yaaf-ai/react/styles.css";

interface Session {
  baseUrl: string;
  token: string;
  threadId: string;
}

function Assistant() {
  const [session, setSession] = useState<Session | null>(null);
  const [error, setError] = useState<string | null>(null);

  useEffect(() => {
    fetch("/api/assistant-session", { method: "POST" })
      .then(async (res) => {
        const data = await res.json();
        if (!res.ok) throw new Error(data.error ?? `HTTP ${res.status}`);
        setSession(data as Session);
      })
      .catch((err: Error) => setError(err.message));
  }, []);

  if (error) return <p style={{ color: "#b91c1c" }}>Could not start the assistant: {error}</p>;
  if (!session) return <p>Starting the assistant…</p>;

  return (
    <YaafChat
      baseUrl={session.baseUrl}
      token={session.token}
      threadId={session.threadId}
      theme="light"
      agentName="Acme assistant"
      tokens={{ "--yaaf-accent": "#4f46e5" }}
      suggestedPrompts={["What can you help me with?", "Summarize my last note"]}
    />
  );
}

function App() {
  return (
    <main style={{ fontFamily: "system-ui, sans-serif", maxWidth: 880, margin: "32px auto", padding: "0 16px" }}>
      <h1 style={{ fontSize: 20 }}>Acme Notes</h1>
      <p style={{ color: "#555" }}>Your product's page, with a yaaf agent embedded below.</p>
      <div style={{ height: 600 }}>
        <Assistant />
      </div>
    </main>
  );
}

createRoot(document.getElementById("root")!).render(<App />);
