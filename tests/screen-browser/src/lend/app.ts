import { browserLang, type Lang } from "../lang.js";
import { dropSession, forgetStoredSession, getState, isAuthFailure, openSession, post } from "./api.js";
import { COPY, type Access, type Failure, type LendCopy } from "./copy.js";
import {
  DEFAULT_CALLER_LABEL,
  ERROR_CAUSES,
  VALID_LINK_STATES,
  VALID_PATHS,
  accessFor,
  deviceName,
  deviceStatus,
  formatAttributionSummary,
  formatCountdown,
  formatLocalDateTime,
  formatLocalHHMM,
  formatPath,
  formatTimingSummary,
  groupOrderDevices,
  hasRestrictiveFilter,
  isVirtual,
  lacksScreen,
  needsScreen,
  safeEnum,
  safePosInt,
} from "./format.js";
import type { ApiError, BusyAction, DeviceView, StateSnapshot } from "./types.js";

const REFRESH_MS = 2500;
const LOW_SECONDS = 60;
const VIEWS = ["loading", "connecting", "auth-error", "pending", "granting", "active", "ended"] as const;
type View = (typeof VIEWS)[number];

let lang: Lang = browserLang();
let view: View = "loading";
let state: StateSnapshot | null = null;
let authLost = false;

let busy: BusyAction = "";
/** Outlives `busy === "grant"`: the owner may press Stop while the grant is on its way. */
let grantInFlight = false;
let refreshInFlight = false;
let failure: Failure | null = null;

let picked: { serial: string; token: string } | null = null;
let pickLost = false;
let everSawReady = false;
let keepAwakeTouched = false;
let drawnDevices = "";
let announced = "";

let refreshTimer: ReturnType<typeof setInterval> | null = null;
let countdownTimer: ReturnType<typeof setInterval> | null = null;
let poll: AbortController | null = null;

const copy = (): LendCopy => COPY[lang];

function byId<T extends HTMLElement = HTMLElement>(id: string): T {
  const el = document.getElementById(id);
  if (!el) throw new Error(`missing #${id}`);
  return el as T;
}

function setText(id: string, text: string): void {
  const el = byId(id);
  if (el.textContent !== text) el.textContent = text;
}

function make(tag: string, className: string, text = ""): HTMLElement {
  const el = document.createElement(tag);
  el.className = className;
  if (text) el.textContent = text;
  return el;
}

function clear(el: HTMLElement): void {
  while (el.firstChild) el.removeChild(el.firstChild);
}

/** A fact with nothing to say leaves the list. */
function setFact(id: string, label: string, value: string): void {
  setText(`dt-${id}`, label);
  setText(id, value);
  byId(`dt-${id}`).hidden = value === "";
  byId(id).hidden = value === "";
}

/** Four-character groups, so two people can read a fingerprint to each other. */
function setFingerprint(id: string, fp: string): void {
  const el = byId(id);
  if (el.getAttribute("aria-label") === fp) return;
  el.setAttribute("aria-label", fp);
  clear(el);
  for (const group of fp.match(/.{1,4}/g) ?? []) el.appendChild(make("span", "", group));
}

function show(next: View): void {
  if (view === next) return;
  view = next;
  for (const v of VIEWS) byId(`view-${v}`).hidden = v !== next;
  byId(`view-${next}`).focus({ preventScroll: true });
}

function stopTimer(timer: ReturnType<typeof setInterval> | null): null {
  if (timer !== null) clearInterval(timer);
  return null;
}

function pickedDevice(): DeviceView | null {
  if (!picked) return null;
  const { serial, token } = picked;
  return (
    state?.devices?.find((d) => d.ready && d.serial === serial && (d.selection_token ?? "") === token) ?? null
  );
}

/* ---- what the page says ---- */

