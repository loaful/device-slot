import assert from "node:assert/strict";
import test from "node:test";
import { COPY } from "../src/lend/copy.js";
import {
  accessFor,
  deviceName,
  deviceStatus,
  formatCountdown,
  formatPath,
  groupOrderDevices,
} from "../src/lend/format.js";
import type { DeviceView } from "../src/lend/types.js";

test("accessFor never promises an iOS screen that is not ready, nor a shell on iOS (S1-3)", () => {
  assert.deepEqual(accessFor("debug", false, false), { screen: "use", apps: "android", shell: true });
  assert.deepEqual(accessFor("interact", false, false), { screen: "use", apps: "none", shell: false });
  assert.deepEqual(accessFor("view", false, false), { screen: "watch", apps: "none", shell: false });

  assert.deepEqual(accessFor("debug", true, false), { screen: "none", apps: "ios", shell: false });
  assert.deepEqual(accessFor("debug", true, true), { screen: "use", apps: "ios", shell: false });
  for (const rights of ["interact", "view", "info", "", "something-new", undefined]) {
    assert.deepEqual(accessFor(rights, true, false), { screen: "none", apps: "none", shell: false }, String(rights));
  }
  for (const rights of ["info", "", "something-new", undefined]) {
    assert.deepEqual(accessFor(rights, false, true), { screen: "none", apps: "none", shell: false }, String(rights));
  }
});

test("the lend button and the active page name every limit of the grant", () => {
  const ask = (rights: string, ios: boolean, screen: boolean) => accessFor(rights, ios, screen);
  assert.equal(COPY.zh.grant("Pixel", ask("debug", false, true)), "借出 Pixel");
  assert.equal(COPY.zh.grant("iPhone", ask("debug", true, false)), "借出 iPhone，不含画面");
  assert.equal(COPY.zh.grant("Pixel", ask("interact", false, true)), "借出 Pixel，仅操作屏幕");
  assert.equal(COPY.zh.grant("Pixel", ask("view", false, true)), "借出 Pixel，仅观看");
  assert.equal(COPY.zh.grant("Pixel", ask("info", false, true)), "借出 Pixel，仅设备信息");
  assert.equal(COPY.en.grant("iPhone", ask("debug", true, false)), "Lend iPhone, without screen");
  assert.equal(COPY.en.activeAccess(ask("debug", false, true), false), "They can use the screen, install apps, run commands");
  assert.equal(COPY.en.activeAccess(ask("debug", true, false), true), "They can install apps, see logs; no screen right now");
  assert.equal(COPY.en.activeAccess(ask("view", true, false), true), "The screen is not available right now");
  assert.equal(COPY.en.activeAccess(ask("info", false, false), false), "They can only see device details");
});

test("both languages explain every way a loan can end", () => {
  assert.deepEqual(Object.keys(COPY.zh.ended).sort(), Object.keys(COPY.en.ended).sort());
  for (const lang of ["zh", "en"] as const) {
    for (const [cause, words] of Object.entries(COPY[lang].ended)) {
      assert.ok(words.heading("").length > 0 && words.summary.length > 0, `${lang} ${cause}`);
      assert.doesNotMatch(words.heading("") + words.summary, /[_—]/, `${lang} ${cause} shows an internal code`);
    }
  }
});

test("a request says who claims to ask, for how long, and when the owner's limit cut it", () => {
  const ask = { claimed: "", rights: "debug", seconds: 900 };
  assert.equal(COPY.zh.ask(ask), "有人想借用你的设备 15 分钟");
  assert.equal(COPY.en.ask({ ...ask, claimed: "build-farm", seconds: 5400 }), "Someone claiming to be “build-farm” wants to borrow your device for 1 hour 30 minutes");
  assert.equal(COPY.zh.until("23:51", 0), "23:51 自动收回，不能续期");
  assert.match(COPY.zh.until("23:51", 3600), /对方想要 1 小时，已按你的上限缩短/);
});

test("deviceStatus says what stands in the way of each device", () => {
  const base: DeviceView = { serial: "S", state: "device", display_name: "D", platform: "android", kind: "physical", ready: true };
  const sim: DeviceView = { ...base, platform: "ios", kind: "simulator", state: "shutdown", requires_boot: true };
  assert.deepEqual(deviceStatus(base, true), []);
  assert.deepEqual(deviceStatus({ ...base, state: "unauthorized", ready: false }, false), ["unauthorized"]);
  assert.deepEqual(deviceStatus({ ...base, state: "offline", ready: false }, false), ["offline"]);
  assert.deepEqual(deviceStatus({ ...base, busy: true, busy_reason: "leased by peer", ready: false }, false), ["busy"]);
  assert.deepEqual(
    deviceStatus({ ...base, busy: true, busy_reason: "virtual_device_exclusive", ready: false }, false),
    ["virtualBusy"],
  );
  assert.deepEqual(deviceStatus({ ...sim, wda_eligibility: "eligible" }, true), ["boots"]);
  assert.deepEqual(deviceStatus({ ...sim, wda_eligibility: "not_built" }, false), ["noScreen", "boots"]);
  assert.deepEqual(deviceStatus({ ...sim, wda_eligibility: "not_built", ready: false }, true), ["screenRequired"]);
  assert.deepEqual(deviceStatus({ ...base, state: "recovery", ready: false }, false), ["unavailable"]);
});

test("formatters: countdown, device names, sanitized paths and picker order", () => {
  assert.equal(formatCountdown(702), "11:42");
  assert.equal(formatCountdown(7199.9), "1:59:59");
  assert.equal(formatCountdown(-3), "0:00");
  assert.equal(deviceName("Pixel_9_Pro", "X"), "Pixel 9 Pro");
  assert.equal(deviceName("", "emulator-5554"), "emulator-5554");
  const names = COPY.en.paths;
  assert.equal(formatPath(names, "relay", "stun_unreachable"), "Through the relay service (stun_unreachable)");
  assert.equal(formatPath(names, "relay", "10.0.0.7 refused"), "Through the relay service");
  assert.equal(formatPath(names, "constructor", "toString"), "");
  const d = (platform: "ios" | "android", kind: DeviceView["kind"], serial: string): DeviceView => ({
    platform, kind, serial, state: "device", display_name: serial, ready: true,
  });
  const order = groupOrderDevices([d("ios", "simulator", "a"), d("android", "emulator", "b"), d("ios", "physical", "c"), d("android", "physical", "d")]);
  assert.deepEqual(order.map((x) => x.serial), ["d", "b", "c", "a"]);
});
