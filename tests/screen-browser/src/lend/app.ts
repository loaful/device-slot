import { COPY, type LendCopy } from "./copy.js";
import {
  DEFAULT_CALLER_LABEL,
  ERROR_CAUSES,
  activeCapabilityChips,
  deviceGroupKey,
  deviceGroupLabel,
  formatAttributionSummary,
  formatConsent,
  formatDuration,
  formatFilterChip,
  formatLinkSummary,
  formatLocalDateTime,
  formatLocalHHMM,
  formatLocalHHMMSS,
  formatPathSummary,
  formatRightsFull,
  formatRightsShort,
  formatTimingSummary,
  formatVirtualDebugNotice,
  groupOrderDevices,
  hasRestrictiveFilter,
  isIOSContext,
  type DeviceGroupKey,
} from "./format.js";
import type {
  ActiveView,
  ApiError,
  BusyAction,
  DeviceView,
  Lang,
  StateSnapshot,
} from "./types.js";

const SESSION_STORAGE_KEY = "device-slot-lend-session";
const SVG_NS = "http://www.w3.org/2000/svg";

interface RadioInput extends HTMLInputElement {
  _serial?: string;
  _selectionToken?: string;
}

type SavedFocus =
  | { kind: "id"; id: string }
  | { kind: "radio"; serial: string; selectionToken: string };

interface PickerStatusState {
  kind: "none" | "changed" | "checking" | "checked" | "refresh_failed";
  count: number;
  msg: string;
}

interface ActiveErrorState {
  kind: "none" | "poll_retry" | "raw";
  msg: string;
}

const PENDING_FOCUS_IDS: Record<string, boolean> = {
  "btn-refresh": true,
  "btn-cancel": true,
  "btn-deny": true,
  "btn-grant": true,
  "keep-awake": true,
};

let currentLang: Lang = "zh";
let sessionToken = "";
let authLost = false;
let currentState: StateSnapshot | null = null;
let renderedDevices: DeviceView[] = [];
let currentViewId = "view-loading";
let sawPending = false;
let sawGranting = false;
let sawActive = false;
let busyAction: BusyAction = "";
let grantInFlight = false;
let selectedSerial = "";
let selectedToken = "";
let everSawReady = false;
let keepAwakeTouched = false;
let lastDevicesKey = "";
let lastActiveSemanticKey = "";
let pendingRefreshTimer: ReturnType<typeof setInterval> | null = null;
let countdownTimer: ReturnType<typeof setInterval> | null = null;
let pollAbort: AbortController | null = null;
let focusedInitial = false;
let pickerStatusState: PickerStatusState = { kind: "none", count: 0, msg: "" };
let activeErrorState: ActiveErrorState = { kind: "none", msg: "" };
let actionErrorMsg = "";
let connectingErrorMsg = "";

function byId<T extends HTMLElement = HTMLElement>(id: string): T | null {
  return document.getElementById(id) as T | null;
}

function setText(id: string, text: string): void {
  const el = byId(id);
  if (el) el.textContent = text;
}

function setAttr(el: Element | null, name: string, val: string): void {
  if (el && typeof el.setAttribute === "function") el.setAttribute(name, val);
}

function copy(): LendCopy {
  return COPY[currentLang] || COPY.zh;
}

function formatCallerLabel(raw?: string): string {
  if (!raw || raw === DEFAULT_CALLER_LABEL) {
    return copy().unverifiedCaller;
  }
  return raw;
}

function setMetaRow(dtId: string, wrapId: string, valId: string, text: string): void {
  const dt = byId(dtId);
  const wrap = byId(wrapId);
  const show = Boolean(text);
  if (dt) dt.hidden = !show;
  if (wrap) wrap.hidden = !show;
  setText(valId, show ? text : "");
}

function readStoredSession(): string {
  try {
    if (window.sessionStorage && typeof window.sessionStorage.getItem === "function") {
      return window.sessionStorage.getItem(SESSION_STORAGE_KEY) || "";
    }
  } catch {
    // Restricted storage falls back to in-memory only.
  }
  return "";
}

function writeStoredSession(tok: string): void {
  try {
    if (window.sessionStorage && typeof window.sessionStorage.setItem === "function") {
      window.sessionStorage.setItem(SESSION_STORAGE_KEY, tok);
    }
  } catch {
    // Restricted storage falls back to in-memory only.
  }
}

function clearStoredSession(): void {
  try {
    if (window.sessionStorage && typeof window.sessionStorage.removeItem === "function") {
      window.sessionStorage.removeItem(SESSION_STORAGE_KEY);
    }
  } catch {
    // Ignore storage cleanup errors.
  }
}

function extractBootToken(): string {
  const hash = window.location.hash || "";
  try {
    window.history.replaceState(null, "", window.location.pathname || "/");
  } catch {
    // Ignore history API restrictions in sandboxes.
  }
  if (hash.indexOf("#boot=") !== 0) return "";
  const tok = hash.slice(6);
  if (!/^[A-Za-z0-9_-]{32,128}$/.test(tok)) return "";
  return tok;
}

function apiPost<T>(path: string, payload: Record<string, unknown>): Promise<T> {
  const headers: Record<string, string> = { "Content-Type": "application/json" };
  if (sessionToken) {
    headers["X-Device-Slot-Token"] = sessionToken;
  }
  return fetch(path, {
    method: "POST",
    credentials: "omit",
    cache: "no-store",
    headers,
    body: JSON.stringify(payload || {}),
  }).then((resp) =>
    resp
      .json()
      .catch(() => ({}))
      .then((raw: unknown) => {
        const body = (raw && typeof raw === "object" ? raw : {}) as {
          error?: string;
          state?: StateSnapshot;
        };
        if (!resp.ok) {
          const msg = body.error ? body.error : "HTTP " + resp.status;
          const err: ApiError = new Error(msg);
          err.status = resp.status;
          if (body.state) err.state = body.state;
          throw err;
        }
        return raw as T;
      }),
  );
}

function apiGetState(waitVersion: number, signal?: AbortSignal): Promise<StateSnapshot> {
  let url = "/api/state";
  if (waitVersion && waitVersion > 0) {
    url += "?wait_version=" + encodeURIComponent(String(waitVersion));
  }
  return fetch(url, {
    method: "GET",
    credentials: "omit",
    cache: "no-store",
    headers: { "X-Device-Slot-Token": sessionToken },
    signal,
  }).then((resp) =>
    resp
      .json()
      .catch(() => ({}))
      .then((raw: unknown) => {
        const body = (raw && typeof raw === "object" ? raw : {}) as {
          error?: string;
          state?: StateSnapshot;
        };
        if (!resp.ok) {
          const msg = body.error ? body.error : "HTTP " + resp.status;
          const err: ApiError = new Error(msg);
          err.status = resp.status;
          if (body.state) err.state = body.state;
          throw err;
        }
        return raw as StateSnapshot;
      }),
  );
}

function showOnly(viewId: string): void {
  currentViewId = viewId;
  const ids = [
    "view-loading",
    "view-connecting",
    "view-auth-error",
    "view-pending",
    "view-granting",
    "view-active",
    "view-ended",
  ];
  for (const id of ids) {
    const el = byId(id);
    if (el) el.hidden = id !== viewId;
  }
}

function stopTimers(): void {
  if (pendingRefreshTimer !== null) {
    clearInterval(pendingRefreshTimer);
    pendingRefreshTimer = null;
  }
  if (countdownTimer !== null) {
    clearInterval(countdownTimer);
    countdownTimer = null;
  }
}

function selectedDevice(st: StateSnapshot | null): DeviceView | null {
  if (!st || !st.devices) return null;
  for (const d of st.devices) {
    if (d.serial === selectedSerial && (d.selection_token || "") === selectedToken && d.ready) {
      return d;
    }
  }
  return null;
}

function setButtonVisual(
  btnId: string,
  labelId: string,
  spinId: string,
  text: string,
  showSpinner: boolean,
): void {
  const labelEl = byId(labelId);
  const btnEl = byId(btnId);
  if (labelEl) {
    labelEl.textContent = text;
  } else if (btnEl) {
    btnEl.textContent = text;
  }
  const spinEl = byId(spinId);
  if (spinEl) spinEl.hidden = !showSpinner;
}

