/**
 * The preview page: one device frame that every state is shown in, its keys,
 * the text composer, and the lease actions. It draws what model.ts and
 * copy.ts say and sends input through the stream consumer. A `view` session
 * gets no control surface and sends no input.
 */
import type { ReferenceScreenConsumer } from "../consumer.js";
import { browserLang, type Lang } from "../lang.js";
import {
  fitScreen,
  formatRemaining,
  mapKeyboardEvent,
  nextStateFetchRetryDelayMs,
  readLink,
} from "../shell.js";
import type { HelloMessage } from "../wire.js";
import { SCREEN_COPY, phaseText, type PhaseText } from "./copy.js";
import {
  derivePhase,
  keepsPicture,
  type ApiState,
  type EndStateView,
  type LeaseStateView,
  type PendingStateView,
  type ScreenPhase,
  type UIStateView,
} from "./model.js";
import { SESSION_HEADER, clearStoredSession } from "./session.js";

const STATE_POLL_MS = 10_000;
const PENDING_POLL_MS = 2_000;
/**
 * A carrier change is read again after this long: `screen ui` re-reads a
 * borrow --hold lease's link at most once a second, so the immediate read
 * may still return the cached old path.
 */
const LINK_TRAILING_POLL_MS = 1_200;
const COUNTDOWN_LOW_SECONDS = 120;
const COPIED_MS = 2_200;

/** The frame's shape until the device says its own. */
const DEFAULT_GEOMETRY = { width: 540, height: 1170 };
/** Matches `#device` padding in app.css. */
const BEZEL_PX = 8;

type IOSButton = "home" | "lock" | "volume_up" | "volume_down";
type KeyAction =
  | { kind: "ios_button"; op: IOSButton }
  | { kind: "back_or_screen_on" }
  | { kind: "key"; keycode: number };
type KeyName = keyof (typeof SCREEN_COPY)["en"]["keys"];

function byId<T extends HTMLElement = HTMLElement>(id: string): T {
  const el = document.getElementById(id);
  if (!el) throw new Error(`missing #${id}`);
  return el as T;
}

function setText(el: HTMLElement, text: string): void {
  if (el.textContent !== text) el.textContent = text;
}

function make<K extends keyof HTMLElementTagNameMap>(tag: K, id: string, text = ""): HTMLElementTagNameMap[K] {
  const el = document.createElement(tag);
  if (id) el.id = id;
  el.textContent = text;
  return el;
}

/** Four-character groups, so two people can read a fingerprint to each other. */
function fingerprint(fp: string): HTMLElement {
  const el = make("code", "fingerprint");
  el.setAttribute("aria-label", fp);
  for (const group of fp.match(/.{1,4}/g) ?? []) el.append(make("span", "", group));
  return el;
}

/** What the glass needs beyond the phase text while an offer waits. */
interface Handoff {
  hasLink: boolean;
  fingerprint: string;
}

/**
 * The parts of the page that exist with or without a session: the frame, the
 * header line, the message on the glass, and the language switch.
 */
class PageChrome {
  readonly app = byId("screen-app");
  readonly stage = byId("stage");
  readonly #overlay = byId("stage-overlay");
  readonly #conn = byId("conn-state");
  readonly #device = byId("device-label");
  #lang: Lang = browserLang();
  #overlayKey = "";
  #fitKey = "";
  #geometry = DEFAULT_GEOMETRY;
  onLang: () => void = () => {};
  onFit: (width: number, height: number) => void = () => {};
  onCopyLink: () => void = () => {};

