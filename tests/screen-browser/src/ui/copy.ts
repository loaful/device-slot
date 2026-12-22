/**
 * Bilingual EN/ZH copy table for screenui (default "en" to keep deterministic
 * test assertions and <html lang="en">, switchable live via #lang-switch).
 */

export type ScreenLang = "en" | "zh";

export type FatalKind = "already_used" | "released" | "unreachable" | "exchange_failed";

export interface EndCopyEntry {
  title: string;
  detail: string;
}

export interface ScreenCopy {
  langAttr: string;
  langLabel: string;
  title: string;
  stageAria: string;
  railAria: string;
  controlsAria: string;

  // Status bar phase readouts (never raw wire enums)
  phaseLive: string;
  phaseBooting: (bootPhase?: string) => string;
  phaseReconnecting: string;
  phaseSwitching: string;
  phaseWaiting: string;
  phaseConnecting: string;
  phaseReleased: string;
  phaseEnded: string;
  phaseDisconnected: string;
  phaseUnavailable: string;

  // Rights & countdown
  rightsView: string;
  rightsInteract: string;
  rightsDebug: string;
  rightsPending: string;
  countdownTitle: string;
  countdownLease: (rem: string) => string;
  countdownOffer: (rem: string) => string;
  countdownExpired: string;
  countdownNone: string;
  linkTitle: string;
  fingerprintLabel: (fp: string) => string;

  // Release button & confirmation
  releaseLabel: string;
  releasingLabel: string;
  releasedLabel: string;
  releaseConfirm: string;
  releaseSuccessNote: string;
  releaseFailedNote: (err: string) => string;

  // In-stage overlays
  overlayWaitingTitle: string;
  overlayWaitingDetail: (fp?: string) => string;
  overlayConnectingTitle: string;
  overlayConnectingDetail: string;
  overlayBootingTitle: string;
  overlayBootingDetail: (bootPhase?: string) => string;
  overlaySwitchingTitle: string;
  overlaySwitchingDetail: (targetPath?: string) => string;
  overlayReconnectingTitle: string;
  overlayReconnectingDetail: (reason?: string) => string;
  overlayDisconnectedTitle: string;
  overlayDisconnectedDetail: string;
  overlayWaitingEndedTitle: string;
  overlayWaitingEndedDetail: string;
  overlayReleasedTitle: string;
  overlayReleasedDetail: string;

  // Waiting handoff copy-link action
  copyLendLink: string;
  copyLendLinkCopied: string;
  copyLendLinkFailed: string;

  // Hardware deck & iOS text drawer
  deckNavigation: string;
  deckHardware: string;
  deckText: string;
  keyBack: string;
  keyBackTitle: string;
  keyHome: string;
  keyHomeTitle: string;
  keyRecents: string;
  keyRecentsTitle: string;
  keyVolDown: string;
  keyVolDownTitle: string;
  keyVolUp: string;
  keyVolUpTitle: string;
  keyPower: string;
  keyLock: string;
  drawerShowKeyboard: string;
  drawerHideKeyboard: string;
  textPlaceholder: string;
  textAria: string;
  textSend: string;

  // View-only Live Monitor Inspector
  viewOnlyBadge: string;
  viewOnlyCopy: string;
  inspectorHeading: string;
  inspDevice: string;
  inspDisplay: string;
  inspCodec: string;
  inspLink: string;
  inspLease: string;
  inspPortrait: string;
  inspLandscape: string;
  inspLocalUSB: string;
  inspActive: string;
  inspPending: string;

  // Diagnostics
  diagSummary: string;
  diagRights: string;
  diagLink: string;

  // Input refusal notice
  inputRefused: (code: string, message: string) => string;

  // Plain-language end-code mapping (raw code stays in Diagnostics #screen-status)
  ended: Record<string, EndCopyEntry> & { fallback: EndCopyEntry };

  // Plain-language fatal boot/reload states
  fatal: Record<FatalKind, EndCopyEntry>;
}

const BOOT_PHASE_ZH: Record<string, string> = {
  booting: "启动中",
  migration: "迁移中",
  wda: "正在准备屏幕服务",
};

const RECONNECT_REASON_ZH: Record<string, string> = {
  lane_lost: "通道中断",
  carrier_lost: "链路中断",
  planned_switch: "切换路径",
  degraded: "网络波动",
};

