import { cloudflareTest } from "@cloudflare/vitest-plugin";
import { defineConfig } from "vitest/config";
import roomTable from "../../internal/broker/testdata/room_cases.json" with { type: "json" };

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
          // The room cases' own limits; their max_active is MAX_ACTIVE_CHANNELS.
          ROOM_MAX_MESSAGES: String(roomTable.limits.max_messages),
          ROOM_MAX_BYTES: String(roomTable.limits.max_bytes),
          ROOM_MAX_LIFETIME_SEC: String(roomTable.limits.max_lifetime_sec),
        },
      },
    })],
  test: {
    include: ["test/**/*.test.ts"],
  },
});
