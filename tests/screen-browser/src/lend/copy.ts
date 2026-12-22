import type { Lang } from "../lang.js";

/** What a grant opens on the chosen device. */
export interface Access {
  screen: "use" | "watch" | "none";
  apps: "android" | "ios" | "none";
  shell: boolean;
}

export type Failure = "retry" | { raw: string };

/** Who asks, for what, for how long. */
export interface Ask {
  /** The name the borrower claims; empty when they gave none. */
  claimed: string;
  rights: string;
  seconds: number;
}

export interface EndedCopy {
  /** `device` is empty when nothing was lent. */
  heading: (device: string) => string;
  summary: string;
}

export interface LendCopy {
  htmlLang: string;
  language: string;
  separator: string;
  loading: string;
  connecting: string;
  connectingDetail: string;
  authHeading: string;
  authDetail: string;
  authHint: string;

  ask: (a: Ask) => string;
  until: (hhmm: string, askedSeconds: number) => string;
  checkFingerprint: string;
  rightsHeading: string;
  canScreen: Record<Access["screen"], string>;
  canApps: Record<Access["apps"], string>;
  canShell: (yes: boolean) => string;
  cannotInstallOrRun: string;
  canReadInfo: string;
  consent: Record<"debug" | "interact" | "view" | "info", string>;
  virtualNotice: Record<"emulator" | "simulator" | "unselected", string>;

  pickerHeading: string;
  pickerChanged: string;
  filter: (platform: string, kind: string, screen: boolean) => string;
  noDevice: string;
  noMatchingDevice: string;
  discoveryFailed: (raw: string) => string;
  kinds: Record<"physical" | "virtual", string>;
  deviceStatus: Record<
    "noScreen" | "screenRequired" | "boots" | "virtualBusy" | "busy" | "unauthorized" | "offline" | "unavailable",
    string
  >;
  setupHeading: string;
  setupRun: (device: string) => string;
  setupUnlock: (device: string) => string;
  setupDeveloperMode: (device: string) => string;
  copy: string;
  copied: string;
  requestDetails: string;
  broker: string;
  advisory: string;
  none: string;

  keepAwake: string;
  deny: string;
  denying: string;
  pickFirst: string;
  grant: (device: string, access: Access) => string;
  granting: string;
  cancel: string;
  cancelling: string;
  stop: string;
  stopNow: string;
  stopping: string;
  failure: (f: Failure) => string;

  grantingHeading: (device: string) => string;
  grantingDetail: string;
  activeHeading: (device: string) => string;
  activeAccess: (a: Access, screenPending: boolean) => string;
  reclaimedAt: (hhmm: string) => string;
  activeFoot: string;
  linkLive: (rttMs: number) => string;
  linkReconnecting: string;
  linkEnded: string;
  path: string;
  paths: Record<string, string>;
  linkHistory: string;
  linkCounts: (reconnects: number, switches: number) => string;
  screen: string;
  screenReady: string;
  screenStarting: string;
  screenFailed: (code: string) => string;
  awake: string;
  awakeStatus: Record<string, string>;
  awakeWarn: string;
  borrowerFingerprint: string;
  lease: string;
  leaseValue: (id: string, fence: number) => string;

  details: string;
  lentFor: (span: string) => string;
  span: (seconds: number) => string;
  endedAt: string;
  endedCause: string;
  endedDetail: string;
  endedTiming: string;
  endedOwnerAttr: string;
  endedCallerAttr: string;
  ended: Record<string, EndedCopy>;
}

const same = (heading: string, summary: string): EndedCopy => ({ heading: () => heading, summary });

function zhSpan(seconds: number): string {
  const h = Math.floor(seconds / 3600);
  const m = Math.floor((seconds % 3600) / 60);
  const s = Math.floor(seconds % 60);
  const parts = [h && `${h} 小时`, m && `${m} 分钟`, !h && s && `${s} 秒`].filter(Boolean);
  return parts.join(" ") || "0 秒";
}

function enSpan(seconds: number): string {
  const unit = (n: number, name: string) => (n ? `${n} ${name}${n === 1 ? "" : "s"}` : "");
  const h = Math.floor(seconds / 3600);
  const parts = [
    unit(h, "hour"),
    unit(Math.floor((seconds % 3600) / 60), "minute"),
    h ? "" : unit(Math.floor(seconds % 60), "second"),
  ].filter(Boolean);
  return parts.join(" ") || "0 seconds";
}