function isTransitionalView(): boolean {
  return (
    currentViewId === "view-loading" ||
    currentViewId === "view-connecting" ||
    currentViewId === "view-granting"
  );
}

function renderStepper(): void {
  const nav = byId("stepper-nav");
  const workspace = byId("workspace");
  if (currentViewId === "view-auth-error") {
    if (nav) nav.hidden = true;
    if (workspace) workspace.className = "bench is-error";
    return;
  }
  if (nav) nav.hidden = false;

  const phase = currentState ? currentState.phase : "loading";
  const isErrEnd =
    phase === "ended" && Boolean(currentState && currentState.terminal_cause && ERROR_CAUSES[currentState.terminal_cause]);
  if (workspace) workspace.className = isErrEnd ? "bench is-error" : "bench";

  const steps = [
    { id: "step-connect", dot: "step-connect-dot", num: "1" },
    { id: "step-review", dot: "step-review-dot", num: "2" },
    { id: "step-active", dot: "step-active-dot", num: "3" },
    { id: "step-ended", dot: "step-ended-dot", num: "4" },
  ];

  let currentIdx = 0;
  let currentBusy = false;
  let maxDoneIdx = -1;
  if (currentViewId === "view-loading" || phase === "connecting") {
    currentIdx = 0;
    currentBusy = true;
    maxDoneIdx = -1;
  } else if (phase === "pending") {
    currentIdx = 1;
    currentBusy = busyAction !== "";
    maxDoneIdx = 0;
  } else if (phase === "granting") {
    currentIdx = 2;
    currentBusy = true;
    maxDoneIdx = 1;
  } else if (phase === "active") {
    currentIdx = 2;
    currentBusy = busyAction === "stop";
    maxDoneIdx = 1;
  } else if (phase === "ended") {
    currentIdx = 3;
    currentBusy = false;
    if (sawActive) {
      maxDoneIdx = isErrEnd ? 1 : 2;
    } else if (sawGranting) {
      maxDoneIdx = 1;
    } else if (sawPending) {
      maxDoneIdx = isErrEnd ? 0 : 1;
    } else {
      maxDoneIdx = -1;
    }
  }

  for (let i = 0; i < steps.length; i++) {
    const step = steps[i]!;
    const li = byId(step.id);
    const dot = byId(step.dot);
    if (!li) continue;
    if (i < currentIdx && i <= maxDoneIdx) {
      li.className = "step is-done";
      setAttr(li, "aria-current", "false");
      if (dot) dot.textContent = "✓";
    } else if (i === currentIdx) {
      let cls = "step is-current";
      if (currentBusy) cls += " is-busy";
      if (isErrEnd && i === 3) cls += " is-error";
      li.className = cls;
      setAttr(li, "aria-current", "step");
      if (dot) dot.textContent = isErrEnd && i === 3 ? "!" : step.num;
    } else {
      li.className = "step is-upcoming";
      setAttr(li, "aria-current", "false");
      if (dot) dot.textContent = step.num;
    }
  }
}

function renderPickerStatus(): void {
  const statusEl = byId("picker-status");
  if (!statusEl) return;
  const c = copy();
  switch (pickerStatusState.kind) {
    case "changed":
      statusEl.textContent = c.pickerChanged;
      break;
    case "checking":
      statusEl.textContent = c.pickerChecking;
      break;
    case "checked":
      statusEl.textContent = c.pickerChecked(pickerStatusState.count);
      break;
    case "refresh_failed":
      statusEl.textContent = c.pickerRefreshFailed(pickerStatusState.msg);
      break;
    default:
      statusEl.textContent = "";
      break;
  }
}

function renderActiveErrors(): void {
  let msg = "";
  if (activeErrorState.kind === "poll_retry") {
    msg = copy().pollRetryWarn;
  } else if (activeErrorState.kind === "raw") {
    msg = activeErrorState.msg;
  }
  const activeErr = byId("active-error");
  if (activeErr) {
    activeErr.textContent = msg;
    activeErr.hidden = msg === "";
  }
  const grantErr = byId("granting-error");
  if (grantErr) {
    grantErr.textContent = msg;
    grantErr.hidden = msg === "";
  }
}

function renderPendingErrors(): void {
  const actErr = byId("action-error");
  if (actErr) {
    actErr.textContent = actionErrorMsg;
    actErr.hidden = actionErrorMsg === "";
  }
  const connErr = byId("connecting-error");
  if (connErr) {
    connErr.textContent = connectingErrorMsg;
    connErr.hidden = connectingErrorMsg === "";
  }
}

function syncInteractionLocks(): void {
  const c = copy();
  const isBusy = busyAction !== "" || grantInFlight || isTransitionalView();

  const progressTrack = byId("progress-track");
  if (progressTrack) progressTrack.hidden = !isBusy;

  const viewLoading = byId("view-loading");
  if (viewLoading) setAttr(viewLoading, "aria-busy", currentViewId === "view-loading" ? "true" : "false");

  const viewConnecting = byId("view-connecting");
  if (viewConnecting) setAttr(viewConnecting, "aria-busy", currentViewId === "view-connecting" ? "true" : "false");

  const viewPending = byId("view-pending");
  if (viewPending) {
    setAttr(viewPending, "aria-busy", currentViewId === "view-pending" && (busyAction !== "" || grantInFlight) ? "true" : "false");
  }

  const viewGranting = byId("view-granting");
  if (viewGranting) setAttr(viewGranting, "aria-busy", currentViewId === "view-granting" ? "true" : "false");

  const viewActive = byId("view-active");
  if (viewActive) {
    setAttr(viewActive, "aria-busy", currentViewId === "view-active" && busyAction === "stop" ? "true" : "false");
  }

  const btnCancelConn = byId<HTMLButtonElement>("btn-cancel-connecting");
  if (btnCancelConn) {
    const cancellingConn = busyAction === "cancel-connecting";
    btnCancelConn.disabled = busyAction !== "";
    setButtonVisual(
      "btn-cancel-connecting",
      "label-cancel-connecting",
      "spin-cancel-connecting",
      cancellingConn ? c.btnCancelling : c.btnCancel,
      cancellingConn,
    );
  }

  const pendingLocked = busyAction !== "" || grantInFlight || !currentState || currentState.phase !== "pending";
  const btnRefresh = byId<HTMLButtonElement>("btn-refresh");
  if (btnRefresh) {
    const refreshing = busyAction === "refresh";
    btnRefresh.disabled = pendingLocked;
    setButtonVisual("btn-refresh", "label-refresh", "spin-refresh", refreshing ? c.btnRefreshing : c.btnRefresh, refreshing);
  }
  const btnCancel = byId<HTMLButtonElement>("btn-cancel");
  if (btnCancel) {
    const cancelling = busyAction === "cancel";
    btnCancel.disabled = pendingLocked;
    setButtonVisual("btn-cancel", "label-cancel", "spin-cancel", cancelling ? c.btnCancelling : c.btnCancel, cancelling);
  }
  const btnDeny = byId<HTMLButtonElement>("btn-deny");
  if (btnDeny) {
    const denying = busyAction === "deny";
    btnDeny.disabled = pendingLocked;
    setButtonVisual("btn-deny", "label-deny", "spin-deny", denying ? c.btnDenying : c.btnDeny, denying);
  }
  const kaBox = byId<HTMLInputElement>("keep-awake");
  if (kaBox) {
    kaBox.disabled = pendingLocked;
    const parent = kaBox.parentNode as HTMLElement | null;
    if (parent && typeof parent.className === "string") {
      parent.className = pendingLocked ? "checkbox-row is-disabled" : "checkbox-row";
    }
  }

  const list = byId("device-list");
  if (list && list.children) {
    const devices = renderedDevices.length === list.children.length
      ? renderedDevices
      : ((currentState && currentState.devices) || []);
    for (let i = 0; i < list.children.length; i++) {
      const label = list.children[i] as HTMLElement | undefined;
      const radio = label && label.children ? (label.children[0] as RadioInput | undefined) : undefined;
      const dev = devices[i];
      const ready = Boolean(dev && dev.ready);
      const isSelected = Boolean(
        dev && ready && dev.serial === selectedSerial && (dev.selection_token || "") === selectedToken,
      );
      if (radio) {
        radio.disabled = pendingLocked || !ready;
      }
      if (label) {
        let lcls = "device-option";
        if (isSelected) lcls += " is-selected";
        if (pendingLocked || !ready) lcls += " is-disabled";
        label.className = lcls;
      }
    }
  }

  const btnGrant = byId<HTMLButtonElement>("btn-grant");
  if (btnGrant) {
    const granting = busyAction === "grant" || grantInFlight;
    const devSel = currentState ? selectedDevice(currentState) : null;
    const model = devSel ? devSel.display_name : "";
    let grantText: string;
    const reqRights = currentState ? currentState.requested_rights : "";
    if (granting) {
      grantText = c.btnGranting;
    } else if (reqRights === "info") {
      grantText = c.btnGrantInfo(model);
    } else if (reqRights === "view") {
      grantText = c.btnGrantView(model);
    } else if (reqRights === "interact") {
      grantText = c.btnGrantInteract(model);
    } else if (isIOSContext(currentState, devSel)) {
      grantText =
        devSel && devSel.wda_eligibility === "eligible"
          ? c.btnGrantDebugIOSScreen(model)
          : c.btnGrantDebugIOS(model);
    } else {
      grantText = c.btnGrantDebug(model);
    }
    btnGrant.disabled = pendingLocked || !devSel;
    setButtonVisual("btn-grant", "label-grant", "spin-grant", grantText, granting);
  }

  const stopping = busyAction === "stop";
  const btnStopPending = byId<HTMLButtonElement>("btn-stop-pending");
  if (btnStopPending) {
    const showPendingStop =
      currentState !== null &&
      currentState.phase === "pending" &&
      (grantInFlight || busyAction === "stop");
    btnStopPending.hidden = !showPendingStop;
    btnStopPending.disabled = !showPendingStop || stopping;
    setButtonVisual(
      "btn-stop-pending",
      "label-stop-pending",
      "spin-stop-pending",
      stopping ? c.btnStopping : c.btnStopGranting,
      stopping,
    );
  }
  const btnStopGranting = byId<HTMLButtonElement>("btn-stop-granting");
  if (btnStopGranting) {
    btnStopGranting.disabled = stopping;
    setButtonVisual(
      "btn-stop-granting",
      "label-stop-granting",
      "spin-stop-granting",
      stopping ? c.btnStopping : c.btnStopGranting,
      stopping,
    );
  }
  const btnStop = byId<HTMLButtonElement>("btn-stop");
  if (btnStop) {
    btnStop.disabled = stopping;
    setButtonVisual("btn-stop", "label-stop", "spin-stop", stopping ? c.btnStopping : c.btnStop, stopping);
  }

  renderStepper();
}

