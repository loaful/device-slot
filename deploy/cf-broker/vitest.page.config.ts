import { defineConfig } from "vitest/config";

// The /open page's script runs in a browser, not in workerd: these tests run
// it in a plain Node VM against the vectors shared with the Go provider.
export default defineConfig({
  test: {
    include: ["test-page/**/*.test.ts"],
    environment: "node",
  },
});
