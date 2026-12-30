import assert from "node:assert/strict";
import { test } from "node:test";
import { installed, isOlder, sdks } from "./harness-sdks.mjs";

test("isOlder compares numbers, not text", () => {
  assert.ok(isOlder("0.3.99", "0.3.100"));
  assert.ok(isOlder("0.25.0", "1.0.0"));
  assert.ok(isOlder("1.0.0-rc.1", "1.0.0"));
  assert.ok(!isOlder("1.0.0", "1.0.0"));
  assert.ok(!isOlder("1.0.0", "1.0.0-rc.1"));
  assert.ok(!isOlder("0.4.0", "0.3.100"));
});

test("the version of every SDK can be read from this repository", () => {
  for (const [id, sdk] of Object.entries(sdks)) assert.match(installed(sdk), /^\d+\.\d+\.\d+/, id);
});