const zh: LendCopy = {
  htmlLang: "zh-CN",
  language: "语言",
  separator: "，",
  loading: "正在读取借用请求",
  connecting: "正在连接对方",
  connectingDetail: "正在建立加密连接，核对邀请的指纹。现在还没有共享任何东西。",
  authHeading: "这个页面已经失效",
  authDetail: "关闭或刷新页面不会同意、拒绝或收回借用。",
  authHint: "设备正在借出的话，从访达打开 device-slot Approver，或在终端运行 device-slot lend status，就能回到控制页面。还没同意的话，再点一次对方发来的链接。",

  ask: ({ claimed, rights, seconds }) => {
    const who = claimed ? `自称“${claimed}”的人` : "有人";
    const span = zhSpan(seconds);
    if (rights === "view") return `${who}想看你的设备屏幕 ${span}`;
    if (rights === "info") return `${who}想读取你的设备信息 ${span}`;
    return `${who}想借用你的设备 ${span}`;
  },
  until: (hhmm, asked) =>
    `${hhmm} 自动收回，不能续期` + (asked ? `。对方想要 ${zhSpan(asked)}，已按你的上限缩短` : ""),
  checkFingerprint: "先核对指纹，和对方发给你的一致再继续",
  rightsHeading: "对方可以",
  canScreen: { use: "查看并操作屏幕", watch: "只能看屏幕，不能操作", none: "看不到实时屏幕画面" },
  canApps: {
    android: "安装应用，读取应用数据",
    ios: "安装和启动应用，读写应用数据，看日志和截图",
    none: "不能安装应用",
  },
  canShell: (yes) => (yes ? "在设备上运行任意命令" : "不能在设备上运行任意命令"),
  cannotInstallOrRun: "不能安装应用，不能运行命令",
  canReadInfo: "只能查看型号、系统版本等信息",
  consent: {
    debug: "对方电脑账号下的任何程序都能使用这些权限。收回后，装上的应用和改动仍会留在设备上。",
    interact: "对方电脑账号下的任何程序都能使用这些权限。屏幕上出现的通知和消息，对方也会看到。",
    view: "屏幕上出现的通知和消息，对方也会看到。",
    info: "对方看不到屏幕，也不能操作设备。",
  },
  virtualNotice: {
    emulator: "选了模拟器：对方还能访问这台 Mac 的本机回环服务。",
    simulator: "选了模拟器：对方能以你的本机用户身份在这台 Mac 上运行程序。",
    unselected: "如果选模拟器，对方还会接触到这台 Mac。",
  },

  pickerHeading: "借出哪一台",
  pickerChanged: "设备变了，请重新选",
  filter: (platform, kind, screen) => {
    const what = [platform, kind === "simulator" ? "模拟器" : kind === "physical" ? "真机" : ""].filter(Boolean);
    const only = what.length ? `对方只要 ${what.join(" ")}` : "";
    return [only, screen ? "需要屏幕画面" : ""].filter(Boolean).join("，");
  },
  noDevice: "还没找到设备。用数据线连上手机，或者启动一个模拟器，这里会自动出现。",
  noMatchingDevice: "还没找到符合要求的设备，连上后会自动出现。没有的话，点“拒绝”告诉对方。",
  discoveryFailed: (raw) => `查找设备时出错：${raw}`,
  kinds: { physical: "真机", virtual: "模拟器" },
  deviceStatus: {
    noScreen: "不含屏幕画面",
    screenRequired: "还不能共享屏幕",
    boots: "借出时启动",
    virtualBusy: "另一台模拟器正在借出",
    busy: "正在使用中",
    unauthorized: "先在手机上允许 USB 调试",
    offline: "连接断开了，重新插拔试试",
    unavailable: "暂时不能借出",
  },
  setupHeading: "怎样连 iPhone 的画面一起借出",
  setupRun: (d) => `${d}：先在终端运行`,
  setupUnlock: (d) => `${d}：先解锁`,
  setupDeveloperMode: (d) => `${d}：先在“设置 > 隐私与安全性”里打开开发者模式`,
  copy: "复制",
  copied: "已复制",
  requestDetails: "请求详情",
  broker: "中继服务",
  advisory: "对方说要运行（未验证）",
  none: "无",

  keepAwake: "借出期间不让这台 Mac 休眠（合盖除外）",
  deny: "拒绝",
  denying: "正在拒绝",
  pickFirst: "先选择一台设备",
  grant: (d, a) => {
    if (a.apps === "none") {
      if (a.screen === "use") return `借出 ${d}，仅操作屏幕`;
      return a.screen === "watch" ? `借出 ${d}，仅观看` : `借出 ${d}，仅设备信息`;
    }
    return a.screen === "none" ? `借出 ${d}，不含画面` : `借出 ${d}`;
  },
  granting: "正在借出",
  cancel: "取消",
  cancelling: "正在取消",
  stop: "停止",
  stopNow: "立即收回",
  stopping: "正在收回",
  failure: (f) =>
    f === "retry"
      ? "和本机 device-slot 的连接断了，正在重试。按钮仍然可以用。"
      : `没有成功，请再试一次（${f.raw}）`,

  grantingHeading: (d) => (d ? `正在借出 ${d}` : "正在借出"),
  grantingDetail: "正在等对方的电脑确认",
  activeHeading: (d) => `${d} 正在借出`,
  activeAccess: (a, pending) => {
    if (a.apps === "none" && a.screen === "none") return pending ? "暂时没有屏幕画面" : "对方只能查看设备信息";
    if (a.screen === "watch") return "对方只能看屏幕";
    const can = [
      a.screen === "use" ? "操作屏幕" : "",
      a.apps !== "none" ? "安装应用" : "",
      a.shell ? "运行命令" : "",
      a.apps === "ios" ? "看日志" : "",
    ].filter(Boolean);
    return `对方可以${can.join("、")}` + (pending ? "，暂时没有屏幕画面" : "");
  },
  reclaimedAt: (hhmm) => `${hhmm} 收回`,
  activeFoot: "关闭这个页面不会收回设备。想再打开，用访达里的 device-slot Approver。",
  linkLive: (rtt) => (rtt ? `连接正常，${rtt} ms` : "连接正常"),
  linkReconnecting: "正在重连",
  linkEnded: "连接已断开",
  path: "连接方式",
  paths: { direct_lan: "局域网直连", direct_p2p: "点对点直连", turn_udp: "经你的中转服务器", relay: "经中继服务" },
  linkHistory: "连接变化",
  linkCounts: (r, s) => [r && `重连 ${r} 次`, s && `切换 ${s} 次`].filter(Boolean).join("，") || "无",
  screen: "屏幕画面",
  screenReady: "可用",
  screenStarting: "正在准备",
  screenFailed: (code) => `不可用（${code}）`,
  awake: "Mac 休眠",
  awakeStatus: {
    off: "没有阻止",
    starting: "正在阻止",
    active: "已阻止",
    ended: "阻止已中断",
    unavailable: "阻止失败",
  },
  awakeWarn: "这台 Mac 可能会休眠，休眠后借出会中断",
  borrowerFingerprint: "对方指纹",
  lease: "借用编号",
  leaseValue: (id, fence) => `${id}，第 ${fence} 次`,

  details: "详情",
  lentFor: (span) => `借出了 ${span}。`,
  span: zhSpan,
  endedAt: "结束时间",
  endedCause: "原因代码",
  endedDetail: "原始信息",
  endedTiming: "建立连接用时",
  endedOwnerAttr: "本机连接记录",
  endedCallerAttr: "对方连接记录",
  ended: {
    caller_released: {
      heading: (d) => (d ? `对方归还了 ${d}` : "对方已归还设备"),
      summary: "对方已无法访问，可以关闭这个页面。",
    },
    owner_revoked: {
      heading: (d) => (d ? `已收回 ${d}` : "已停止，没有借出设备"),
      summary: "对方已无法访问，可以关闭这个页面。",
    },
    expired: {
      heading: (d) => (d ? `到时间了，已收回 ${d}` : "到时间了，已收回设备"),
      summary: "对方已无法访问，可以关闭这个页面。",
    },
    liveness_lost: same("和对方失去了联系", "30 秒没有收到对方的回应，借用已自动结束。"),
    path_negotiation_lost: same("没能连上对方", "两台电脑没有谈妥连接方式，借用已取消。请对方重新发起。"),
    transport_error: same("连接出错，借用已结束", "对方已无法访问。需要继续的话，请对方重新发起。"),
    broker_closed: same("中继服务断开了", "借用已结束，对方已无法访问。需要继续的话，请对方重新发起。"),
    interrupted: same("借用被中断", "这台 Mac 上的 device-slot 停止了，对方已无法访问。"),
    disconnected: same("连接断开了", "借用已结束，对方已无法访问。需要继续的话，请对方重新发起。"),
    denied: same("已拒绝", "没有借出任何设备，对方会收到通知。"),
    cancelled: same("已取消", "没有借出任何设备。链接过期前，还可以再点开它。"),
    offer_expired: same("邀请过期了", "没有借出任何设备。请对方重新发一个链接。"),
    caller_gone: same("对方已经不在等了", "对方停止了等待，或者这个链接已经用过。请对方重新发起。"),
    broker_unreachable: same("连不上中继服务", "检查这台 Mac 的网络，再点一次链接。"),
    tls_pin_failed: same("安全校验没有通过", "对方的密钥和邀请对不上，连接已断开，没有借出任何设备。请和对方确认链接。"),
    superseded: same("这个邀请已经用过", "请对方重新发一个链接。"),
    lend_route_occupied: same(
      "这个邀请正在另一处处理",
      "如果是误开，关掉那边的页面，等一分多钟，再点开同一个链接。",
    ),
    broker_rate_limited: same("中继服务现在太忙", "稍等片刻，再点开同一个链接。"),
    local_duplicate: same("这个邀请已经打开了", "切换到这台 Mac 上已经打开的页面继续。"),
    own_invitation: same("这是你自己发起的邀请", "把链接发给设备主人，不要在发起借用的电脑上打开。"),
    resource_locked: same("设备正被别的任务占着", "稍等片刻，再点一次链接。"),
    cleanup_pending: same("设备还没清理完", "上次借用没有正常收尾，设备已被隔离。先在终端运行 device-slot unpark。"),
    failed: same("借出失败", "没有完成这次借用。原因在下面的详情里。"),
    fallback: same("借用已结束", "对方已无法访问，可以关闭这个页面。"),
  },
};