function renderStatic(): void {
  const c = copy();
  document.documentElement.lang = c.htmlLang;
  byId("lang-switch").setAttribute("aria-label", c.language);
  byId("btn-lang-zh").setAttribute("aria-pressed", String(lang === "zh"));
  byId("btn-lang-en").setAttribute("aria-pressed", String(lang === "en"));
  setText("loading-heading", c.loading);
  setText("connecting-heading", c.connecting);
  setText("connecting-desc", c.connectingDetail);
  setText("auth-error-heading", c.authHeading);
  setText("auth-error-msg", c.authDetail);
  setText("auth-error-hint", c.authHint);
  setText("fp-lead", c.checkFingerprint);
  setText("rights-heading", c.rightsHeading);
  setText("picker-heading", c.pickerHeading);
  setText("screen-setup-label", c.setupHeading);
  setText("request-details-label", c.requestDetails);
  setText("keep-awake-title", c.keepAwake);
  setText("granting-desc", c.grantingDetail);
  setText("active-foot", c.activeFoot);
  setText("ended-details-label", c.details);
}

function setAllowed(id: string, text: string, allowed: boolean): void {
  byId(id).hidden = text === "";
  byId(id).setAttribute("data-allowed", String(allowed));
  setText(`${id}-text`, text);
}

/** The access the current pick would open, or the best this request could get. */
function pendingAccess(st: StateSnapshot): Access {
  const dev = pickedDevice();
  const pool = dev ? [dev] : (st.devices ?? []).filter((d) => d.ready);
  const ios = pool.length ? pool.every((d) => d.platform === "ios") : st.platform_filter === "ios";
  return accessFor(st.requested_rights, ios, pool.some((d) => !lacksScreen(d)));
}

function renderAccess(st: StateSnapshot): void {
  const c = copy();
  const rights = st.requested_rights ?? "";
  const a = pendingAccess(st);
  if (rights === "debug") {
    setAllowed("can-screen", c.canScreen[a.screen], a.screen !== "none");
    setAllowed("can-apps", c.canApps[a.apps], true);
    setAllowed("can-shell", c.canShell(a.shell), a.shell);
  } else if (rights === "interact" || rights === "view") {
    setAllowed("can-screen", c.canScreen[a.screen], a.screen !== "none");
    setAllowed("can-apps", c.cannotInstallOrRun, false);
    setAllowed("can-shell", "", false);
  } else {
    setAllowed("can-screen", "", false);
    setAllowed("can-apps", c.canReadInfo, true);
    setAllowed("can-shell", "", false);
  }
  setText("consent-text", c.consent[rights as keyof LendCopy["consent"]] ?? c.consent.info);

  const dev = pickedDevice();
  const virtual = dev && isVirtual(dev) ? (dev.kind as "emulator" | "simulator") : null;
  byId("virtual-notice").hidden = rights !== "debug" || !(st.devices ?? []).some(isVirtual);
  byId("virtual-notice").setAttribute("data-active", String(virtual !== null));
  setText("virtual-notice", c.virtualNotice[virtual ?? "unselected"]);
}

function setButton(id: string, text: string, disabled: boolean): void {
  setText(id, text);
  byId<HTMLButtonElement>(id).disabled = disabled;
}

/** Every button, checkbox and radio, from `busy`, `grantInFlight` and the pick. */
function renderControls(): void {
  const c = copy();
  const pending = view === "pending";
  const locked = busy !== "" || grantInFlight;
  const stopping = busy === "stop";

  byId("view-connecting").setAttribute("aria-busy", "true");
  byId("view-granting").setAttribute("aria-busy", "true");
  byId("view-pending").setAttribute("aria-busy", String(pending && locked));
  byId("view-active").setAttribute("aria-busy", String(view === "active" && stopping));

  setButton("btn-cancel-connecting", busy === "cancel" ? c.cancelling : c.cancel, busy !== "");
  setButton("btn-deny", busy === "deny" ? c.denying : c.deny, locked);
  setButton("btn-stop-granting", stopping ? c.stopping : c.stop, stopping);
  setButton("btn-stop", stopping ? c.stopping : c.stopNow, stopping);
  setButton("btn-stop-pending", stopping ? c.stopping : c.stop, stopping);
  // Stop takes Deny's place for as long as the grant is on its way.
  byId("btn-deny").hidden = pending && grantInFlight;
  byId("btn-stop-pending").hidden = !(pending && grantInFlight);

  byId<HTMLInputElement>("keep-awake").disabled = locked;
  const rows = byId("device-list").children;
  for (let i = 0; i < rows.length; i++) {
    const radio = rows[i]!.children[0] as HTMLInputElement;
    radio.disabled = locked || rows[i]!.getAttribute("data-ready") !== "true";
  }

  const dev = pickedDevice();
  const label = dev && state ? c.grant(deviceName(dev.display_name, dev.serial), pendingAccess(state)) : c.pickFirst;
  setButton("btn-grant", grantInFlight ? c.granting : label, locked || !dev);
}

