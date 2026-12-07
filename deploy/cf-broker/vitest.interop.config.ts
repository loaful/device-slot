import { defineConfig } from "vitest/config";

// Interop runs on Node against a real `wrangler dev` and the real Go CLI.
export default defineConfig({
  test: {
    include: ["interop/**/*.test.ts"],
    testTimeout: 120_000,
    hookTimeout: 240_000,
    fileParallelism: false,
  },
});
