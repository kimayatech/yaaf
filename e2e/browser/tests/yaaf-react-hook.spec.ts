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