function renderFailure(): void {
  const text = failure ? copy().failure(failure) : "";
  for (const id of ["connecting-error", "action-error", "granting-error", "active-error"]) {
    setText(id, text);
    byId(id).hidden = text === "";
  }
}

function setFailure(next: Failure | null): void {
  failure = next;
  renderFailure();
}

/* ---- the picker ---- */

function setupStep(c: LendCopy, d: DeviceView): HTMLElement {
  const name = deviceName(d.display_name, d.serial);
  const step = make("div", "setup-step");
  if (d.wda_eligibility === "device_locked" || d.wda_eligibility === "developer_mode_off") {
    const text = d.wda_eligibility === "device_locked" ? c.setupUnlock(name) : c.setupDeveloperMode(name);
    step.appendChild(make("p", "cap", text));
    return step;
  }
  const command =
    d.kind === "simulator"
      ? "device-slot lend setup --ios"
      : "device-slot lend setup --ios --apple-team-id <TEAM>";
  step.appendChild(make("p", "cap", c.setupRun(name)));
  const row = make("div", "cmd");
  row.appendChild(make("code", "", command));
  const button = make("button", "", c.copy) as HTMLButtonElement;
  button.type = "button";
  button.addEventListener("click", () => {
    void navigator.clipboard.writeText(command).then(() => {
      button.textContent = c.copied;
      setTimeout(() => (button.textContent = c.copy), 2000);
    });
  });
  row.appendChild(button);
  step.appendChild(row);
  return step;
}

function deviceRow(c: LendCopy, d: DeviceView, screenNeeded: boolean, showSerial: boolean): HTMLElement {
  const token = d.selection_token ?? "";
  const row = make("label", "device-option");
  row.setAttribute("data-ready", String(d.ready));
  row.setAttribute("title", d.serial);

  const radio = document.createElement("input");
  radio.type = "radio";
  radio.name = "serial";
  radio.value = d.serial;
  radio.checked = d.ready && picked?.serial === d.serial && picked.token === token;
  radio.setAttribute("data-token", token);
  radio.addEventListener("change", () => {
    if (busy !== "" || grantInFlight) return;
    picked = { serial: d.serial, token };
    pickLost = false;
    if (state) renderPick(state);
  });
  row.appendChild(radio);

  const name = deviceName(d.display_name, d.serial);
  row.appendChild(make("span", "device-name", showSerial && name !== d.serial ? `${name} (${d.serial})` : name));

  const about = [
    d.os_version || (d.platform === "ios" ? "iOS" : "Android"),
    isVirtual(d) ? c.kinds.virtual : c.kinds.physical,
    ...deviceStatus(d, screenNeeded).map((s) => c.deviceStatus[s]),
  ];
  row.appendChild(make("span", "device-meta", about.join(c.separator)));
  return row;
}

/** Drops a pick whose device changed, and picks the only device there is at first. */
function settlePick(devices: DeviceView[]): void {
  const ready = devices.filter((d) => d.ready);
  if (!pickedDevice()) {
    if (picked) {
      picked = null;
      pickLost = true;
    } else if (ready.length === 1 && !everSawReady) {
      picked = { serial: ready[0]!.serial, token: ready[0]!.selection_token ?? "" };
    }
  }
  everSawReady ||= ready.length > 0;
}