const en: LendCopy = {
  htmlLang: "en",
  language: "Language",
  separator: ", ",
  loading: "Reading the request",
  connecting: "Connecting to the borrower",
  connectingDetail: "Setting up an encrypted connection and checking the invitation. Nothing is shared yet.",
  authHeading: "This page is no longer valid",
  authDetail: "Closing or reloading a page never approves, denies or ends a loan.",
  authHint: "If a device is on loan, open device-slot Approver in Finder or run device-slot lend status in Terminal to get its controls back. If you have not approved yet, open the borrower’s link again.",

  ask: ({ claimed, rights, seconds }) => {
    const who = claimed ? `Someone claiming to be “${claimed}”` : "Someone";
    const span = enSpan(seconds);
    if (rights === "view") return `${who} wants to watch your device’s screen for ${span}`;
    if (rights === "info") return `${who} wants to read your device’s details for ${span}`;
    return `${who} wants to borrow your device for ${span}`;
  },
  until: (hhmm, asked) =>
    `Returns to you at ${hhmm} and cannot be extended` +
    (asked ? `. They asked for ${enSpan(asked)}; your limit is shorter` : ""),
  checkFingerprint: "Continue only if this matches the fingerprint they sent you",
  rightsHeading: "They will be able to",
  canScreen: {
    use: "See and use the screen",
    watch: "Watch the screen, not touch it",
    none: "No live screen",
  },
  canApps: {
    android: "Install apps and read app data",
    ios: "Install and open apps, read and write app data, see logs and screenshots",
    none: "No installing apps",
  },
  canShell: (yes) => (yes ? "Run any command on the device" : "No running commands on the device"),
  cannotInstallOrRun: "No installing apps, no running commands",
  canReadInfo: "Only see the model, system version and similar details",
  consent: {
    debug:
      "Any program under the borrower’s computer account can use this access. Installed apps and changes stay on the device after the loan.",
    interact:
      "Any program under the borrower’s computer account can use this access. They also see notifications and messages that appear on the screen.",
    view: "They also see notifications and messages that appear on the screen.",
    info: "They cannot see the screen or control the device.",
  },
  virtualNotice: {
    emulator: "Emulator picked: they can also reach loopback services on this Mac.",
    simulator: "Simulator picked: they can run programs on this Mac as you.",
    unselected: "Picking an emulator or simulator also exposes this Mac.",
  },

  pickerHeading: "Which device",
  pickerChanged: "Device changed, pick again",
  filter: (platform, kind, screen) => {
    const what = [kind === "simulator" ? "simulated" : kind === "physical" ? "physical" : "", platform].filter(Boolean);
    const only = what.length ? `They need a ${what.join(" ")} device` : "";
    if (!screen) return only;
    return only ? `${only} with its screen` : "They need the screen";
  },
  noDevice: "No device found yet. Plug in a phone or start a simulator, and it appears here.",
  noMatchingDevice: "No matching device yet. It appears here once connected. If you have none, choose Deny.",
  discoveryFailed: (raw) => `Looking for devices failed: ${raw}`,
  kinds: { physical: "physical", virtual: "simulator" },
  deviceStatus: {
    noScreen: "without screen",
    screenRequired: "cannot share its screen yet",
    boots: "starts when lent",
    virtualBusy: "another simulator is on loan",
    busy: "in use",
    unauthorized: "allow USB debugging on the phone first",
    offline: "disconnected, plug it in again",
    unavailable: "not available right now",
  },
  setupHeading: "How to lend an iPhone with its screen",
  setupRun: (d) => `${d}: first run this in Terminal`,
  setupUnlock: (d) => `${d}: unlock it first`,
  setupDeveloperMode: (d) => `${d}: first turn on Developer Mode in Settings > Privacy & Security`,
  copy: "Copy",
  copied: "Copied",
  requestDetails: "Request details",
  broker: "Relay service",
  advisory: "They say they will run (unverified)",
  none: "None",

  keepAwake: "Keep this Mac awake during the loan (unless the lid is closed)",
  deny: "Deny",
  denying: "Denying",
  pickFirst: "Pick a device first",
  grant: (d, a) => {
    if (a.apps === "none") {
      if (a.screen === "use") return `Lend ${d}, screen only`;
      return a.screen === "watch" ? `Lend ${d}, watch only` : `Lend ${d}, details only`;
    }
    return a.screen === "none" ? `Lend ${d}, without screen` : `Lend ${d}`;
  },
  granting: "Lending",
  cancel: "Cancel",
  cancelling: "Cancelling",
  stop: "Stop",
  stopNow: "Take it back now",
  stopping: "Taking it back",
  failure: (f) =>
    f === "retry"
      ? "Lost contact with device-slot on this Mac, retrying. The buttons still work."
      : `That did not work. Try again (${f.raw})`,

  grantingHeading: (d) => (d ? `Lending ${d}` : "Lending"),
  grantingDetail: "Waiting for the borrower’s computer to confirm",
  activeHeading: (d) => `${d} is on loan`,
  activeAccess: (a, pending) => {
    if (a.apps === "none" && a.screen === "none") {
      return pending ? "The screen is not available right now" : "They can only see device details";
    }
    if (a.screen === "watch") return "They can only watch the screen";
    const can = [
      a.screen === "use" ? "use the screen" : "",
      a.apps !== "none" ? "install apps" : "",
      a.shell ? "run commands" : "",
      a.apps === "ios" ? "see logs" : "",
    ].filter(Boolean);
    return `They can ${can.join(", ")}` + (pending ? "; no screen right now" : "");
  },
  reclaimedAt: (hhmm) => `Returns at ${hhmm}`,
  activeFoot: "Closing this page does not end the loan. To open it again, use device-slot Approver in Finder.",
  linkLive: (rtt) => (rtt ? `Connected, ${rtt} ms` : "Connected"),
  linkReconnecting: "Reconnecting",
  linkEnded: "Disconnected",
  path: "Connection",
  paths: {
    direct_lan: "Direct, same network",
    direct_p2p: "Direct, over the internet",
    turn_udp: "Through your relay",
    relay: "Through the relay service",
  },
  linkHistory: "Changes",
  linkCounts: (r, s) => [r && `reconnected ${r}×`, s && `switched ${s}×`].filter(Boolean).join(", ") || "None",
  screen: "Screen",
  screenReady: "Available",
  screenStarting: "Getting ready",
  screenFailed: (code) => `Not available (${code})`,
  awake: "Mac sleep",
  awakeStatus: {
    off: "Not prevented",
    starting: "Starting to prevent",
    active: "Prevented",
    ended: "No longer prevented",
    unavailable: "Could not prevent",
  },
  awakeWarn: "This Mac may go to sleep, and that would cut the loan off",
  borrowerFingerprint: "Their fingerprint",
  lease: "Loan ID",
  leaseValue: (id, fence) => `${id}, no. ${fence}`,

  details: "Details",
  lentFor: (span) => `On loan for ${span}. `,
  span: enSpan,
  endedAt: "Ended at",
  endedCause: "Reason code",
  endedDetail: "Raw message",
  endedTiming: "Connection setup",
  endedOwnerAttr: "This Mac’s record",
  endedCallerAttr: "Their record",
  ended: {
    caller_released: {
      heading: (d) => (d ? `${d} was returned` : "The device was returned"),
      summary: "They no longer have access. You can close this page.",
    },
    owner_revoked: {
      heading: (d) => (d ? `You took back ${d}` : "Stopped, nothing was lent"),
      summary: "They no longer have access. You can close this page.",
    },
    expired: {
      heading: (d) => (d ? `Time is up, ${d} is yours again` : "Time is up, the device is yours again"),
      summary: "They no longer have access. You can close this page.",
    },
    liveness_lost: same("Lost contact with the borrower", "They did not respond for 30 seconds, so the loan ended."),
    path_negotiation_lost: same(
      "Could not connect to the borrower",
      "The two computers did not agree on a connection, so the loan was cancelled. Ask them to start again.",
    ),
    transport_error: same(
      "The connection failed and the loan ended",
      "They no longer have access. To continue, ask them to start again.",
    ),
    broker_closed: same(
      "The relay service disconnected",
      "The loan ended and they no longer have access. To continue, ask them to start again.",
    ),
    interrupted: same("The loan was interrupted", "device-slot stopped on this Mac. They no longer have access."),
    disconnected: same(
      "The connection dropped",
      "The loan ended and they no longer have access. To continue, ask them to start again.",
    ),
    denied: same("Request denied", "Nothing was lent. They will be told."),
    cancelled: same("Cancelled", "Nothing was lent. You can open the link again until it expires."),
    offer_expired: same("The invitation expired", "Nothing was lent. Ask them for a new link."),
    caller_gone: same(
      "They are no longer waiting",
      "They stopped waiting, or this link was already used. Ask them to start again.",
    ),
    broker_unreachable: same("Could not reach the relay service", "Check this Mac’s network and open the link again."),
    tls_pin_failed: same(
      "The security check failed",
      "Their key does not match the invitation. The connection was closed and nothing was lent. Check the link with them.",
    ),
    superseded: same("This invitation was already used", "Ask them for a new link."),
    lend_route_occupied: same(
      "This invitation is open somewhere else",
      "If that was a mistake, close that page, wait a little over a minute and open the same link again.",
    ),
    broker_rate_limited: same("The relay service is overloaded", "Wait a moment and open the same link again."),
    local_duplicate: same("This invitation is already open", "Continue in the page already open on this Mac."),
    own_invitation: same(
      "This is your own invitation",
      "Send the link to the device’s owner. Do not open it on the computer that asked.",
    ),
    resource_locked: same("Another task is using the devices", "Wait a moment and open the link again."),
    cleanup_pending: same(
      "The device is not cleaned up yet",
      "The last loan did not finish properly and the device is set aside. Run device-slot unpark in Terminal first.",
    ),
    failed: same("Lending failed", "The loan could not be completed. The reason is in the details below."),
    fallback: same("The loan ended", "They no longer have access. You can close this page."),
  },
};

export const COPY: Record<Lang, LendCopy> = { zh, en };