function applyStaticTranslations(): void {
  const c = copy();
  if (document.documentElement) document.documentElement.lang = c.langAttr;
  const langSwitch = byId("lang-switch");
  if (langSwitch) {
    langSwitch.className = currentLang === "en" ? "lang-switch is-en" : "lang-switch";
    setAttr(langSwitch, "aria-label", c.langLabel);
  }
  setAttr(byId("stepper-nav"), "aria-label", c.stepperLabel);

  const btnZh = byId<HTMLButtonElement>("btn-lang-zh");
  const btnEn = byId<HTMLButtonElement>("btn-lang-en");
  if (btnZh) {
    btnZh.className = "lang-btn" + (currentLang === "zh" ? " is-active" : "");
    setAttr(btnZh, "aria-pressed", currentLang === "zh" ? "true" : "false");
    setAttr(btnZh, "tabindex", currentLang === "zh" ? "0" : "-1");
  }
  if (btnEn) {
    btnEn.className = "lang-btn" + (currentLang === "en" ? " is-active" : "");
    setAttr(btnEn, "aria-pressed", currentLang === "en" ? "true" : "false");
    setAttr(btnEn, "tabindex", currentLang === "en" ? "0" : "-1");
  }

  setText("step-connect-label", c.stepConnect);
  setText("step-review-label", c.stepReview);
  setText("step-active-label", c.stepActive);
  setText("step-ended-label", c.stepEnded);

  setText("loading-heading", c.loadingHeading);
  setText("loading-desc", c.loadingDesc);
  setText("connecting-heading", c.connectingHeading);
  setText("connecting-desc", c.connectingDesc);

  setText("auth-error-heading", c.authHeading);
  setText("auth-error-msg", c.authMsg);
  setText("auth-hint-p1", c.authHint1);
  setText("auth-hint-p2", c.authHint2);
  setText("auth-hint-p3", c.authHint3);

  setText("pending-heading", c.pendingHeading);
  setText("pending-lead", c.pendingLead);
  setText("dt-caller", c.dtCaller);
  setText("dt-fp", c.dtFp);
  setText("dt-broker", c.dtBroker);
  setText("dt-rights", c.dtRights);
  setText("dt-deadline", c.dtDeadline);
  setText("advisory-label", c.advisoryLabel);

  setText("picker-heading", c.pickerHeading);
  setText("picker-legend", c.pickerLegend);
  setText("device-empty", c.deviceEmpty);
  setText("keep-awake-title", c.keepAwakeTitle);
  setText("pending-footnote", c.pendingFootnote);

  setText("granting-heading", c.grantingHeading);
  setText("granting-desc", c.grantingDesc);
  setText("dt-granting-device", c.dtGrantingDevice);
  setText("dt-granting-fp", c.dtGrantingFp);
  setText("dt-granting-rights", c.dtGrantingRights);

  setText("active-heading", c.activeHeading);
  setText("countdown-label", c.countdownLabel);
  setText("dt-active-fp", c.dtActiveFp);
  setText("dt-active-rights", c.dtActiveRights);
  setText("dt-active-lease", c.dtActiveLease);
  setText("dt-active-path", c.dtActivePath);
  setText("dt-active-link", c.dtActiveLink);
  setText("dt-active-wda", c.dtActiveWDA);
  setText("dt-active-ka", c.dtActiveKA);
  setText("active-details-label", c.activeDetailsSummary);
  setText("device-scroll-cue-label", c.deviceScrollCue);
  setText("active-foot-p1", c.activeFoot1);
  setText("active-foot-p2", c.activeFoot2);

  setText("dt-ended-device", c.dtEndedDevice);
  setText("dt-ended-cause", c.dtEndedCause);
  setText("dt-ended-path", c.dtEndedPath);
  setText("dt-ended-timing", c.dtEndedTiming);
  setText("dt-ended-owner-attr", c.dtEndedOwnerAttr);
  setText("dt-ended-caller-attr", c.dtEndedCallerAttr);
  setText("dt-ended-at", c.dtEndedAt);
  setText("ended-footnote", c.endedFootnote);

  renderPickerStatus();
  renderActiveErrors();
  renderPendingErrors();
}

function updateConsentAndGrantButton(st: StateSnapshot): void {
  const c = copy();
  const deadlineUnix = (st.now_unix || Math.floor(Date.now() / 1000)) + (st.effective_ttl_sec || 0);
  const hhmm = formatLocalHHMM(deadlineUnix);
  const dev = selectedDevice(st);

  setText("meta-rights", formatRightsFull(c, st.requested_rights, st, dev));
  const consentBox = byId("consent-box");
  const consentText = byId("consent-text");
  const vnotice = formatVirtualDebugNotice(c, dev, st.requested_rights);
  if (consentBox) {
    setAttr(consentBox, "data-virtual-warn", vnotice ? "true" : "false");
  }
  if (consentText) {
    const msg = formatConsent(c, st.requested_rights, hhmm, st, dev);
    consentText.textContent = vnotice ? msg + " " + vnotice : msg;
  }
  const kaDesc = byId("keep-awake-desc");
  if (kaDesc) {
    kaDesc.textContent = st.effective_ttl_sec ? c.keepAwakeDescUntil(hhmm) : c.keepAwakeDescDefault;
  }
  syncInteractionLocks();
}

