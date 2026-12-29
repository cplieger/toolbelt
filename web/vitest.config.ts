import { defineConfig } from "vitest/config";

// The real engine: CI builds internal/testserver, package.json's sseFixture, and names it in SSE_FIXTURE.
if ((process.env["SSE_FIXTURE"] ?? "") === "") {
  throw new Error("SSE_FIXTURE is unset: build internal/testserver and set it to the program");
}

export default defineConfig({
  test: {
    environment: "node",
    include: ["src/**/*.node.test.ts"],
    globalSetup: ["./src/engine-setup.ts"],
    // One engine serves all of them.
    fileParallelism: false,
    isolate: true,
    passWithNoTests: false,
    allowOnly: false,
    expect: { requireAssertions: true },
    bail: process.env["CI"] ? 1 : 0,
    testTimeout: 30_000,
    printConsoleTrace: true,
    // ui is TypeScript, which Node does not read from node_modules.
    server: { deps: { inline: [/@cplieger\//] } },
  },
});