export const SCREEN_COPY: Record<ScreenLang, ScreenCopy> = {
  en: {
    langAttr: "en",
    langLabel: "Language",
    title: "device-slot screen",
    stageAria: "Device screen",
    railAria: "Device hardware rail",
    controlsAria: "Device controls",

    phaseLive: "Live",
    phaseBooting: (bp) => `Booting${bp ? ` (${bp})` : ""}…`,
    phaseReconnecting: "Reconnecting…",
    phaseSwitching: "Switching path…",
    phaseWaiting: "Waiting…",
    phaseConnecting: "Connecting…",
    phaseReleased: "Released",
    phaseEnded: "Ended",
    phaseDisconnected: "Disconnected",
    phaseUnavailable: "Unavailable",

    rightsView: "View only",
    rightsInteract: "interact",
    rightsDebug: "debug",
    rightsPending: "pending",
    countdownTitle: "Lease time left",
    countdownLease: (rem) => `Lease ${rem}`,
    countdownOffer: (rem) => `Offer ${rem}`,
    countdownExpired: "expired",
    countdownNone: "No lease info",
    linkTitle: "Link: path, epoch, round trip, reconnects",
    fingerprintLabel: (fp) => `Fingerprint ${fp}`,

    releaseLabel: "Release lease",
    releasingLabel: "Releasing…",
    releasedLabel: "Released",
    releaseConfirm: "Release this lease? The screen session ends and the device returns to the pool.",
    releaseSuccessNote: "Lease released. You can close this tab.",
    releaseFailedNote: (err) => `Release failed: ${err}`,

    overlayWaitingTitle: "Waiting for device owner",
    overlayWaitingDetail: (fp) =>
      fp
        ? `Fingerprint ${fp} · Starts automatically when they click Grant.`
        : "Share the lend link with the owner. Live preview starts on Grant.",
    overlayConnectingTitle: "Connecting…",
    overlayConnectingDetail: "Opening encrypted device screen channel.",
    overlayBootingTitle: "Booting device…",
    overlayBootingDetail: (bp) => (bp ? `Phase: ${bp}` : "Preparing live stream"),
    overlaySwitchingTitle: "Switching path…",
    overlaySwitchingDetail: (p) => (p ? `Target: ${p}` : "Optimizing transport path"),
    overlayReconnectingTitle: "Reconnecting…",
    overlayReconnectingDetail: (r) => (r ? `Holding last frame (${r})` : "Holding last frame"),
    overlayDisconnectedTitle: "Stream disconnected",
    overlayDisconnectedDetail: "The connection to the screen stream closed.",
    overlayWaitingEndedTitle: "Session ended",
    overlayWaitingEndedDetail: "The session ended before live screen video started.",
    overlayReleasedTitle: "Lease released",
    overlayReleasedDetail: "You can close this tab.",

    copyLendLink: "Copy lend link",
    copyLendLinkCopied: "Link copied",
    copyLendLinkFailed: "Clipboard blocked. Copy the lend link from your terminal.",

    deckNavigation: "Navigation",
    deckHardware: "Hardware",
    deckText: "Text Input",
    keyBack: "Back",
    keyBackTitle: "Back (Esc)",
    keyHome: "Home",
    keyHomeTitle: "Home",
    keyRecents: "Recents",
    keyRecentsTitle: "Recent apps",
    keyVolDown: "Vol −",
    keyVolDownTitle: "Volume down",
    keyVolUp: "Vol +",
    keyVolUpTitle: "Volume up",
    keyPower: "Power",
    keyLock: "Lock",
    drawerShowKeyboard: "Keyboard",
    drawerHideKeyboard: "Hide keyboard",
    textPlaceholder: "Type text to send",
    textAria: "Text to send to device",
    textSend: "Send",

    viewOnlyBadge: "View only",
    viewOnlyCopy: "Input controls are disabled for this lease.",
    inspectorHeading: "Live Monitor",
    inspDevice: "Device",
    inspDisplay: "Display",
    inspCodec: "Stream",
    inspLink: "Link",
    inspLease: "Lease",
    inspPortrait: "Portrait",
    inspLandscape: "Landscape",
    inspLocalUSB: "Local USB",
    inspActive: "Active",
    inspPending: "Waiting…",

    diagSummary: "Diagnostics",
    diagRights: "Rights",
    diagLink: "Link",

    inputRefused: (code, msg) => `Last input refused: ${code} ${msg}`.trim(),

    ended: {
      preempted: {
        title: "Session stopped",
        detail: "Device access was revoked or replaced by another session.",
      },
      lease_expired: {
        title: "Lease expired",
        detail: "The lease duration ended and the screen session closed.",
      },
      slot_offline: {
        title: "Device disconnected",
        detail: "The device went offline or its screen stream stopped.",
      },
      cleanup_pending: {
        title: "Device pending cleanup",
        detail: "Previous cleanup could not be confirmed; the device is safely parked until unparked on the host.",
      },
      screen_budget_exhausted: {
        title: "Stream limit reached",
        detail: "This lease reached its screen transfer limit; CLI access may stay active.",
      },
      capability_unsupported: {
        title: "Screen unsupported",
        detail: "This session does not support live screen streaming.",
      },
      wda_unavailable: {
        title: "Screen stream unavailable",
        detail: "WebDriverAgent is unavailable; CLI access may still be active.",
      },
      superseded: {
        title: "Session superseded",
        detail: "The active screen stream moved to a newer generation.",
      },
      internal: {
        title: "Stream interrupted",
        detail: "An unexpected host or transport error closed the screen stream.",
      },
      ok: {
        title: "Session finished",
        detail: "The screen session completed cleanly.",
      },
      owner_revoked: {
        title: "Stopped by device owner",
        detail: "The device owner stopped lending this device.",
      },
      caller_released: {
        title: "Lease released",
        detail: "The session ended cleanly. You can close this tab.",
      },
      fallback: {
        title: "Session ended",
        detail: "The screen session closed.",
      },
    },

    fatal: {
      already_used: {
        title: "Link already used",
        detail: "Run `device-slot screen ui` again to open a fresh session link.",
      },
      released: {
        title: "Lease released",
        detail: "You can close this tab.",
      },
      unreachable: {
        title: "Session no longer running",
        detail: "Run `device-slot screen ui` again to open a fresh session link.",
      },
      exchange_failed: {
        title: "Could not start session",
        detail: "The one-time link was rejected or expired. Request a new link.",
      },
    },
  },
  zh: {
    langAttr: "zh-CN",
    langLabel: "语言",
    title: "device-slot 实时屏幕",
    stageAria: "设备实时画面",
    railAria: "设备硬件控制栏",
    controlsAria: "设备按键控制",

    phaseLive: "实时画面",
    phaseBooting: (bp) => `启动中${bp ? `（${BOOT_PHASE_ZH[bp] ?? bp}）` : ""}…`,
    phaseReconnecting: "正在重连…",
    phaseSwitching: "切换路径…",
    phaseWaiting: "等待授权…",
    phaseConnecting: "连接中…",
    phaseReleased: "已释放",
    phaseEnded: "已结束",
    phaseDisconnected: "已断开",
    phaseUnavailable: "不可用",

    rightsView: "仅查看",
    rightsInteract: "可操作",
    rightsDebug: "调试权限",
    rightsPending: "待确认",
    countdownTitle: "租约剩余时间",
    countdownLease: (rem) => `租约 ${rem}`,
    countdownOffer: (rem) => `邀请 ${rem}`,
    countdownExpired: "已到期",
    countdownNone: "无租约信息",
    linkTitle: "链路状态：路径、代际、延迟与重连次数",
    fingerprintLabel: (fp) => `指纹 ${fp}`,

    releaseLabel: "释放租约",
    releasingLabel: "正在释放…",
    releasedLabel: "已释放",
    releaseConfirm: "确定释放此租约？屏幕会话将立即结束，设备会归还设备池。",
    releaseSuccessNote: "租约已释放，现在可以关闭此标签页。",
    releaseFailedNote: (err) => `释放失败：${err}`,

    overlayWaitingTitle: "等待设备持有人授权",
    overlayWaitingDetail: (fp) =>
      fp ? `指纹 ${fp} · 对方点击“授权”后自动接入画面。` : "请将借出链接发给持有人，对方授权后自动开始投屏。",
    overlayConnectingTitle: "正在连接…",
    overlayConnectingDetail: "正在建立加密设备画面通道。",
    overlayBootingTitle: "正在启动设备…",
    overlayBootingDetail: (bp) => (bp ? `阶段：${BOOT_PHASE_ZH[bp] ?? bp}` : "正在准备实时画面"),
    overlaySwitchingTitle: "正在切换传输路径…",
    overlaySwitchingDetail: (p) => (p ? `目标路径：${p}` : "正在优化连接路径"),
    overlayReconnectingTitle: "正在恢复连接…",
    overlayReconnectingDetail: (r) =>
      r ? `保留上一帧画面（${RECONNECT_REASON_ZH[r] ?? r}）` : "保留上一帧画面",
    overlayDisconnectedTitle: "画面连接已断开",
    overlayDisconnectedDetail: "与本地屏幕通道的连接已关闭。",
    overlayWaitingEndedTitle: "会话已结束",
    overlayWaitingEndedDetail: "在实时画面接入前，本次借用或屏幕会话已结束。",
    overlayReleasedTitle: "租约已释放",
    overlayReleasedDetail: "现在可以安全关闭此标签页。",

    copyLendLink: "复制借出链接",
    copyLendLinkCopied: "已复制链接",
    copyLendLinkFailed: "浏览器拒绝写入剪贴板，请从终端复制借出链接。",

    deckNavigation: "导航按键",
    deckHardware: "硬件按键",
    deckText: "文本输入",
    keyBack: "返回",
    keyBackTitle: "返回 (Esc)",
    keyHome: "主屏",
    keyHomeTitle: "主屏",
    keyRecents: "多任务",
    keyRecentsTitle: "最近任务",
    keyVolDown: "音量 −",
    keyVolDownTitle: "降低音量",
    keyVolUp: "音量 +",
    keyVolUpTitle: "提高音量",
    keyPower: "电源",
    keyLock: "锁屏",
    drawerShowKeyboard: "文本键盘",
    drawerHideKeyboard: "收起键盘",
    textPlaceholder: "输入要发送的文字",
    textAria: "发送到设备的文字",
    textSend: "发送",

    viewOnlyBadge: "仅查看",
    viewOnlyCopy: "此租约仅开放画面监看，已禁用触控与按键输入。",
    inspectorHeading: "实时监看参数",
    inspDevice: "设备",
    inspDisplay: "分辨率",
    inspCodec: "画面流",
    inspLink: "链路",
    inspLease: "租约",
    inspPortrait: "竖屏",
    inspLandscape: "横屏",
    inspLocalUSB: "本地直连",
    inspActive: "使用中",
    inspPending: "等待中…",

    diagSummary: "诊断信息",
    diagRights: "权限",
    diagLink: "链路",

    inputRefused: (code, msg) => `输入被拒绝：${code} ${msg}`.trim(),

    ended: {
      preempted: {
        title: "会话已停止",
        detail: "设备访问权限已被撤销，或已被其他会话接管。",
      },
      lease_expired: {
        title: "租约已到期",
        detail: "借用时长已结束，屏幕会话已自动关闭。",
      },
      slot_offline: {
        title: "设备已断开连接",
        detail: "设备离线或屏幕采集流已中断。",
      },
      cleanup_pending: {
        title: "设备待清理隔离",
        detail: "设备或屏幕清理未能确认，槽位已被安全隔离；需在设备端恢复后重新借用。",
      },
      screen_budget_exhausted: {
        title: "画面传输已达上限",
        detail: "本次租约已达到屏幕传输额度上限，CLI 通道可能仍保持在线。",
      },
      capability_unsupported: {
        title: "不支持实时屏幕",
        detail: "当前会话不支持实时屏幕画面。",
      },
      wda_unavailable: {
        title: "屏幕画面不可用",
        detail: "WebDriverAgent 当前不可用，CLI 调试通道可能仍保持在线。",
      },
      superseded: {
        title: "画面通道已切换",
        detail: "当前屏幕流已被新的通道代际替代。",
      },
      internal: {
        title: "屏幕流异常中断",
        detail: "主机或传输通道发生异常，屏幕会话已关闭。",
      },
      ok: {
        title: "会话已完成",
        detail: "本次屏幕会话已正常结束。",
      },
      owner_revoked: {
        title: "设备持有人已停止借出",
        detail: "设备持有人已撤销本次借出授权。",
      },
      caller_released: {
        title: "租约已释放",
        detail: "本次会话已正常结束，可以关闭此标签页。",
      },
      fallback: {
        title: "会话已结束",
        detail: "屏幕会话已关闭。",
      },
    },

    fatal: {
      already_used: {
        title: "会话链接已失效",
        detail: "此一次性链接已被使用或已过期，请重新运行 device-slot screen ui 获取新链接。",
      },
      released: {
        title: "租约已释放",
        detail: "本次租约已结束，现在可以关闭此标签页。",
      },
      unreachable: {
        title: "屏幕服务已停止",
        detail: "本地屏幕服务已退出，请重新运行 device-slot screen ui 打开新会话。",
      },
      exchange_failed: {
        title: "无法建立屏幕会话",
        detail: "一次性会话链接无效或已过期，请重新打开最新链接。",
      },
    },
  },
};

export function resolveEndCopy(
  lang: ScreenLang,
  code: string | undefined,
  message?: string,
): EndCopyEntry {
  const table = SCREEN_COPY[lang].ended;
  if (code === "capability_unsupported" && message && /wda_unavailable/i.test(message)) {
    return table.wda_unavailable!;
  }
  if (code && Object.prototype.hasOwnProperty.call(table, code)) {
    return table[code]!;
  }
  return table.fallback;
}