function renderDevices(st: StateSnapshot): void {
  const c = copy();
  const devices = groupOrderDevices(st.devices ?? []);
  settlePick(devices);

  const restrictive = hasRestrictiveFilter(st);
  const platform = st.platform_filter === "android" ? "Android" : st.platform_filter === "ios" ? "iOS" : "";
  setText("picker-filter", restrictive ? c.filter(platform, st.kind_filter ?? "", Boolean(st.require_screen)) : "");
  setText("discovery-error", st.discovery_error ? c.discoveryFailed(st.discovery_error) : "");
  byId("discovery-error").hidden = !st.discovery_error;
  setText("device-empty", restrictive ? c.noMatchingDevice : c.noDevice);
  byId("device-empty").hidden = devices.length > 0 || Boolean(st.discovery_error);

  const key = JSON.stringify([lang, devices, picked, needsScreen(st)]);
  if (key === drawnDevices) return;
  drawnDevices = key;

  const list = byId("device-list");
  const focused = document.activeElement;
  const held =
    focused && (focused as HTMLInputElement).name === "serial"
      ? { serial: (focused as HTMLInputElement).value, token: focused.getAttribute("data-token") }
      : null;
  clear(list);
  const names = devices.map((d) => deviceName(d.display_name, d.serial));
  devices.forEach((d, i) => {
    const row = deviceRow(c, d, needsScreen(st), names.indexOf(names[i]!) !== names.lastIndexOf(names[i]!));
    list.appendChild(row);
    // Focus follows the same device, never one that took its place.
    if (held && d.ready && held.serial === d.serial && held.token === (d.selection_token ?? "")) {
      (row.children[0] as HTMLElement).focus({ preventScroll: true });
    }
  });

  const steps = byId("screen-setup-steps");
  clear(steps);
  const setup = devices.filter((d) => lacksScreen(d) && !d.busy);
  for (const d of setup) steps.appendChild(setupStep(c, d));
  byId("screen-setup").hidden = setup.length === 0;
}

function renderPick(st: StateSnapshot): void {
  setText("picker-status", pickLost ? copy().pickerChanged : "");
  renderAccess(st);
  renderControls();
}

/* ---- one renderer per phase ---- */

function renderPending(st: StateSnapshot): void {
  const c = copy();
  const ttl = st.effective_ttl_sec ?? 0;
  const label = st.caller_label ?? "";
  const claimed = label === DEFAULT_CALLER_LABEL ? "" : label;
  const now = st.now_unix || Math.floor(Date.now() / 1000);
  const asked = st.requested_ttl_sec ?? 0;
  setText("pending-heading", c.ask({ claimed, rights: st.requested_rights ?? "", seconds: ttl }));
  setText("pending-lead", c.until(formatLocalHHMM(now + ttl), asked > ttl ? asked : 0));
  setFingerprint("meta-fp", st.caller_fingerprint ?? "");
  setText("dt-broker", c.broker);
  setText("meta-broker", st.broker ?? "");
  setText("dt-advisory", c.advisory);
  setText("meta-advisory", st.advisory_command || c.none);
  if (!keepAwakeTouched) byId<HTMLInputElement>("keep-awake").checked = Boolean(st.keep_awake_default);
  renderDevices(st);
  renderPick(st);
  refreshTimer ??= setInterval(refreshDevices, REFRESH_MS);
}

function renderGranting(st: StateSnapshot): void {
  const dev = pickedDevice();
  const name = st.active?.serial
    ? deviceName(st.active.model, st.active.serial)
    : deviceName(dev?.display_name, dev?.serial);
  setText("granting-heading", copy().grantingHeading(name));
}