function makeSilhouette(kind: string | undefined): HTMLElement | null {
  if (typeof document.createElementNS !== "function") return null;
  const wrap = document.createElement("span");
  wrap.className = "device-silhouette";
  setAttr(wrap, "aria-hidden", "true");
  const svg = document.createElementNS(SVG_NS, "svg");
  setAttr(svg, "width", "20");
  setAttr(svg, "height", "20");
  setAttr(svg, "viewBox", "0 0 20 20");
  setAttr(svg, "fill", "none");
  const isVirtual = kind === "emulator" || kind === "simulator";
  if (isVirtual) {
    // Desktop window bezel silhouette for virtual devices (emulator / simulator), unified 1.5px stroke
    const frame = document.createElementNS(SVG_NS, "rect");
    setAttr(frame, "x", "2.25");
    setAttr(frame, "y", "3.25");
    setAttr(frame, "width", "15.5");
    setAttr(frame, "height", "13.5");
    setAttr(frame, "rx", "2.5");
    setAttr(frame, "stroke", "currentColor");
    setAttr(frame, "stroke-width", "1.5");
    const bar = document.createElementNS(SVG_NS, "line");
    setAttr(bar, "x1", "2.75");
    setAttr(bar, "y1", "6.75");
    setAttr(bar, "x2", "17.25");
    setAttr(bar, "y2", "6.75");
    setAttr(bar, "stroke", "currentColor");
    setAttr(bar, "stroke-width", "1.5");
    const inner = document.createElementNS(SVG_NS, "rect");
    setAttr(inner, "x", "8");
    setAttr(inner, "y", "8.75");
    setAttr(inner, "width", "4");
    setAttr(inner, "height", "6");
    setAttr(inner, "rx", "0.9");
    setAttr(inner, "stroke", "currentColor");
    setAttr(inner, "stroke-width", "1.5");
    svg.appendChild(frame);
    svg.appendChild(bar);
    svg.appendChild(inner);
  } else {
    // USB physical phone silhouette, unified 1.5px stroke
    const body = document.createElementNS(SVG_NS, "rect");
    setAttr(body, "x", "5.25");
    setAttr(body, "y", "2.25");
    setAttr(body, "width", "9.5");
    setAttr(body, "height", "15.5");
    setAttr(body, "rx", "2.25");
    setAttr(body, "stroke", "currentColor");
    setAttr(body, "stroke-width", "1.5");
    const notch = document.createElementNS(SVG_NS, "line");
    setAttr(notch, "x1", "8.5");
    setAttr(notch, "y1", "4.75");
    setAttr(notch, "x2", "11.5");
    setAttr(notch, "y2", "4.75");
    setAttr(notch, "stroke", "currentColor");
    setAttr(notch, "stroke-width", "1.5");
    setAttr(notch, "stroke-linecap", "round");
    const home = document.createElementNS(SVG_NS, "line");
    setAttr(home, "x1", "8.25");
    setAttr(home, "y1", "15.25");
    setAttr(home, "x2", "11.75");
    setAttr(home, "y2", "15.25");
    setAttr(home, "stroke", "currentColor");
    setAttr(home, "stroke-width", "1.5");
    setAttr(home, "stroke-linecap", "round");
    svg.appendChild(body);
    svg.appendChild(notch);
    svg.appendChild(home);
  }
  wrap.appendChild(svg);
  return wrap;
}

function formatDeviceIdentity(model?: string, serial?: string): string {
  const m = (model || "").trim();
  const s = (serial || "").trim();
  if (m && s && m !== s) return m + " (" + s + ")";
  return m || s;
}

function formatLinkPill(c: LendCopy, link: ActiveView["link"], fallbackPath: string): string {
  if (!link || !link.state) return fallbackPath;
  const parts: string[] = [];
  if (link.state === "reconnecting") {
    parts.push(c.linkReconnecting);
  } else if (link.state === "ended") {
    parts.push(c.linkEnded);
  }
  if (link.path) parts.push(link.path);
  if (typeof link.rtt_ms === "number" && link.rtt_ms > 0) parts.push(link.rtt_ms + " ms");
  return parts.length > 0 ? parts.join(" · ") : fallbackPath;
}

function updateDeviceScrollCue(): void {
  const wrap = byId("device-list-wrap");
  const list = byId("device-list");
  if (!wrap || !list) return;
  if (typeof list.scrollHeight !== "number" || typeof list.clientHeight !== "number") return;
  const maxScroll = Math.max(0, list.scrollHeight - list.clientHeight);
  const top = list.scrollTop > 4;
  const bottom = maxScroll > 4 && list.scrollTop < maxScroll - 4;
  setAttr(wrap, "data-scroll-top", top ? "true" : "false");
  setAttr(wrap, "data-scroll-bottom", bottom ? "true" : "false");
}

function renderDevices(st: StateSnapshot): boolean {
  const c = copy();
  const rawDevices = st.devices || [];
  const devices = groupOrderDevices(rawDevices);
  renderedDevices = devices;

  const filterChip = byId("picker-filter-chip");
  if (filterChip) {
    filterChip.textContent = formatFilterChip(c, st);
    setAttr(filterChip, "data-filtered", hasRestrictiveFilter(st) ? "true" : "false");
  }

  const countEl = byId("picker-count");
  if (countEl) {
    const readyCount = devices.filter((d) => d.ready).length;
    if (devices.length === 0) {
      countEl.textContent = "";
    } else if (currentLang === "en") {
      countEl.textContent =
        readyCount === devices.length
          ? `${devices.length} ready`
          : `${readyCount} of ${devices.length} ready`;
    } else {
      countEl.textContent =
        readyCount === devices.length
          ? `${devices.length} 台就绪`
          : `${readyCount}/${devices.length} 台就绪`;
    }
  }

  const discErrEl = byId("discovery-error");
  if (discErrEl) {
    if (st.discovery_error) {
      discErrEl.textContent = c.discoveryErrPrefix + st.discovery_error;
      discErrEl.hidden = false;
    } else {
      discErrEl.textContent = "";
      discErrEl.hidden = true;
    }
  }

  const readyDevices = devices.filter((d) => d.ready);
  const stillValid = readyDevices.some(
    (d) => d.serial === selectedSerial && (d.selection_token || "") === selectedToken,
  );
  let selectionCleared = false;
  if (!stillValid) {
    const hadSelection = selectedSerial !== "";
    selectedSerial = "";
    selectedToken = "";
    if (hadSelection) {
      selectionCleared = true;
      pickerStatusState = { kind: "changed", count: 0, msg: "" };
      renderPickerStatus();
    } else if (readyDevices.length === 1 && !everSawReady) {
      const only = readyDevices[0]!;
      selectedSerial = only.serial;
      selectedToken = only.selection_token || "";
    }
  }
  if (readyDevices.length > 0) {
    everSawReady = true;
  }

  const key = JSON.stringify({
    l: currentLang,
    d: devices,
    e: st.discovery_error || "",
    s: selectedSerial,
    t: selectedToken,
    f: st.platform_filter || "",
    k: st.kind_filter || "",
    r: Boolean(st.require_screen),
  });
  if (key === lastDevicesKey) {
    updateConsentAndGrantButton(st);
    return selectionCleared;
  }
  lastDevicesKey = key;

  const list = byId("device-list");
  if (!list) {
    updateConsentAndGrantButton(st);
    return selectionCleared;
  }
  while (list.firstChild) {
    list.removeChild(list.firstChild);
  }

  const emptyEl = byId("device-empty");
  if (devices.length === 0) {
    if (emptyEl) {
      emptyEl.textContent = hasRestrictiveFilter(st)
        ? c.deviceFilteredEmpty(formatFilterChip(c, st))
        : c.deviceEmpty;
      emptyEl.hidden = Boolean(st.discovery_error);
    }
    updateConsentAndGrantButton(st);
    return selectionCleared;
  }
  if (emptyEl) emptyEl.hidden = true;

  const pendingLocked = busyAction !== "";
  const needsScreen = Boolean(
    st.require_screen || st.requested_rights === "view" || st.requested_rights === "interact",
  );
  let lastGroup: DeviceGroupKey | "" = "";

  for (const d of devices) {
    const isSel = d.ready && d.serial === selectedSerial && (d.selection_token || "") === selectedToken;
    const label = document.createElement("label");
    let lcls = "device-option";
    if (isSel) lcls += " is-selected";
    if (pendingLocked || !d.ready) lcls += " is-disabled";
    label.className = lcls;

    const grp = deviceGroupKey(d);
    setAttr(label, "data-group", grp);
    if (grp !== lastGroup) {
      setAttr(label, "data-group-first", "true");
      setAttr(label, "data-group-label", deviceGroupLabel(c, grp));
      lastGroup = grp;
    }

    const radio = document.createElement("input") as RadioInput;
    radio.type = "radio";
    radio.name = "serial";
    radio.value = d.serial;
    radio._serial = d.serial;
    radio._selectionToken = d.selection_token || "";
    radio.disabled = pendingLocked || !d.ready;
    radio.checked = isSel;
    const serial = d.serial;
    const tok = d.selection_token || "";
    radio.addEventListener("change", () => {
      if (busyAction !== "") return;
      selectedSerial = serial;
      selectedToken = tok;
      pickerStatusState = { kind: "none", count: 0, msg: "" };
      renderPickerStatus();
      if (currentState) updateConsentAndGrantButton(currentState);
    });

    const info = document.createElement("span");
    info.className = "device-info";
    const title = document.createElement("span");
    title.className = "device-name";
    const modelEl = document.createElement("span");
    modelEl.className = "device-model";
    modelEl.textContent = d.display_name;
    title.appendChild(modelEl);
    if (d.os_version) {
      const osEl = document.createElement("span");
      osEl.className = "device-os";
      osEl.textContent = d.os_version;
      title.appendChild(osEl);
    }
    const serialEl = document.createElement("span");
    serialEl.className = "device-serial";
    serialEl.textContent = d.serial;
    title.appendChild(serialEl);

    const detail = document.createElement("span");
    detail.className = "device-detail";
    const isIneligibleIOS = Boolean(
      d.platform === "ios" && d.wda_eligibility && d.wda_eligibility !== "eligible",
    );
    if (d.busy) {
      detail.className += " device-warn";
      detail.textContent = c.deviceBusy(d.busy_reason);
    } else if (
      isIneligibleIOS &&
      (d.state === "device" || d.state === "booted" || (d.state === "shutdown" && d.requires_boot))
    ) {
      detail.className += needsScreen ? " device-warn" : " device-cli";
      detail.textContent = c.deviceCLIOnly(d.wda_eligibility || "", d.kind || "", needsScreen);
    } else if (d.state === "device" || d.state === "booted") {
      detail.className += " device-ready";
      detail.textContent = c.deviceReady;
    } else if (d.state === "shutdown" && d.requires_boot) {
      detail.className += " device-boot";
      detail.textContent = c.deviceReadyBoot;
    } else if (d.state === "unauthorized") {
      detail.className += " device-warn";
      detail.textContent = isIneligibleIOS
        ? c.deviceCLIOnly(d.wda_eligibility || "", d.kind || "", needsScreen)
        : c.deviceUnauthorized;
    } else if (d.state === "offline") {
      detail.className += " device-warn";
      detail.textContent = c.deviceOffline;
    } else {
      detail.textContent = d.state || c.deviceUnavailable;
    }

    info.appendChild(title);
    info.appendChild(detail);
    label.appendChild(radio);
    label.appendChild(info);
    const sil = makeSilhouette(d.kind);
    if (sil) label.appendChild(sil);
    list.appendChild(label);
  }

  updateConsentAndGrantButton(st);
  if (typeof requestAnimationFrame === "function") {
    requestAnimationFrame(() => updateDeviceScrollCue());
  } else {
    updateDeviceScrollCue();
  }
  return selectionCleared;
}

