import { build } from "esbuild";
import { dirname } from "node:path";
import { fileURLToPath } from "node:url";
import { expect, test } from "@playwright/test";

// An app may send from an effect in the same commit that gives the hook a thread, before
// the hook's own effects have run. The message must go to that thread, and only once.
const APP = `
import { useEffect, useState } from "react";
import { createRoot } from "react-dom/client";
import { useYaafChat } from "@yaaf-ai/react";

function Child({ thread, sendMessage }) {
  useEffect(() => { if (thread) void sendMessage("for " + thread); }, [thread]);
  return null;
}
function App() {
  const [thread, setThread] = useState(null);
  const { sendMessage, errorBanner, connectionState } = useYaafChat("http://yaaf.test", thread);
  window.sendMessage = sendMessage;
  window.setThread = setThread;
  return <><Child thread={thread} sendMessage={sendMessage} /><p id="state">{thread} {connectionState} {errorBanner}</p></>;
}
createRoot(document.getElementById("root")).render(<App />);
`;

test("useYaafChat sends to the thread it was called for", async ({ page }) => {
  const { outputFiles } = await build({
    stdin: { contents: APP, loader: "jsx", resolveDir: dirname(fileURLToPath(import.meta.url)) },
    bundle: true,
    write: false,
    format: "iife",
    jsx: "automatic",
  });
  const sent: string[] = [];
  await page.route("http://yaaf.test/**", async (route) => {
    const req = route.request();
    const path = new URL(req.url()).pathname;
    if (path === "/") return route.fulfill({ contentType: "text/html", body: '<div id="root"></div>' });
    if (path.endsWith("/stream")) return route.fulfill({ contentType: "text/event-stream", body: ": ping\n\n" });
    if (path.endsWith("/messages")) {
      sent.push(`${path.split("/")[3]}: ${req.postDataJSON().content}`);
      return route.fulfill({ status: 202, json: { runId: `run_${sent.length}` } });
    }
    return route.fulfill({ json: { artifacts: [] } });
  });
  await page.goto("http://yaaf.test/");
  await page.addScriptTag({ content: outputFiles[0].text });

  const w = (f: string) => page.evaluate(f);
  await w(`setThread("a")`);
  await expect.poll(() => sent).toEqual(["a: for a"]);
  await w(`window.toA = sendMessage; setThread("b")`);
  await expect.poll(() => sent).toEqual(["a: for a", "b: for b"]);
  // A callback the app kept from before still means the thread it came from.
  await w(`toA("later")`);
  await expect.poll(() => sent).toEqual(["a: for a", "b: for b", "a: later"]);
  await expect(page.locator("#state")).not.toContainText(/undefined|destroyed/);
});

const CHAT = `
import { createRoot } from "react-dom/client";
import { YaafChat } from "@yaaf-ai/react";
const root = createRoot(document.getElementById("root"));
window.show = (showRunDetails) => root.render(<YaafChat baseUrl="http://yaaf.test" threadId="t" showRunDetails={showRunDetails} />);
`;

test("a turn that only calls a tool leaves no empty reply card without run details", async ({ page }) => {
  const { outputFiles } = await build({
    stdin: { contents: CHAT, loader: "jsx", resolveDir: dirname(fileURLToPath(import.meta.url)) },
    bundle: true,
    write: false,
    format: "iife",
    jsx: "automatic",
  });
  const run = (types: { type: string; payload: object }[]) =>
    types.map((e, i) => ({ id: `e${i}`, seq: i + 1, runId: "r", threadId: "t", harness: "demo", model: "demo", timestamp: "2026-01-01T00:00:00Z", ...e }))
      .map((e) => `id: ${e.seq}\nevent: ${e.type}\ndata: ${JSON.stringify(e)}\n\n`).join("");
  const started = { type: "run.started", payload: { prompt: "Save it", harness: "demo", model: "demo" } };
  const completed = { type: "run.completed", payload: {} };
  let stream = run([
    started,
    { type: "message.delta", payload: { delta: "\n" } },
    { type: "tool.call.started", payload: { callId: "c1", toolName: "memory__store", args: {} } },
    { type: "tool.call.result", payload: { callId: "c1", toolName: "memory__store", output: "ok" } },
    completed,
  ]);
  await page.route("http://yaaf.test/**", async (route) => {
    const path = new URL(route.request().url()).pathname;
    if (path === "/") return route.fulfill({ contentType: "text/html", body: '<div id="root"></div>' });
    if (path.endsWith("/stream")) return route.fulfill({ contentType: "text/event-stream", body: stream });
    return route.fulfill({ json: { artifacts: [] } });
  });
  await page.goto("http://yaaf.test/");
  await page.addScriptTag({ content: outputFiles[0].text });

  await page.evaluate("show(true)");
  await expect(page.getByTestId("assistant-message")).toContainText("Completed");
  await page.evaluate("show(false)");
  await expect(page.getByTestId("assistant-message")).toHaveCount(0);
  await expect(page.getByTestId("tool-card")).toContainText("done");

  // A turn with nothing to show at all still says that it ended.
  stream = run([started, completed]);
  await page.reload();
  await page.addScriptTag({ content: outputFiles[0].text });
  await page.evaluate("show(false)");
  await expect(page.getByTestId("assistant-message")).toHaveText("No reply");

  // A file is a reply.
  stream = run([started, { type: "artifact.created", payload: { name: "report.pdf" } }, completed]);
  await page.reload();
  await page.addScriptTag({ content: outputFiles[0].text });
  await page.evaluate("show(false)");
  await expect(page.getByTestId("assistant-message")).toHaveText("report.pdf");
});