function renderCountdown(): void {
  const expires = state?.active?.expires_unix;
  if (typeof expires !== "number") return;
  const left = Math.max(0, expires - Math.floor(Date.now() / 1000));
  const ttl = state?.active?.ttl_sec || state?.effective_ttl_sec || 0;
  setText("active-countdown", formatCountdown(left));
  byId("active-countdown").setAttribute("data-low", String(left <= LOW_SECONDS));
  byId("countdown-fill").style.transform = `scaleX(${ttl > 0 ? Math.min(1, left / ttl).toFixed(4) : 0})`;
}

function renderActive(st: StateSnapshot): void {
  const c = copy();
  const act = st.active ?? {};
  const rights = act.rights || st.requested_rights;
  const ios = act.platform === "ios";
  const wantsScreen = rights === "debug" || rights === "interact" || rights === "view";
  const wda = act.wda_status ?? "";

  setText("active-heading", c.activeHeading(deviceName(act.model, act.serial)));
  setText("active-access", c.activeAccess(accessFor(rights, ios, wda === "ready"), ios && wantsScreen && wda !== "ready"));
  byId("view-active").setAttribute("data-reserve", String(ios && wantsScreen));
  setText("active-until", c.reclaimedAt(formatLocalHHMM(act.expires_unix ?? 0)));

  const link = act.link ?? {};
  const linkState = safeEnum(link.state, VALID_LINK_STATES) || "live";
  const linkText = (rtt: number): string =>
    linkState === "reconnecting" ? c.linkReconnecting : linkState === "ended" ? c.linkEnded : c.linkLive(rtt);
  byId("active-link-pill").setAttribute("data-link-state", linkState);
  setText("active-link-pill", linkText(safePosInt(link.rtt_ms)));

  const livePath = safeEnum(link.path, VALID_PATHS);
  const path = livePath || act.path;
  const attr = path === act.path ? act.owner_attribution : null;
  setFact("active-path", c.path, formatPath(c.paths, path, path === act.path ? act.fallback_reason : "", attr));
  setFact("active-link", c.linkHistory, c.linkCounts(safePosInt(link.reconnects), safePosInt(link.switches)));
  const screen = wda === "ready" ? c.screenReady : wda ? c.screenFailed(wda) : c.screenStarting;
  setFact("active-screen", c.screen, ios && wantsScreen ? screen : "");
  byId("active-screen").setAttribute("data-wda-state", wda === "ready" ? "ready" : wda ? "degraded" : "none");

  const awake = st.keep_awake_active ? "active" : (st.keep_awake_status ?? "off");
  const awakeLost = awake === "ended" || awake === "unavailable";
  setText("dt-active-awake", c.awake);
  setText("active-keep-awake", c.awakeStatus[awake] ?? c.awakeStatus["off"]!);
  setText("active-awake-warn", awakeLost ? c.awakeWarn : "");
  byId("active-awake-warn").hidden = !awakeLost;

  setText("dt-active-fp", c.borrowerFingerprint);
  setFingerprint("active-fp", st.caller_fingerprint ?? "");
  setText("dt-active-lease", c.lease);
  setText("active-lease", c.leaseValue(act.lease_id ?? "", act.fence ?? 0));

  // Spoken once per change of meaning, never per round-trip sample.
  const key = [lang, linkState, livePath, wda, awake].join("|");
  if (key !== announced) {
    announced = key;
    const said = [linkText(0), ios && wantsScreen ? `${c.screen} ${screen}` : "", awakeLost ? c.awakeWarn : ""];
    setText("active-status-announce", said.filter(Boolean).join(c.separator));
  }

  renderCountdown();
  countdownTimer ??= setInterval(renderCountdown, 1000);
}