function renderActiveCaps(c: LendCopy, effRights: string, act: ActiveView, st: StateSnapshot): void {
  const container = byId("active-caps");
  if (!container) return;
  while (container.firstChild) {
    container.removeChild(container.firstChild);
  }
  const chips = activeCapabilityChips(c, effRights, act, st);
  container.hidden = chips.length === 0;
  for (const label of chips) {
    const chip = document.createElement("span");
    chip.className = "cap-chip";
    chip.textContent = label;
    container.appendChild(chip);
  }
}

function updateCountdown(st: StateSnapshot | null): void {
  if (!st || !st.active || typeof st.active.expires_unix !== "number") return;
  let rem = st.active.expires_unix - Math.floor(Date.now() / 1000);
  if (rem < 0) rem = 0;
  setText("active-countdown", formatDuration(rem));
  setText("active-until", copy().activeUntil(formatLocalHHMMSS(st.active.expires_unix)));
  const fill = byId("countdown-fill");
  if (fill && fill.style) {
    const ttl = st.active.ttl_sec || st.effective_ttl_sec || 0;
    const ratio = ttl > 0 ? Math.max(0, Math.min(1, rem / ttl)) : 0;
    fill.style.transform = "scaleX(" + ratio.toFixed(4) + ")";
  }
}

function abortPoll(): void {
  if (pollAbort) {
    pollAbort.abort();
    pollAbort = null;
  }
}

function enterAuthError(): void {
  if (currentState && currentState.phase === "ended") return;
  authLost = true;
  sessionToken = "";
  clearStoredSession();
  busyAction = "";
  grantInFlight = false;
  stopTimers();
  abortPoll();
  const callerBanner = byId("caller-banner");
  if (callerBanner) callerBanner.hidden = true;
  showOnly("view-auth-error");
  syncInteractionLocks();
}

function focusNoScroll(el: HTMLElement | null): void {
  if (!el || typeof el.focus !== "function") return;
  try {
    el.focus({ preventScroll: true });
  } catch {
    el.focus();
  }
}

function capturePendingFocus(): SavedFocus | null {
  const el = document.activeElement as RadioInput | null;
  if (!el) return null;
  if (el.id && PENDING_FOCUS_IDS[el.id]) {
    return { kind: "id", id: el.id };
  }
  if (el.type === "radio" && el.name === "serial" && typeof el._serial === "string") {
    return { kind: "radio", serial: el._serial, selectionToken: el._selectionToken || "" };
  }
  return null;
}

function restorePendingFocus(saved: SavedFocus | null): void {
  if (!saved || authLost || busyAction !== "" || !currentState || currentState.phase !== "pending") return;
  const cur = document.activeElement;
  if (cur && cur !== document.body && cur !== document.documentElement) return;
  if (saved.kind === "id") {
    const target = byId<HTMLButtonElement>(saved.id);
    if (target && !target.disabled && !target.hidden) {
      focusNoScroll(target);
    }
    return;
  }
  const list = byId("device-list");
  if (!list || !list.children) return;
  for (let i = 0; i < list.children.length; i++) {
    const label = list.children[i] as HTMLElement | undefined;
    const radio = label && label.children ? (label.children[0] as RadioInput | undefined) : undefined;
    if (
      radio &&
      !radio.disabled &&
      radio._serial === saved.serial &&
      (radio._selectionToken || "") === saved.selectionToken
    ) {
      focusNoScroll(radio);
      return;
    }
  }
}

function runRefresh(isAuto: boolean): void {
  if (authLost || busyAction !== "" || !currentState || currentState.phase !== "pending") return;
  const savedFocus = isAuto ? capturePendingFocus() : null;
  busyAction = "refresh";
  if (!isAuto) {
    pickerStatusState = { kind: "checking", count: 0, msg: "" };
    renderPickerStatus();
  }
  syncInteractionLocks();
  apiPost<StateSnapshot>("/api/refresh", {})
    .then((st) => {
      if (busyAction === "refresh") busyAction = "";
      const applied = renderState(st, true);
      if (authLost) return;
      if (!applied.accepted) {
        if (!isAuto && pickerStatusState.kind === "checking") {
          if (currentState && currentState.phase === "pending") {
            pickerStatusState = { kind: "checked", count: (currentState.devices || []).length, msg: "" };
          } else {
            pickerStatusState = { kind: "none", count: 0, msg: "" };
          }
          renderPickerStatus();
        }
        restorePendingFocus(savedFocus);
        return;
      }
      if (!isAuto && !applied.selectionCleared && st.phase === "pending") {
        pickerStatusState = { kind: "checked", count: (st.devices || []).length, msg: "" };
        renderPickerStatus();
      }
      restorePendingFocus(savedFocus);
    })
    .catch((err: ApiError) => {
      if (err && err.state && err.state.phase === "ended") {
        if (busyAction === "refresh") busyAction = "";
        renderState(err.state, true);
        return;
      }
      if (authLost) return;
      if (err && (err.status === 401 || err.status === 403)) {
        enterAuthError();
        return;
      }
      if (busyAction === "refresh") busyAction = "";
      if (!isAuto) {
        pickerStatusState = { kind: "refresh_failed", count: 0, msg: err.message };
        renderPickerStatus();
      }
      if (err && err.state) {
        renderState(err.state, true);
      } else {
        syncInteractionLocks();
      }
      restorePendingFocus(savedFocus);
    });
}

