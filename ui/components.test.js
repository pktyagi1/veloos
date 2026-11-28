// Frontend unit tests, run with Node's built-in test runner: npm test
// They cover pure helpers and the ApiClient (with a fake fetch), so no browser
// or running server is needed.
import test from "node:test";
import assert from "node:assert/strict";
import { formatBytes, formatUptime } from "./components.js";
import { ApiClient, ApiError } from "./api.js";
import { formatDuration } from "./tasks.js";

// Formatting helpers produce the expected text and reject invalid input.
test("memory units and uptime remain explicit", () => {
  assert.equal(formatBytes(0), "0 B");
  assert.equal(formatBytes(1024), "1.0 KiB");
  assert.equal(formatBytes(128 * 1024 * 1024), "128.0 MiB");
  assert.equal(formatUptime(90061), "1d 1h 1m");
  assert.throws(() => formatBytes(-1));
  assert.throws(() => formatUptime(Number.NaN));
});

// ApiClient adds the CSRF token to writes, and turns server errors into ApiError
// (so a failing runtime is never shown as an empty, successful result).
test("mutating requests attach CSRF, and runtime failures are not empty success", async (t) => {
  const originalFetch = globalThis.fetch;
  t.after(() => { globalThis.fetch = originalFetch; });
  const client = new ApiClient();
  client.csrfToken = "test-csrf";
  globalThis.fetch = async (_path, options) => {
    assert.equal(options.headers["X-CSRF-Token"], "test-csrf");
    assert.equal(options.credentials, "same-origin");
    return new Response(null, { status: 204 });
  };
  assert.equal(await client.request("/api/v1/containers/demo/start", { method: "POST" }), undefined);
  globalThis.fetch = async () => new Response(JSON.stringify({ error: { message: "containerd unavailable" } }), {
    status: 503,
    headers: { "Content-Type": "application/json" },
  });
  await assert.rejects(client.request("/api/v1/runtime"), (error) => error instanceof ApiError && error.status === 503 && error.message === "containerd unavailable");
});

test("task durations are short and readable", () => {
  assert.equal(formatDuration(-5), "0 ms");
  assert.equal(formatDuration(850), "850 ms");
  assert.equal(formatDuration(4210), "4.2 s");
  assert.equal(formatDuration(125000), "2 min 5 s");
});
