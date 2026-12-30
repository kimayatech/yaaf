import { expect, type APIRequestContext } from "@playwright/test";
import { execFile, spawn, type ChildProcess } from "node:child_process";
import * as fs from "node:fs";
import * as http from "node:http";
import type { AddressInfo } from "node:net";
import * as path from "node:path";
import { promisify } from "node:util";

const starterDir = path.resolve(import.meta.dirname, "../../../examples/starter");

async function freePort(): Promise<number> {
  const probe = http.createServer().listen(0, "127.0.0.1");
  await new Promise((r) => probe.once("listening", r));
  const port = (probe.address() as AddressInfo).port;
  await new Promise((r) => probe.close(r));
  return port;
}

/**
 * A copy of the starter, so that the setup script's .env never lands in the repository's
 * folder. It stays inside the repository, where Node finds the SDK.
 */
export function copyStarter(): string {
  const dir = fs.mkdtempSync(path.join(import.meta.dirname, "../.starter-"));
  fs.cpSync(starterDir, dir, { recursive: true, filter: (src) => !src.endsWith(".env") });
  return dir;
}

export interface Starter {
  url: string;
  agentId: string;
  secret: string;
  /** Stops the app and removes what its setup made. */
  stop(): Promise<void>;
}

/** Runs the starter as its README says, `npm run setup` then `npm start`, against the test server. */
export async function startStarter(baseURL: string, request: APIRequestContext, model: Record<string, string>): Promise<Starter> {
  const dir = copyStarter();
  const port = await freePort();
  const env = { ...process.env, YAAF_URL: baseURL, PORT: String(port), ...model };
  let proc: ChildProcess | undefined;
  let agentId = "";
  const stop = async () => {
    proc?.kill();
    fs.rmSync(dir, { recursive: true, force: true });
    if (agentId) await request.delete(`/v1/agents/${agentId}`);
    const { servers } = (await (await request.get("/v1/mcp-servers")).json()) as { servers: { id: string; name: string }[] };
    for (const s of servers.filter((x) => x.name === "orders")) await request.delete(`/v1/mcp-servers/${s.id}`);
    await request.delete("/v1/secrets/orders-tools");
  };
  try {
    // Twice: the second run updates what the first made.
    for (let i = 0; i < 2; i++) {
      const { stdout } = await promisify(execFile)(process.execPath, ["setup.mjs"], { cwd: dir, env });
      expect(stdout).toContain("Start the app with `npm start`");
    }
    const written = Object.fromEntries(
      fs
        .readFileSync(path.join(dir, ".env"), "utf8")
        .trim()
        .split("\n")
        .map((l) => l.split("=")),
    );
    agentId = written.YAAF_AGENT_ID;
    proc = spawn(process.execPath, ["server.mjs"], { cwd: dir, env, stdio: ["ignore", "pipe", "inherit"] });
    await new Promise<void>((resolve, reject) => {
      proc!.stdout!.on("data", (d: Buffer) => d.toString().includes("listening") && resolve());
      proc!.on("exit", (code) => reject(new Error(`the starter's server exited with ${code}`)));
    });
    return { url: `http://127.0.0.1:${port}`, agentId, secret: written.ORDERS_TOOLS_SECRET, stop };
  } catch (err) {
    await stop();
    throw err;
  }
}