function renderState(
  st: StateSnapshot | null,
  allowTerminalRecovery = false,
): { accepted: boolean; selectionCleared: boolean } {
  if (!st) return { accepted: false, selectionCleared: false };
  if (authLost) {
    if (allowTerminalRecovery && st.phase === "ended") {
      authLost = false;
    } else {
      return { accepted: false, selectionCleared: false };
    }
  }
  if (
    currentState &&
    typeof st.version === "number" &&
    typeof currentState.version === "number" &&
    st.version < currentState.version
  ) {
    syncInteractionLocks();
    return { accepted: false, selectionCleared: false };
  }
  const c = copy();
  const prevPhase = currentState ? currentState.phase : "";
  currentState = st;
  if (prevPhase === "connecting" && st.phase !== "connecting") {
    connectingErrorMsg = "";
  }
  if (prevPhase === "pending" && st.phase !== "pending") {
    actionErrorMsg = "";
  }

  if (st.phase === "pending") {
    sawPending = true;
  } else if (st.phase === "granting") {
    sawPending = true;
    sawGranting = true;
  } else if (st.phase === "active") {
    sawPending = true;
    sawGranting = true;
    sawActive = true;
  } else if (st.phase === "ended") {
    if (st.active && st.active.serial) {
      sawPending = true;
      sawGranting = true;
      sawActive = true;
    } else if (st.caller_fingerprint) {
      sawPending = true;
    }
  }

  if (st.phase === "ended") {
    busyAction = "";
    abortPoll();
  } else if (
    st.phase !== "pending" &&
    (busyAction === "grant" || busyAction === "deny" || busyAction === "cancel" || busyAction === "refresh")
  ) {
    busyAction = "";
  } else if (st.phase !== "connecting" && busyAction === "cancel-connecting") {
    busyAction = "";
  }

  const callerBanner = byId("caller-banner");
  const hasCaller =
    st.phase !== "connecting" && st.phase !== "ended" && Boolean(st.caller_label || st.caller_fingerprint);
  if (callerBanner) callerBanner.hidden = !hasCaller;
  setText("caller-badge", hasCaller ? formatCallerLabel(st.caller_label) : "");

  if (st.phase === "connecting") {
    stopTimers();
    showOnly("view-connecting");
    renderPendingErrors();
    syncInteractionLocks();
    return { accepted: true, selectionCleared: false };
  }

  if (st.phase === "pending") {
    showOnly("view-pending");
    const isDefaultCaller = !st.caller_label || st.caller_label === DEFAULT_CALLER_LABEL;
    const dtCaller = byId("dt-caller");
    const ddCaller = byId("meta-caller");
    if (dtCaller) dtCaller.hidden = isDefaultCaller;
    if (ddCaller) {
      ddCaller.hidden = isDefaultCaller;
      ddCaller.textContent = isDefaultCaller ? "" : formatCallerLabel(st.caller_label);
    }
    setText("meta-fp", st.caller_fingerprint || "");
    setText("meta-broker", st.broker || "");
    setText("meta-rights", formatRightsFull(c, st.requested_rights, st, selectedDevice(st)));
    const deadlineUnix = (st.now_unix || Math.floor(Date.now() / 1000)) + (st.effective_ttl_sec || 0);
    const clamped = Boolean(
      st.requested_ttl_sec && st.effective_ttl_sec && st.effective_ttl_sec < st.requested_ttl_sec,
    );
    setText(
      "meta-deadline",
      c.durUntil(formatDuration(st.effective_ttl_sec || 0), formatLocalHHMM(deadlineUnix), clamped),
    );

    const advBlock = byId("advisory-block");
    if (st.advisory_command) {
      setText("meta-advisory", st.advisory_command);
      if (advBlock) advBlock.hidden = false;
    } else {
      setText("meta-advisory", "");
      if (advBlock) advBlock.hidden = true;
    }

    if (!keepAwakeTouched) {
      const ka = byId<HTMLInputElement>("keep-awake");
      if (ka) ka.checked = Boolean(st.keep_awake_default);
    }
    const selectionCleared = renderDevices(st);
    renderPendingErrors();

    if (!focusedInitial) {
      focusedInitial = true;
      focusNoScroll(byId("view-pending"));
    }
    if (pendingRefreshTimer === null) {
      pendingRefreshTimer = setInterval(() => {
        runRefresh(true);
      }, 2500);
    }
    return { accepted: true, selectionCleared };
  }

  if (st.phase === "granting") {
    stopTimers();
    showOnly("view-granting");
    const gMeta = byId("granting-meta");
    const gDev = selectedDevice(st);
    let gDevText = "";
    if (st.active && st.active.serial) {
      gDevText = formatDeviceIdentity(st.active.model, st.active.serial);
    } else if (gDev) {
      gDevText = formatDeviceIdentity(gDev.display_name, gDev.serial);
    }
    const gRights = formatRightsShort(c, st.requested_rights, st, gDev);
    if (gMeta) {
      const hasSummary = Boolean(gDevText || st.caller_fingerprint);
      gMeta.hidden = !hasSummary;
      if (hasSummary) {
        setText("granting-device", gDevText || c.noneDevice);
        setText("granting-fp", st.caller_fingerprint || "");
        setText("granting-rights", gRights);
      }
    }
    renderActiveErrors();
    syncInteractionLocks();
    return { accepted: true, selectionCleared: false };
  }

  if (st.phase === "active") {
    if (pendingRefreshTimer !== null) {
      clearInterval(pendingRefreshTimer);
      pendingRefreshTimer = null;
    }
    showOnly("view-active");
    const act: ActiveView = st.active || {};
    setText("active-device", formatDeviceIdentity(act.model, act.serial));
    setText("active-fp", st.caller_fingerprint || "");
    const effRights = act.rights || st.requested_rights || "";
    setText("active-rights", formatRightsShort(c, effRights, st, act));
    setText("active-lease", c.leaseFence(act.lease_id, act.fence));
    const activePathText =
      formatPathSummary(act.path || "relay", act.fallback_reason, act.owner_attribution) ||
      act.path ||
      "relay";
    setText("active-path", activePathText);

    const linkSummary = formatLinkSummary(c, act.link);
    setMetaRow("dt-active-link", "active-link-wrap", "active-link", linkSummary);
    const linkPill = byId("active-link-pill");
    const nextLinkPillText = formatLinkPill(c, act.link, activePathText);
    const linkState = act.link?.state || "live";
    if (linkPill) {
      if (linkPill.textContent !== nextLinkPillText) linkPill.textContent = nextLinkPillText;
      setAttr(linkPill, "title", nextLinkPillText);
      setAttr(linkPill, "data-link-state", linkState);
    }

    let wdaText = "";
    if (act.wda_status === "ready") {
      wdaText = c.wdaStatusReady;
    } else if (act.wda_status) {
      wdaText = c.wdaStatusFailed(act.wda_status);
    }
    setMetaRow("dt-active-wda", "active-wda-wrap", "active-wda", wdaText);
    const wdaPill = byId("active-wda-pill");
    const wdaState = act.wda_status === "ready" ? "ready" : act.wda_status ? "degraded" : "none";
    const reserveWDA = act.platform === "ios" && (effRights === "debug" || effRights === "interact" || effRights === "view");
    if (wdaPill) {
      if (wdaPill.textContent !== wdaText) wdaPill.textContent = wdaText;
      setAttr(wdaPill, "title", wdaText);
      wdaPill.hidden = !wdaText;
      setAttr(wdaPill, "data-wda-reserved", reserveWDA ? "true" : "false");
      setAttr(wdaPill, "data-wda-state", wdaState);
    }

    let kaText = c.kaOff;
    let kaPillText = c.kaPillOff;
    let kaState = "off";
    if (st.keep_awake_active) {
      kaText = c.kaActive(formatLocalHHMM(act.expires_unix || 0));
      kaPillText = c.kaPillActive;
      kaState = "active";
    } else if (st.keep_awake_status === "starting") {
      kaText = c.kaStarting;
      kaPillText = c.kaPillStarting;
      kaState = "starting";
    } else if (st.keep_awake_status === "ended") {
      kaText = c.kaEnded;
      kaPillText = c.kaPillEnded;
      kaState = "ended";
    } else if (st.keep_awake_status === "unavailable") {
      kaText = c.kaUnavailable;
      kaPillText = c.kaPillUnavailable;
      kaState = "unavailable";
    }
    setText("active-keep-awake", kaText);
    const kaPill = byId("active-ka-pill");
    if (kaPill) {
      if (kaPill.textContent !== kaPillText) kaPill.textContent = kaPillText;
      setAttr(kaPill, "title", kaText);
      setAttr(kaPill, "data-ka-state", kaState);
    }

    // S3-4: Dedicated polite live region updated ONLY on semantic link/WDA/keep-awake state
    // transitions — never on 1-Hz RTT or epoch telemetry ticks.
    const linkPath = act.link?.path || act.path || "";
    const semanticKey = currentLang + "|" + linkState + "|" + linkPath + "|" + (act.wda_status || "") + "|" + kaState;
    if (semanticKey !== lastActiveSemanticKey) {
      lastActiveSemanticKey = semanticKey;
      const announce = byId("active-status-announce");
      if (announce) {
        const linkSemantic =
          linkState === "reconnecting"
            ? c.linkReconnecting
            : linkState === "ended"
              ? c.linkEnded
              : linkPath || activePathText;
        const parts = [linkSemantic, kaPillText];
        if (wdaText) parts.push(wdaText);
        const msg = parts.filter(Boolean).join(" · ");
        if (announce.textContent !== msg) announce.textContent = msg;
      }
    }

    renderActiveCaps(c, effRights, act, st);
    updateCountdown(st);
    renderActiveErrors();
    syncInteractionLocks();
    if (countdownTimer === null) {
      countdownTimer = setInterval(() => {
        if (currentState && currentState.phase === "active") {
          updateCountdown(currentState);
        }
      }, 1000);
    }
    return { accepted: true, selectionCleared: false };
  }

  // Ended phase
  stopTimers();
  clearStoredSession();
  showOnly("view-ended");
  let devText = "";
  if (st.active && st.active.serial) {
    devText = st.active.model ? st.active.model + " (" + st.active.serial + ")" : st.active.serial;
  }
  const endedEntry = (st.terminal_cause && c.ended[st.terminal_cause]) || c.ended.fallback;
  setText("ended-heading", endedEntry.heading);
  setText("ended-summary", endedEntry.summary(devText, st.terminal_detail));

  const detailEl = byId("ended-detail");
  if (detailEl) {
    const isErrCause = Boolean(st.terminal_cause && ERROR_CAUSES[st.terminal_cause]);
    const showDetail = Boolean(
      st.terminal_detail &&
        isErrCause &&
        st.terminal_detail !== endedEntry.summary(devText, st.terminal_detail),
    );
    detailEl.textContent = showDetail ? st.terminal_detail || "" : "";
    detailEl.hidden = !showDetail;
  }

  const metaEl = byId("ended-meta");
  const rep = st.close_report || null;
  const ownerAttr = st.owner_attribution || (rep && rep.attribution) || null;
  const callerAttr = st.caller_attribution || (rep && rep.peer_attribution) || null;
  const endedPathText = formatPathSummary(
    (rep && rep.path) || (st.active && st.active.path) || "",
    rep?.fallback_reason,
    ownerAttr,
  );
  const endedTimingText = formatTimingSummary(rep, ownerAttr);
  const endedOwnerAttrText = formatAttributionSummary(ownerAttr);
  const endedCallerAttrText = formatAttributionSummary(callerAttr);
  if (
    devText ||
    st.terminal_cause ||
    endedPathText ||
    endedTimingText ||
    endedOwnerAttrText ||
    endedCallerAttrText
  ) {
    setText("ended-device", devText || c.noneDevice);
    setText("ended-cause", st.terminal_cause || "ended");
    setMetaRow("dt-ended-path", "ended-path-wrap", "ended-path", endedPathText);
    setMetaRow("dt-ended-timing", "ended-timing-wrap", "ended-timing", endedTimingText);
    setMetaRow("dt-ended-owner-attr", "ended-owner-attr-wrap", "ended-owner-attr", endedOwnerAttrText);
    setMetaRow("dt-ended-caller-attr", "ended-caller-attr-wrap", "ended-caller-attr", endedCallerAttrText);
    setText("ended-at", formatLocalDateTime(st.ended_at || "", c.localTimeSuffix));
    if (metaEl) metaEl.hidden = false;
  } else if (metaEl) {
    metaEl.hidden = true;
  }
  syncInteractionLocks();
  return { accepted: true, selectionCleared: false };
}