function renderEnded(st: StateSnapshot): void {
  const c = copy();
  const act = st.active?.serial ? st.active : null;
  const cause = st.terminal_cause ?? "";
  const known = Object.hasOwn(c.ended, cause);
  const words = known ? c.ended[cause]! : c.ended["fallback"]!;
  const lent = act?.started_at && st.ended_at ? (Date.parse(st.ended_at) - Date.parse(act.started_at)) / 1000 : 0;
  setText("ended-heading", words.heading(act ? deviceName(act.model, act.serial) : ""));
  setText("ended-summary", (lent >= 1 ? c.lentFor(c.span(lent)) : "") + words.summary);

  const rep = st.close_report ?? null;
  const mine = st.owner_attribution || rep?.attribution || null;
  const theirs = st.caller_attribution || rep?.peer_attribution || null;
  const failed = Boolean(ERROR_CAUSES[cause]) || !known;
  setFact("ended-at", c.endedAt, formatLocalDateTime(st.ended_at ?? ""));
  setFact("ended-path", c.path, formatPath(c.paths, rep?.path || act?.path, rep?.fallback_reason, mine));
  setFact("ended-cause", c.endedCause, cause);
  setFact("ended-detail", c.endedDetail, failed ? (st.terminal_detail ?? "") : "");
  setFact("ended-timing", c.endedTiming, formatTimingSummary(rep, mine));
  setFact("ended-owner-attr", c.endedOwnerAttr, formatAttributionSummary(mine));
  setFact("ended-caller-attr", c.endedCallerAttr, formatAttributionSummary(theirs));
  // These two say no more than "it failed": the reason is only in the details.
  if (view !== "ended" && (cause === "failed" || !known)) {
    byId<HTMLDetailsElement>("ended-details").open = true;
  }
}

function render(): void {
  renderStatic();
  renderFailure();
  if (state && !authLost) {
    if (state.phase === "pending") renderPending(state);
    if (state.phase === "granting") renderGranting(state);
    if (state.phase === "active") renderActive(state);
    if (state.phase === "ended") renderEnded(state);
  }
  renderControls();
}

/* ---- state ---- */

/**
 * Takes a snapshot unless it is older than the one on screen. Only the answer
 * to an action may bring back a page whose session was lost, and only to show
 * that the loan ended.
 */
function accept(st: StateSnapshot, answersAction = false): void {
  if (authLost && !(answersAction && st.phase === "ended")) return;
  if (state && st.version < state.version) {
    renderControls();
    return;
  }
  authLost = false;
  const moved = state?.phase !== st.phase;
  state = st;
  if (moved) {
    // Stop carries over from granting to active; nothing else outlives its phase.
    if (busy !== "stop" || st.phase === "ended") busy = "";
    failure = null;
    if (st.phase !== "pending") refreshTimer = stopTimer(refreshTimer);
    if (st.phase !== "active") countdownTimer = stopTimer(countdownTimer);
  }
  if (st.phase === "ended") {
    poll?.abort();
    forgetStoredSession();
  }
  render();
  show(st.phase);
  renderControls();
}

function loseSession(): void {
  if (state?.phase === "ended") return;
  authLost = true;
  busy = "";
  grantInFlight = false;
  dropSession();
  refreshTimer = stopTimer(refreshTimer);
  countdownTimer = stopTimer(countdownTimer);
  poll?.abort();
  render();
  show("auth-error");
}

/** Reads the state once more after an action whose fate is unknown. */
function reconcile(): void {
  getState()
    .then((st) => {
      if (busy === "" && !grantInFlight) accept(st);
    })
    .catch(() => {});
}

function settleError(err: ApiError): void {
  if (err.state?.phase === "ended") {
    accept(err.state, true);
    return;
  }
  if (authLost) return;
  if (isAuthFailure(err)) {
    loseSession();
    return;
  }
  if (err.state) accept(err.state, true);
  setFailure({ raw: err.message });
  renderControls();
  if (!err.state && !grantInFlight) reconcile();
}

function act(action: BusyAction, path: string): void {
  busy = action;
  setFailure(null);
  renderControls();
  post<StateSnapshot>(path)
    .then((st) => {
      if (busy === action) busy = "";
      accept(st, true);
    })
    .catch((err: ApiError) => {
      // A failed Stop hands the lock back to the grant that is still on its way.
      if (busy === action) busy = grantInFlight ? "grant" : "";
      settleError(err);
    });
}

