import { cloudflareTest } from "@cloudflare/vitest-plugin";
import { defineConfig } from "vitest/config";

export default defineConfig({
  plugins: [cloudflareTest({
      wrangler: { configPath: "./wrangler.toml" },
      // Small caps so the 429 and guardrail paths are reachable in tests.
      miniflare: {
        bindings: {
          MAX_ACTIVE_CHANNELS: "4",
          MAX_PENDING_RENDEZVOUS: "2",
          RENDEZVOUS_TIMEOUT_SEC: "1",
          DATA_MAX_FRAMES: "64",
          DATA_MAX_BYTES: "1048576",
          LEND_MAX_PENDING: "2",
          LEND_MAX_ACTIVE: "4",
          LEND_MAX_FRAMES: "16",
          LEND_MAX_BYTES: "32768",
          LEND_PAIRED_GRACE_SEC: "3",
          LEND_RATE_PER_MIN: "40",
        },
      },
    })],
  test: {
    include: ["test/**/*.test.ts"],
  },
});