function setLanguage(lang: Lang): void {
  if (lang !== "zh" && lang !== "en") return;
  currentLang = lang;
  applyStaticTranslations();
  if (authLost || currentViewId === "view-auth-error") {
    showOnly("view-auth-error");
    syncInteractionLocks();
  } else if (currentState) {
    renderState(currentState);
  } else {
    syncInteractionLocks();
  }
}

function startStatePollLoop(): void {
  if (!sessionToken || authLost) return;
  if (currentState && currentState.phase === "ended") return;
  abortPoll();
  const ctrl = new AbortController();
  pollAbort = ctrl;

  let retryDelayMs = 500;
  function tick(): void {
    if (ctrl.signal.aborted || authLost || (currentState && currentState.phase === "ended")) return;
    const ver = currentState ? currentState.version : 0;
    apiGetState(ver, ctrl.signal)
      .then((st) => {
        if (ctrl.signal.aborted || authLost || (currentState && currentState.phase === "ended")) return;
        retryDelayMs = 500;
        if (activeErrorState.kind === "poll_retry") {
          activeErrorState = { kind: "none", msg: "" };
          renderActiveErrors();
        }
        renderState(st);
        if (currentState && currentState.phase !== "ended" && !ctrl.signal.aborted && !authLost) {
          tick();
        }
      })
      .catch((err: ApiError) => {
        if (ctrl.signal.aborted || authLost || (currentState && currentState.phase === "ended")) return;
        if (err && (err.status === 401 || err.status === 403)) {
          enterAuthError();
          return;
        }
        if (currentState && (currentState.phase === "active" || currentState.phase === "granting")) {
          activeErrorState = { kind: "poll_retry", msg: "" };
          renderActiveErrors();
        }
        const wait = retryDelayMs;
        retryDelayMs = Math.min(retryDelayMs * 2, 5000);
        setTimeout(tick, wait);
      });
  }
  tick();
}

