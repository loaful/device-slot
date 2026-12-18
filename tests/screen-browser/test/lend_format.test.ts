import assert from "node:assert/strict";
import test from "node:test";
import { COPY } from "../src/lend/copy.js";
import { activeCapabilityChips } from "../src/lend/format.js";
import type { ActiveView, StateSnapshot, WDAStatus } from "../src/lend/types.js";

function makeIOSState(wdaStatus?: WDAStatus): { act: ActiveView; st: StateSnapshot } {
  const act: ActiveView = {
    lease_id: "sl-test-1",
    platform: "ios",
    device_kind: "simulator",
    serial: "589C0CBE-9DBE-4537-8961-C899FAAAF66C",
    wda_status: wdaStatus,
  };
  const st: StateSnapshot = {
    version: 1,
    now_unix: 1700000000,
    phase: "active",
    active: act,
  };
  return { act, st };
}

test("activeCapabilityChips gates iOS screen/touch/view chips on WDA ready across all screen rights (S1-3)", () => {
  const c = COPY.en;

  // Pending (empty) or failed WDA must not advertise Live screen or Touch/View only.
  const nonReady: Array<WDAStatus | undefined> = [
    undefined,
    "",
    "runner_failed",
    "not_loopback",
    "udid_mismatch",
    "port_in_use",
  ];
  for (const wda of nonReady) {
    const { act, st } = makeIOSState(wda);
    assert.deepEqual(activeCapabilityChips(c, "debug", act, st), [c.capIOSCLI], `debug wda=${String(wda)}`);
    assert.deepEqual(activeCapabilityChips(c, "interact", act, st), [], `interact wda=${String(wda)}`);
    assert.deepEqual(activeCapabilityChips(c, "view", act, st), [], `view wda=${String(wda)}`);
    assert.deepEqual(activeCapabilityChips(c, "info", act, st), [c.capInfoOnly], `info wda=${String(wda)}`);
  }

  // Once WDA is ready, iOS screen rights expose their active screen/input chips.
  const ready = makeIOSState("ready");
  assert.deepEqual(activeCapabilityChips(c, "debug", ready.act, ready.st), [
    c.capIOSCLI,
    c.capLiveScreen,
    c.capTouch,
  ]);
  assert.deepEqual(activeCapabilityChips(c, "interact", ready.act, ready.st), [c.capLiveScreen, c.capTouch]);
  assert.deepEqual(activeCapabilityChips(c, "view", ready.act, ready.st), [c.capLiveScreen, c.capViewOnly]);
  assert.deepEqual(activeCapabilityChips(c, "info", ready.act, ready.st), [c.capInfoOnly]);

  // Android screen rights are independent of WDA status.
  const androidAct: ActiveView = { platform: "android", device_kind: "physical", serial: "R3CT100001" };
  const androidSt: StateSnapshot = {
    version: 1,
    now_unix: 1700000000,
    phase: "active",
    active: androidAct,
  };
  assert.deepEqual(activeCapabilityChips(c, "debug", androidAct, androidSt), [
    c.capADB,
    c.capLiveScreen,
    c.capTouch,
  ]);
  assert.deepEqual(activeCapabilityChips(c, "interact", androidAct, androidSt), [c.capLiveScreen, c.capTouch]);
  assert.deepEqual(activeCapabilityChips(c, "view", androidAct, androidSt), [c.capLiveScreen, c.capViewOnly]);
});