function grant(): void {
  const dev = pickedDevice();
  if (authLost || busy !== "" || grantInFlight || state?.phase !== "pending" || !dev) return;
  busy = "grant";
  grantInFlight = true;
  setFailure(null);
  renderControls();
  // Once Stop is pressed or the loan is over, the grant's answer no longer counts.
  const overtaken = (): boolean => busy === "stop" || state?.phase === "ended";
  const settled = (): void => {
    grantInFlight = false;
    if (busy === "grant") busy = "";
  };
  post<StateSnapshot>("/api/grant", {
    serial: dev.serial,
    selection_token: dev.selection_token,
    rights: state.requested_rights,
    ttl_sec: state.effective_ttl_sec,
    keep_awake: byId<HTMLInputElement>("keep-awake").checked,
  })
    .then((st) => {
      settled();
      if (!overtaken()) accept(st, true);
    })
    .catch((err: ApiError) => {
      settled();
      if (!overtaken()) settleError(err);
    });
}

function stop(): void {
  const stoppable = state?.phase === "active" || state?.phase === "granting" || grantInFlight;
  if (!authLost && busy !== "stop" && stoppable) act("stop", "/api/stop");
}

/**
 * Looks for devices again in the background. It locks nothing: a grant names
 * the device generation it was shown, and the worker checks it.
 */
function refreshDevices(): void {
  if (authLost || refreshInFlight || busy !== "" || grantInFlight || state?.phase !== "pending") return;
  refreshInFlight = true;
  post<StateSnapshot>("/api/refresh")
    .then((st) => {
      refreshInFlight = false;
      accept(st);
    })
    .catch((err: ApiError) => {
      refreshInFlight = false;
      if (err.state) accept(err.state);
      else if (isAuthFailure(err) && !authLost) loseSession();
      // Anything else shows up in the state poll, which retries by itself.
    });
}

function startPolling(): void {
  const ctrl = new AbortController();
  poll = ctrl;
  let retryMs = 500;
  const over = (): boolean => ctrl.signal.aborted || authLost || state?.phase === "ended";
  const tick = (): void => {
    if (over()) return;
    getState(state?.version ?? 0, ctrl.signal)
      .then((st) => {
        if (over()) return;
        retryMs = 500;
        if (failure === "retry") setFailure(null);
        accept(st);
        tick();
      })
      .catch((err: ApiError) => {
        if (over()) return;
        if (isAuthFailure(err)) {
          loseSession();
          return;
        }
        if (!failure) setFailure("retry");
        setTimeout(tick, retryMs);
        retryMs = Math.min(retryMs * 2, 5000);
      });
  };
  tick();
}

function setLanguage(next: Lang): void {
  lang = next;
  render();
}

function wire(): void {
  byId("btn-lang-zh").addEventListener("click", () => setLanguage("zh"));
  byId("btn-lang-en").addEventListener("click", () => setLanguage("en"));
  byId("keep-awake").addEventListener("change", () => (keepAwakeTouched = true));
  byId("btn-cancel-connecting").addEventListener("click", () => {
    if (!authLost && busy === "" && state?.phase === "connecting") act("cancel", "/api/cancel");
  });
  byId("btn-deny").addEventListener("click", () => {
    if (!authLost && busy === "" && !grantInFlight && state?.phase === "pending") act("deny", "/api/deny");
  });
  byId("btn-grant").addEventListener("click", grant);
  for (const id of ["btn-stop", "btn-stop-granting", "btn-stop-pending"]) byId(id).addEventListener("click", stop);
}

function boot(): void {
  wire();
  render();
  openSession()
    .then((open) => {
      if (!open) {
        loseSession();
        return;
      }
      return getState().then((st) => {
        accept(st);
        if (state?.phase !== "ended") startPolling();
      });
    })
    .catch(loseSession);
}

if (document.readyState === "loading") document.addEventListener("DOMContentLoaded", boot);
else boot();