function wireActions(): void {
  const btnZh = byId("btn-lang-zh");
  if (btnZh) {
    btnZh.addEventListener("click", () => {
      setLanguage("zh");
    });
  }
  const btnEn = byId("btn-lang-en");
  if (btnEn) {
    btnEn.addEventListener("click", () => {
      setLanguage("en");
    });
  }
  const langSwitch = byId("lang-switch");
  if (langSwitch) {
    langSwitch.addEventListener("keydown", (ev: KeyboardEvent) => {
      if (ev.key === "ArrowLeft" || ev.key === "Home") {
        ev.preventDefault();
        setLanguage("zh");
        focusNoScroll(byId("btn-lang-zh"));
      } else if (ev.key === "ArrowRight" || ev.key === "End") {
        ev.preventDefault();
        setLanguage("en");
        focusNoScroll(byId("btn-lang-en"));
      }
    });
  }

  const kaBox = byId("keep-awake");
  if (kaBox) {
    kaBox.addEventListener("change", () => {
      if (busyAction !== "") return;
      keepAwakeTouched = true;
    });
  }

  const btnCancelConn = byId("btn-cancel-connecting");
  if (btnCancelConn) {
    btnCancelConn.addEventListener("click", () => {
      if (authLost || busyAction !== "" || !currentState || currentState.phase !== "connecting") return;
      busyAction = "cancel-connecting";
      connectingErrorMsg = "";
      renderPendingErrors();
      syncInteractionLocks();
      apiPost<StateSnapshot>("/api/cancel", {})
        .then((st) => {
          if (busyAction === "cancel-connecting") busyAction = "";
          renderState(st, true);
        })
        .catch((err: ApiError) => {
          if (err && err.state && err.state.phase === "ended") {
            if (busyAction === "cancel-connecting") busyAction = "";
            renderState(err.state, true);
            return;
          }
          if (authLost) return;
          if (err && (err.status === 401 || err.status === 403)) {
            enterAuthError();
            return;
          }
          if (busyAction === "cancel-connecting") busyAction = "";
          if (err && err.state) {
            if (err.state.phase === "connecting") {
              connectingErrorMsg = err.message;
              renderPendingErrors();
            }
            renderState(err.state, true);
          } else {
            connectingErrorMsg = err.message;
            renderPendingErrors();
            syncInteractionLocks();
            apiGetState(0)
              .then((st) => {
                if (!authLost && busyAction === "") renderState(st);
              })
              .catch(() => {});
          }
        });
    });
  }

  const btnRefresh = byId("btn-refresh");
  if (btnRefresh) {
    btnRefresh.addEventListener("click", () => {
      runRefresh(false);
    });
  }

  const btnCancel = byId("btn-cancel");
  if (btnCancel) {
    btnCancel.addEventListener("click", () => {
      if (authLost || busyAction !== "" || !currentState || currentState.phase !== "pending") return;
      busyAction = "cancel";
      actionErrorMsg = "";
      renderPendingErrors();
      syncInteractionLocks();
      apiPost<StateSnapshot>("/api/cancel", {})
        .then((st) => {
          if (busyAction === "cancel") busyAction = "";
          renderState(st, true);
        })
        .catch((err: ApiError) => {
          if (err && err.state && err.state.phase === "ended") {
            if (busyAction === "cancel") busyAction = "";
            renderState(err.state, true);
            return;
          }
          if (authLost) return;
          if (err && (err.status === 401 || err.status === 403)) {
            enterAuthError();
            return;
          }
          if (busyAction === "cancel") busyAction = "";
          actionErrorMsg = err.message;
          renderPendingErrors();
          if (err && err.state) {
            renderState(err.state, true);
          } else {
            syncInteractionLocks();
          }
        });
    });
  }

  const btnDeny = byId("btn-deny");
  if (btnDeny) {
    btnDeny.addEventListener("click", () => {
      if (authLost || busyAction !== "" || !currentState || currentState.phase !== "pending") return;
      busyAction = "deny";
      actionErrorMsg = "";
      renderPendingErrors();
      syncInteractionLocks();
      apiPost<StateSnapshot>("/api/deny", {})
        .then((st) => {
          if (busyAction === "deny") busyAction = "";
          renderState(st, true);
        })
        .catch((err: ApiError) => {
          if (err && err.state && err.state.phase === "ended") {
            if (busyAction === "deny") busyAction = "";
            renderState(err.state, true);
            return;
          }
          if (authLost) return;
          if (err && (err.status === 401 || err.status === 403)) {
            enterAuthError();
            return;
          }
          if (busyAction === "deny") busyAction = "";
          actionErrorMsg = err.message;
          renderPendingErrors();
          if (err && err.state) {
            renderState(err.state, true);
          } else {
            syncInteractionLocks();
          }
        });
    });
  }

  const btnGrant = byId("btn-grant");
  if (btnGrant) {
    btnGrant.addEventListener("click", () => {
      if (authLost || busyAction !== "" || grantInFlight || !currentState || currentState.phase !== "pending") return;
      const dev = selectedDevice(currentState);
      if (!dev) return;
      grantInFlight = true;
      busyAction = "grant";
      actionErrorMsg = "";
      renderPendingErrors();
      syncInteractionLocks();
      const kaInput = byId<HTMLInputElement>("keep-awake");
      apiPost<StateSnapshot>("/api/grant", {
        serial: dev.serial,
        selection_token: dev.selection_token,
        rights: currentState.requested_rights,
        ttl_sec: currentState.effective_ttl_sec,
        keep_awake: Boolean(kaInput && kaInput.checked),
      })
        .then((st) => {
          grantInFlight = false;
          if (busyAction === "stop" || (currentState && currentState.phase === "ended")) return;
          if (busyAction === "grant") busyAction = "";
          renderState(st, true);
        })
        .catch((err: ApiError) => {
          grantInFlight = false;
          if (busyAction === "stop" || (currentState && currentState.phase === "ended")) return;
          if (err && err.state && err.state.phase === "ended") {
            if (busyAction === "grant") busyAction = "";
            renderState(err.state, true);
            return;
          }
          if (authLost) return;
          if (err && (err.status === 401 || err.status === 403)) {
            enterAuthError();
            return;
          }
          if (busyAction === "grant") busyAction = "";
          actionErrorMsg = err.message;
          renderPendingErrors();
          if (err && err.state) {
            renderState(err.state, true);
          } else {
            syncInteractionLocks();
            apiGetState(0)
              .then((st) => {
                if (!authLost && busyAction === "" && !grantInFlight) renderState(st);
              })
              .catch(() => {});
          }
        });
    });
  }

  function doStop(): void {
    if (
      authLost ||
      busyAction === "stop" ||
      !currentState ||
      (currentState.phase !== "active" && currentState.phase !== "granting" && !grantInFlight)
    ) {
      return;
    }
    busyAction = "stop";
    activeErrorState = { kind: "none", msg: "" };
    renderActiveErrors();
    syncInteractionLocks();
    apiPost<StateSnapshot>("/api/stop", {})
      .then((st) => {
        if (busyAction === "stop") busyAction = "";
        renderState(st, true);
      })
      .catch((err: ApiError) => {
        if (err && err.state && err.state.phase === "ended") {
          if (busyAction === "stop") busyAction = "";
          renderState(err.state, true);
          return;
        }
        if (authLost) return;
        if (err && (err.status === 401 || err.status === 403)) {
          enterAuthError();
          return;
        }
        // If the original Grant request is still outstanding, restore busyAction="grant"
        // so Grant stays locked and #btn-stop-pending stays visible & retryable until
        // Grant settles or the server reports a terminal phase.
        if (busyAction === "stop") {
          busyAction = grantInFlight ? "grant" : "";
        }
        if (err && err.state) {
          if (err.state.phase !== "ended") {
            if (err.state.phase === "pending") {
              actionErrorMsg = err.message;
              renderPendingErrors();
            } else {
              activeErrorState = { kind: "raw", msg: err.message };
              renderActiveErrors();
            }
          }
          renderState(err.state, true);
        } else {
          if (currentState && currentState.phase === "pending") {
            actionErrorMsg = err.message;
            renderPendingErrors();
          } else {
            activeErrorState = { kind: "raw", msg: err.message };
            renderActiveErrors();
          }
          syncInteractionLocks();
          if (!grantInFlight) {
            apiGetState(0)
              .then((st) => {
                if (!authLost && busyAction === "" && !grantInFlight) renderState(st);
              })
              .catch(() => {});
          }
        }
      });
  }

  const btnStop = byId("btn-stop");
  if (btnStop) btnStop.addEventListener("click", doStop);
  const btnStopGranting = byId("btn-stop-granting");
  if (btnStopGranting) btnStopGranting.addEventListener("click", doStop);
  const btnStopPending = byId("btn-stop-pending");
  if (btnStopPending) btnStopPending.addEventListener("click", doStop);

  const deviceList = byId("device-list");
  if (deviceList && typeof deviceList.addEventListener === "function") {
    deviceList.addEventListener("scroll", updateDeviceScrollCue, { passive: true });
    if (typeof ResizeObserver === "function") {
      new ResizeObserver(updateDeviceScrollCue).observe(deviceList);
    }
  }
}

function boot(): void {
  applyStaticTranslations();
  wireActions();
  syncInteractionLocks();
  const bootTok = extractBootToken();
  let sessionPromise: Promise<string>;
  if (bootTok) {
    sessionPromise = apiPost<{ token?: string }>("/api/session", { boot: bootTok }).then((res) => {
      if (!res || !res.token) {
        throw new Error("missing session token");
      }
      writeStoredSession(res.token);
      return res.token;
    });
  } else {
    const stored = readStoredSession();
    if (!stored) {
      enterAuthError();
      return;
    }
    sessionPromise = Promise.resolve(stored);
  }
  sessionPromise
    .then((tok) => {
      sessionToken = tok;
      return apiGetState(0);
    })
    .then((st) => {
      renderState(st);
      if (currentState && currentState.phase !== "ended") {
        startStatePollLoop();
      }
    })
    .catch(() => {
      enterAuthError();
    });
}

if (document.readyState === "loading") {
  document.addEventListener("DOMContentLoaded", boot);
} else {
  boot();
}