  constructor() {
    byId("lang-switch").addEventListener("click", (ev) => {
      const next = (ev.target as HTMLElement).closest<HTMLElement>("[data-lang]")?.dataset.lang;
      if ((next !== "zh" && next !== "en") || next === this.#lang) return;
      this.#lang = next;
      this.#applyLang();
      this.onLang();
    });
    this.#applyLang();
    new ResizeObserver(() => this.#fit()).observe(this.stage);
  }

  get lang(): Lang {
    return this.#lang;
  }

  get copy() {
    return SCREEN_COPY[this.#lang];
  }

  #applyLang(): void {
    const c = this.copy;
    document.documentElement.lang = c.langAttr;
    document.title = c.title;
    byId("screen-mount").setAttribute("aria-label", c.screenAria);
    byId("controls").setAttribute("aria-label", c.keysAria);
    for (const id of ["lang-zh", "lang-en"]) {
      const btn = byId(id);
      btn.setAttribute("aria-pressed", String(btn.dataset.lang === this.#lang));
    }
    const texts: Record<string, string> = {
      "rights-text": c.viewOnly,
      "text-close": c.typeClose,
      "text-send": c.typeSend,
      "release-cancel": c.returnCancel,
      "release-confirm": c.returnConfirm,
      "fact-path-key": c.factPath,
      "fact-rtt-key": c.factRtt,
      "fact-history-key": c.factHistory,
      "fact-picture-key": c.factPicture,
      "fact-rights-key": c.factRights,
      "fact-lease-key": c.factLease,
      "lang-label": c.language,
      "diagnostics-label": c.raw,
      "link-state": c.details,
    };
    for (const [id, text] of Object.entries(texts)) setText(byId(id), text);
    byId("details-btn").setAttribute("aria-label", c.detailsAria(c.details));
    const input = byId<HTMLTextAreaElement>("text-input");
    input.placeholder = c.typePlaceholder;
    input.setAttribute("aria-label", c.typeAria);
  }

  /** Draws the phase: header line, glass message, and the frame's data hooks. */
  showPhase(phase: ScreenPhase, text: PhaseText, device: string, handoff?: Handoff): void {
    this.app.dataset.phase = phase.kind;
    setText(this.#conn, text.status);
    setText(this.#device, device || text.status);

    // The message is rebuilt only when it says something new, so a repeated
    // render never drops focus from its button.
    const key = JSON.stringify([phase.kind, text.message, handoff, this.#lang]);
    if (key === this.#overlayKey) return;
    this.#overlayKey = key;
    this.#overlay.dataset.overlay = text.message ? phase.kind : "none";
    this.#overlay.replaceChildren(...(text.message ? this.#messageNodes(phase, text.message, handoff) : []));
  }

  #messageNodes(phase: ScreenPhase, message: { title: string; detail: string }, handoff?: Handoff): HTMLElement[] {
    const nodes: HTMLElement[] = [];
    if (phase.kind !== "waiting" && phase.kind !== "ended") {
      const spinner = make("span", "overlay-spinner");
      spinner.setAttribute("aria-hidden", "true");
      nodes.push(spinner);
    }
    nodes.push(make("h2", "overlay-title", message.title));
    if (message.detail) nodes.push(make("p", "overlay-detail", message.detail));
    if (handoff?.hasLink) {
      const btn = make("button", "btn-copy-lend-link", this.copy.copyLink);
      btn.type = "button";
      btn.className = "btn-primary";
      btn.addEventListener("click", () => this.onCopyLink());
      nodes.push(btn);
    }
    if (handoff?.fingerprint) {
      nodes.push(make("p", "fingerprint-label", this.copy.fingerprint), fingerprint(handoff.fingerprint));
    }
    return nodes;
  }

  setGeometry(hello: HelloMessage | null): void {
    if (hello) this.#geometry = { width: hello.width, height: hello.height };
    this.#fit();
  }

  #fit(): void {
    const cs = getComputedStyle(this.stage);
    const px = (v: string) => Number.parseFloat(v) || 0;
    const availW = this.stage.clientWidth - px(cs.paddingLeft) - px(cs.paddingRight) - 2 * BEZEL_PX;
    const availH = this.stage.clientHeight - px(cs.paddingTop) - px(cs.paddingBottom) - 2 * BEZEL_PX;
    const { width, height } = this.#geometry;
    const key = `${width}x${height}:${Math.round(availW)}x${Math.round(availH)}`;
    if (key === this.#fitKey) return;
    this.#fitKey = key;
    const fit = fitScreen(width, height, Math.max(1, availW), Math.max(1, availH));
    this.app.dataset.orientation = fit.orientation;
    this.stage.style.setProperty("--frame-w", `${fit.width + 2 * BEZEL_PX}px`);
    this.stage.style.setProperty("--frame-h", `${fit.height + 2 * BEZEL_PX}px`);
    this.onFit(fit.width, fit.height);
  }
}

/** Shows why the page has no session. Nothing on it can act on a device. */
export function showFatal(fatal: "already_used" | "released" | "unreachable" | "exchange_failed", raw: string): void {
  const chrome = new PageChrome();
  const phase: ScreenPhase = { kind: "ended", reason: { by: "fatal", fatal } };
  const draw = () => chrome.showPhase(phase, phaseText(chrome.lang, phase, false), "");
  chrome.onLang = draw;
  draw();
  setText(byId("screen-status"), raw);
}

type Notice = { kind: "copy_failed" } | { kind: "return_failed"; error: string } | null;

export class ScreenPage {
  readonly #chrome = new PageChrome();
  readonly #consumer: ReferenceScreenConsumer;
  readonly #session: string;
  readonly #mount = byId("screen-mount");
  readonly #controls = byId("controls");
  readonly #keyButtons = Array.from(document.querySelectorAll<HTMLButtonElement>("button[data-keycode]"));
  readonly #inputs = Array.from(document.querySelectorAll<HTMLButtonElement | HTMLTextAreaElement>(".ctl"));
  readonly #typeBtn = byId<HTMLButtonElement>("type-btn");
  readonly #textForm = byId<HTMLFormElement>("text-form");
  readonly #textInput = byId<HTMLTextAreaElement>("text-input");
  readonly #release = byId<HTMLButtonElement>("release-btn");
  readonly #releasePop = byId("release-pop");
  readonly #countdown = byId("countdown");
  readonly #notice = byId("notice");

  #api: ApiState = "open";
  #apiEnd: EndStateView | null = null;
  #returning = false;
  #noticeState: Notice = null;

  #lease: LeaseStateView | null = null;
  #pending: PendingStateView | null = null;
  #offerSeen = false;
  #stateKnown = false;
  #clockSkewSec = 0;

  #pollIntervalMs = STATE_POLL_MS;
  #pollTimer = 0;
  #linkTimer = 0;
  #retryTimer: number | null = null;
  #fetchFailures = 0;
  /** Polls started and the newest one applied: an older answer never replaces a newer one. */
  #pollSeq = 0;
  #pollApplied = 0;
  #lastCarrier: string | undefined;
  /** A carrier change seen before the first /api/state answer applied. */
  #carrierChangePending = false;
  #wasConnected = false;
  #lastSeenDisconnects = 0;

  constructor(consumer: ReferenceScreenConsumer, session: string) {
    this.#consumer = consumer;
    this.#session = session;

    this.#chrome.onLang = () => this.render();
    this.#chrome.onFit = (w, h) => consumer.setDisplaySize(w, h);
    this.#chrome.onCopyLink = () => void this.#copyLink();

    for (const btn of this.#keyButtons) {
      btn.addEventListener("click", () => {
        const action = this.#keyAction(btn, consumer.hello());
        if (!action) return;
        if (action.kind === "ios_button") consumer.sendIOSButton(action.op);
        else if (action.kind === "back_or_screen_on") consumer.sendBackOrScreenOn();
        else consumer.sendKey(action.keycode, 0);
        this.#mount.focus({ preventScroll: true });
      });
    }

    this.#typeBtn.addEventListener("click", () => this.#setComposer(this.#textForm.hidden));
    byId("text-close").addEventListener("click", () => this.#setComposer(false));
    this.#textForm.addEventListener("submit", (ev) => {
      ev.preventDefault();
      this.#sendText();
    });
    this.#textForm.addEventListener("keydown", (ev) => {
      if (ev.isComposing) return;
      if (ev.key === "Escape") {
        ev.preventDefault();
        this.#setComposer(false);
      } else if (ev.key === "Enter" && ev.target === this.#textInput) {
        ev.preventDefault();
        this.#sendText();
      }
    });

    // Pointer input calls preventDefault, so focus the screen explicitly:
    // keyboard events then go to the device until focus moves elsewhere.
    this.#mount.addEventListener("pointerdown", () => this.#mount.focus({ preventScroll: true }));
    this.#mount.addEventListener("keydown", (ev) => this.#onKey(ev));
    byId("release-confirm").addEventListener("click", () => void this.#returnDevice());

    consumer.onChange = () => this.render();
    window.setInterval(() => this.#renderCountdown(), 1000);
    this.#pollTimer = window.setInterval(() => void this.#pollState(), STATE_POLL_MS);
    void this.#pollState();
    this.render();
  }

  // ---- input ----

  #supports(hello: HelloMessage | null, op: string): boolean {
    if (!hello || hello.rights === "view") return false;
    if (hello.input && hello.input.length > 0) return hello.input.includes(op);
    // An unspecified input list means Android defaults; iOS must advertise its ops.
    return hello.platform !== "ios";
  }

  #keyAction(btn: HTMLButtonElement, hello: HelloMessage | null): KeyAction | null {
    if (hello?.platform === "ios") {
      const op = btn.dataset.iosOp as IOSButton | "";
      return op && this.#supports(hello, op) ? { kind: "ios_button", op } : null;
    }
    if (btn.dataset.androidOp === "back_or_screen_on" && this.#supports(hello, "back_or_screen_on")) {
      return { kind: "back_or_screen_on" };
    }
    return this.#supports(hello, "key") ? { kind: "key", keycode: Number(btn.dataset.keycode) } : null;
  }

  #onKey(ev: KeyboardEvent): void {
    if (ev.isComposing || !this.#consumer.canInput()) return;
    const hello = this.#consumer.hello();
    const mapped = mapKeyboardEvent(ev);
    if (mapped.kind === "ignore" || !this.#supports(hello, mapped.kind)) return;
    ev.preventDefault();
    if (mapped.kind === "key") this.#consumer.sendKey(mapped.keycode, mapped.metaState);
    else this.#consumer.sendText(mapped.text);
  }

  #setComposer(open: boolean): void {
    this.#textForm.hidden = !open;
    this.#typeBtn.setAttribute("aria-expanded", String(open));
    (open ? this.#textInput : this.#mount).focus({ preventScroll: true });
  }

  #sendText(): void {
    if (!this.#supports(this.#consumer.hello(), "text")) return;
    // One line on the device per send: a pasted line break is a space.
    const text = this.#textInput.value.replace(/\s*[\r\n]+\s*/g, " ");
    if (text !== "" && this.#consumer.sendText(text)) this.#textInput.value = "";
  }

  // ---- the invitation link and returning the device ----

  async #copyLink(): Promise<void> {
    const url = this.#pending?.lend_web_url;
    if (!url) return;
    try {
      await navigator.clipboard.writeText(url);
      this.#noticeState = null;
      const btn = document.getElementById("btn-copy-lend-link");
      if (btn) {
        setText(btn, this.#chrome.copy.linkCopied);
        window.setTimeout(() => setText(btn, this.#chrome.copy.copyLink), COPIED_MS);
      }
    } catch {
      this.#noticeState = { kind: "copy_failed" };
    }
    this.render();
  }

  async #returnDevice(): Promise<void> {
    if (!this.#lease?.release || this.#api !== "open" || this.#returning) return;
    this.#returning = true;
    this.#noticeState = null;
    this.#releasePop.hidePopover();
    this.render();
    try {
      const res = await fetch("/api/release", {
        method: "POST",
        headers: { "Content-Type": "application/json", [SESSION_HEADER]: this.#session },
        body: "{}",
        credentials: "omit",
        cache: "no-store",
      });
      if (!res.ok) {
        const body = (await res.json().catch(() => ({}))) as { error?: unknown };
        throw new Error(typeof body.error === "string" ? body.error : `HTTP ${res.status}`);
      }
      this.#endApi("released");
    } catch (err) {
      this.#noticeState = { kind: "return_failed", error: err instanceof Error ? err.message : String(err) };
    } finally {
      this.#returning = false;
    }
    this.render();
  }

  // ---- /api/state ----

  /** The API is done for good: stop polling and drop the cached lease. */
  #endApi(state: "released" | "ended" | "gone"): void {
    if (this.#api !== "open") return;
    this.#api = state;
    clearStoredSession();
    this.#clearRetry();
    window.clearInterval(this.#pollTimer);
    window.clearTimeout(this.#linkTimer);
    this.#lease = null;
    this.#pending = null;
    this.#consumer.terminate();
    this.render();
  }

  #clearRetry(): void {
    if (this.#retryTimer !== null) window.clearTimeout(this.#retryTimer);
    this.#retryTimer = null;
  }

  /** Reads /api/state now and once more after the link cache expired. */
  #refreshLink(): void {
    void this.#pollState();
    window.clearTimeout(this.#linkTimer);
    this.#linkTimer = window.setTimeout(() => void this.#pollState(), LINK_TRAILING_POLL_MS);
  }

  #onFetchFailure(): void {
    if (this.#api !== "open" || this.#retryTimer !== null) return;
    const delayMs = nextStateFetchRetryDelayMs(this.#fetchFailures);
    if (delayMs === null) {
      this.#endApi("gone");
      return;
    }
    this.#fetchFailures++;
    this.#retryTimer = window.setTimeout(() => {
      this.#retryTimer = null;
      void this.#pollState(true);
    }, delayMs);
  }

  async #pollState(fromRetry = false): Promise<void> {
    if (this.#api !== "open" || (!fromRetry && this.#retryTimer !== null)) return;
    const seq = ++this.#pollSeq;
    let res: Response;
    try {
      res = await fetch("/api/state", {
        headers: { [SESSION_HEADER]: this.#session },
        credentials: "omit",
        cache: "no-store",
      });
    } catch {
      this.#onFetchFailure();
      return;
    }
    // Any HTTP answer resets the network-failure count.
    this.#fetchFailures = 0;
    this.#clearRetry();
    if (res.status === 401 || res.status === 403) {
      this.#endApi("gone"); // the session this page holds is no longer valid
      return;
    }
    if (!res.ok) return;
    let st: UIStateView;
    try {
      st = (await res.json()) as UIStateView;
    } catch {
      this.#onFetchFailure();
      return;
    }
    // The API may have ended while the body was in flight; a stale answer
    // must not restore lease actions.
    if (this.#api !== "open" || seq < this.#pollApplied) return;
    this.#pollApplied = seq;
    this.#clockSkewSec = st.now_unix - Date.now() / 1000;
    this.#lease = st.lease ?? null;
    this.#pending = st.pending ?? null;
    this.#stateKnown = true;
    if (st.released) {
      this.#endApi("released");
      return;
    }
    if (st.end) {
      this.#apiEnd = st.end;
      this.#endApi("ended");
      if (st.end.message) setText(byId("screen-status"), `${st.end.code}: ${st.end.message}`);
      return;
    }
    if (this.#carrierChangePending) {
      // The carrier changed while this first answer was in flight: it may
      // predate the change, so read again now and after the cache.
      this.#carrierChangePending = false;
      this.#refreshLink();
    }
    const interval = this.#pending ? PENDING_POLL_MS : STATE_POLL_MS;
    if (interval !== this.#pollIntervalMs) {
      this.#pollIntervalMs = interval;
      window.clearInterval(this.#pollTimer);
      this.#pollTimer = window.setInterval(() => void this.#pollState(), interval);
    }
    this.render();
  }

  // ---- render ----

  render(): void {
    const st = this.#consumer.getState(false);
    const hello = st.hello;
    this.#watchTransport(st.connected, st.wsDisconnects, st.carrierStatus?.state);

    const end = st.end ?? this.#apiEnd;
    // The invitation link lives in memory only while an offer waits.
    if (hello || end) this.#pending = null;
    if (this.#pending) this.#offerSeen = true;

    const phase = derivePhase({
      api: this.#api,
      stateKnown: this.#stateKnown,
      offerOpen: this.#pending !== null,
      offerSeen: this.#offerSeen,
      connected: st.connected,
      reconnecting: st.reconnecting,
      transportClosed: st.transportClosed,
      hasHello: hello !== null,
      end,
      carrier: st.carrierStatus,
    });
    const hasLink = Boolean(this.#pending?.lend_web_url);
    const waiting = phase.kind === "waiting";
    // The frame takes the device's shape together with its picture. Before
    // that it would push the message on the glass around.
    this.#chrome.setGeometry(keepsPicture(phase) ? hello : null);
    this.#chrome.showPhase(
      phase,
      phaseText(this.#chrome.lang, phase, hasLink),
      hello ? this.#deviceName(hello) : "",
      waiting ? { hasLink, fingerprint: this.#pending?.caller_fingerprint ?? "" } : undefined,
    );

    this.#renderControls(phase, hello);
    this.#renderLease(phase, hello);
    this.#renderDetails(hello);
    this.#renderNotice(phase, st.lastInputAck);
  }

  /** Reads /api/state when the stream dropped or its carrier changed. */
  #watchTransport(connected: boolean, disconnects: number, carrier: string | undefined): void {
    const dropped = !connected && (this.#wasConnected || disconnects > this.#lastSeenDisconnects);
    this.#wasConnected = connected;
    this.#lastSeenDisconnects = disconnects;
    if (dropped) void this.#pollState();
    if (carrier === this.#lastCarrier) return;
    this.#lastCarrier = carrier;
    if (this.#stateKnown) this.#refreshLink();
    else this.#carrierChangePending = true;
  }

  #deviceName(hello: HelloMessage | null): string {
    return hello?.device_name || this.#lease?.serial || this.#chrome.copy.fallbackDevice;
  }

  #renderControls(phase: ScreenPhase, hello: HelloMessage | null): void {
    const c = this.#chrome.copy;
    const ios = hello?.platform === "ios";
    const rights = hello?.rights ?? this.#pending?.rights ?? "";
    this.#chrome.app.dataset.rights = rights;
    this.#chrome.app.dataset.platform = hello?.platform ?? "";
    byId("rights-badge").hidden = rights !== "view";

    for (const btn of this.#keyButtons) {
      btn.hidden = this.#keyAction(btn, hello) === null;
      const name = btn.dataset.key as KeyName;
      this.#label(btn, c.keys[name === "power" && ios ? "lock" : name]);
    }
    this.#label(this.#typeBtn, c.keys.type);
    this.#typeBtn.hidden = !this.#supports(hello, "text");
    for (const group of this.#controls.children) {
      (group as HTMLElement).hidden = !group.querySelector("button:not([hidden])");
    }

    // The keys stay put, disabled, while the picture is held.
    const usable = keepsPicture(phase) && this.#controls.querySelector("button:not([hidden])") !== null;
    this.#controls.hidden = !usable;
    if ((!usable || this.#typeBtn.hidden) && !this.#textForm.hidden) this.#setComposer(false);
    const live = phase.kind === "live" && this.#consumer.canInput();
    for (const el of this.#inputs) el.disabled = !live;
  }

  #label(btn: HTMLButtonElement, text: string): void {
    if (btn.title === text) return;
    btn.title = text;
    btn.setAttribute("aria-label", text);
  }

  #renderLease(phase: ScreenPhase, hello: HelloMessage | null): void {
    const c = this.#chrome.copy;
    this.#release.hidden = !this.#lease?.release || phase.kind === "ended";
    this.#release.disabled = this.#returning;
    setText(this.#release, this.#returning ? c.returning : c.returnDevice);
    if (this.#release.hidden && this.#releasePop.matches(":popover-open")) this.#releasePop.hidePopover();
    setText(byId("release-title"), c.returnTitle(this.#deviceName(hello)));
    // Only a borrowed device reports link telemetry; a local lease has no owner to ask.
    setText(byId("release-detail"), c.returnDetail(this.#lease?.link !== undefined));
    this.#countdown.dataset.over = String(phase.kind === "ended");
    this.#renderCountdown();
  }

  #renderCountdown(): void {
    const expires = this.#lease?.expires_unix ?? this.#pending?.offer_expires_unix;
    const over = this.#countdown.dataset.over === "true";
    const left = expires === undefined || over ? null : expires - (Date.now() / 1000 + this.#clockSkewSec);
    setText(byId("countdown-label"), left === null ? "" : this.#chrome.copy.timeLeft);
    setText(byId("countdown-value"), left === null ? "" : formatRemaining(left));
    this.#countdown.classList.toggle("low", left !== null && left < COUNTDOWN_LOW_SECONDS);
  }

  #renderDetails(hello: HelloMessage | null): void {
    const c = this.#chrome.copy;
    const link = readLink(this.#lease?.link);
    const rtt = link?.rttMs ? `${link.rttMs} ms` : "";
    const summary = link?.state === "reconnecting" ? c.linkPaused : rtt || c.details;
    setText(byId("link-state"), summary);
    byId("details-btn").setAttribute("aria-label", c.detailsAria(summary));

    const path = link?.path ? c.paths[link.path] : this.#lease && !this.#lease.link ? c.localPath : "";
    const codec = hello?.codec === "h264" ? "H.264" : "MJPEG";
    this.#fact("fact-path", path);
    this.#fact("fact-rtt", rtt);
    this.#fact("fact-history", link ? c.linkHistory(link) : "");
    this.#fact("fact-picture", hello ? `${hello.width} × ${hello.height} · ${codec}` : "");
    this.#fact("fact-rights", c.rights[this.#chrome.app.dataset.rights ?? ""] ?? "");
    this.#fact("fact-lease", this.#lease?.lease_id ?? "");
    const note = byId("lease-note");
    note.hidden = !this.#lease?.note;
    setText(note, this.#lease?.note ?? "");
  }

  /** Every row stays, so a late answer never moves the ones below it. */
  #fact(id: string, value: string): void {
    setText(byId(id), value || this.#chrome.copy.none);
  }

  #renderNotice(phase: ScreenPhase, ack: { ok: boolean; code?: string } | null): void {
    const c = this.#chrome.copy;
    const n = this.#noticeState;
    let text = "";
    if (n?.kind === "return_failed" && phase.kind !== "ended") text = c.returnFailed(n.error);
    else if (n?.kind === "copy_failed" && phase.kind === "waiting") text = c.copyFailed;
    else if (phase.kind === "live" && ack && !ack.ok) text = c.inputRefused(ack.code ?? "error");
    setText(this.#notice, text);
  }
}
