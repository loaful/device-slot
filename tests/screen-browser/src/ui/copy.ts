/**
 * Every word on the preview page, in both languages. Wire codes never reach
 * the page as text: they map to a sentence here, and the raw code stays in the
 * technical details.
 */
import type { Lang } from "../lang.js";
import type { LinkFacts, LinkPath } from "../shell.js";
import type { EndReason, FatalKind, ScreenPhase } from "./model.js";

export interface Message {
  title: string;
  detail: string;
}

export interface ScreenCopy {
  langAttr: string;
  title: string;
  screenAria: string;
  keysAria: string;

  live: string;
  viewOnly: string;
  timeLeft: string;
  fallbackDevice: string;

  connecting: Message;
  /** `status` is the header line; the message tells the borrower what to do. */
  waiting: Message & { status: string };
  waitingWithoutLink: Message;
  booting: Message;
  switching: string;
  reconnecting: string;
  released: Message;
  endedWaiting: Message;
  disconnected: Message;
  ended: Record<string, Message> & { fallback: Message };
  fatal: Record<FatalKind, Message>;

  copyLink: string;
  linkCopied: string;
  copyFailed: string;
  fingerprint: string;

  returnDevice: string;
  returning: string;
  returnTitle: (device: string) => string;
  returnDetail: (borrowed: boolean) => string;
  returnCancel: string;
  returnConfirm: string;
  returnFailed: (err: string) => string;

  keys: Record<"back" | "home" | "recents" | "volumeUp" | "volumeDown" | "power" | "lock" | "type", string>;
  typeAria: string;
  typePlaceholder: string;
  typeClose: string;
  typeSend: string;
  inputRefused: (code: string) => string;

  details: string;
  detailsAria: (summary: string) => string;
  linkPaused: string;
  factPath: string;
  factRtt: string;
  factHistory: string;
  none: string;
  factPicture: string;
  factRights: string;
  factLease: string;
  paths: Record<LinkPath, string>;
  localPath: string;
  linkHistory: (link: LinkFacts) => string;
  rights: Record<string, string>;
  language: string;
  raw: string;
}

export const SCREEN_COPY: Record<Lang, ScreenCopy> = {
  zh: {
    langAttr: "zh-CN",
    title: "设备屏幕",
    screenAria: "设备屏幕，可用鼠标和键盘操作",
    keysAria: "设备按键",

    live: "画面已连接",
    viewOnly: "仅观看",
    timeLeft: "还剩",
    fallbackDevice: "设备",

    connecting: { title: "正在连接", detail: "连上后，画面会出现在这里" },
    waiting: { status: "等待设备主人同意", title: "把链接发给设备主人", detail: "对方同意后，画面会出现在这里" },
    waitingWithoutLink: { title: "等待设备主人同意", detail: "对方同意后，画面会出现在这里" },
    booting: { title: "正在启动设备", detail: "可能需要一两分钟" },
    switching: "正在切换连接",
    reconnecting: "正在重连，画面已暂停",
    released: { title: "设备已归还", detail: "可以关闭这个标签页" },
    endedWaiting: { title: "借用没有开始", detail: "邀请已结束。需要的话，重新发起一次借用" },
    disconnected: { title: "画面已断开", detail: "本机的 device-slot 已停止提供画面" },
    ended: {
      preempted: { title: "设备已被收回", detail: "设备主人收回了设备，或另一个会话接管了它" },
      owner_revoked: { title: "设备主人收回了设备", detail: "需要继续的话，重新发起一次借用" },
      lease_expired: { title: "借用时间到了", detail: "需要继续的话，重新发起一次借用" },
      not_found: { title: "这个链接已失效", detail: "远端设备已不再等待认领（可能已被使用、停止或设备离线），请重新生成链接" },
      device_code_expired: { title: "链接已过期", detail: "超过认领有效时间，请重新生成链接" },
      lend_route_occupied: { title: "链接正在被使用", detail: "另一个连接正在处理这个链接，请稍后再试或重新生成链接" },
      broker_unreachable: { title: "连接中断或连不上中继服务", detail: "远端提前断开了连接，或无法连上中继服务。请检查远端设备状态后重新生成链接" },
      broker_rate_limited: { title: "中继服务繁忙", detail: "中继服务暂时限流或达到上限，请稍后再试" },
      lease_not_approved: { title: "连接未获同意或已取消", detail: "设备主人未同意，或本次连接已取消" },
      approval_binding_failed: { title: "安全校验失败", detail: "远端身份或授权校验未通过，请重新生成链接" },
      resource_locked: { title: "设备正忙", detail: "远端设备当前被占用，请稍后再试" },
      slot_offline: { title: "设备断开了连接", detail: "检查设备是否还连着电脑、有没有关机" },
      cleanup_pending: { title: "设备暂时不能借用", detail: "上次借用没有清理干净，需要在设备所在的电脑上恢复" },
      screen_budget_exhausted: { title: "画面流量用完了", detail: "这次借用的画面流量有上限。命令行可能仍然可用" },
      capability_unsupported: { title: "这台设备不能显示画面", detail: "命令行可能仍然可用" },
      wda_unavailable: { title: "暂时看不到画面", detail: "iOS 的屏幕组件没有启动。命令行可能仍然可用" },
      superseded: { title: "画面在别处打开了", detail: "关闭这个标签页，回到新打开的那个" },
      internal: { title: "画面意外中断", detail: "重新运行 device-slot screen ui 再试一次" },
      ok: { title: "借用已结束", detail: "可以关闭这个标签页" },
      caller_released: { title: "设备已归还", detail: "可以关闭这个标签页" },
      fallback: { title: "借用已结束", detail: "需要继续的话，重新发起一次借用" },
    },
    fatal: {
      already_used: { title: "这个链接已经用过了", detail: "重新运行 device-slot screen ui，会得到新链接" },
      released: { title: "设备已归还", detail: "可以关闭这个标签页" },
      unreachable: { title: "屏幕服务已停止", detail: "重新运行 device-slot screen ui，会得到新链接" },
      exchange_failed: { title: "打不开这个链接", detail: "它可能已过期。重新运行 device-slot screen ui，会得到新链接" },
    },

    copyLink: "复制链接",
    linkCopied: "已复制",
    copyFailed: "浏览器不允许复制，请从终端复制链接",
    fingerprint: "你的指纹，供对方核对",

    returnDevice: "归还设备",
    returning: "正在归还",
    returnTitle: (d) => `归还 ${d}？`,
    returnDetail: (borrowed) =>
      borrowed ? "画面会立即断开。想再用，需要对方重新同意。" : "画面会立即断开，别人就可以使用这台设备了。",
    returnCancel: "继续使用",
    returnConfirm: "归还",
    returnFailed: (err) => `没有归还成功，请再试一次（${err}）`,

    keys: {
      back: "返回 (Esc)",
      home: "主屏幕",
      recents: "最近任务",
      volumeUp: "音量加",
      volumeDown: "音量减",
      power: "电源",
      lock: "锁定",
      type: "输入文字",
    },
    typeAria: "要输入到设备的文字",
    typePlaceholder: "先点一下设备上的输入框",
    typeClose: "关闭",
    typeSend: "输入到设备",
    inputRefused: (code) => `设备没有接受刚才的操作（${code}）`,

    details: "详情",
    detailsAria: (s) => `连接详情，${s}`,
    linkPaused: "重连中",
    factPath: "连接",
    factRtt: "往返延迟",
    factHistory: "连接变化",
    none: "暂无",
    factPicture: "画面",
    factRights: "权限",
    factLease: "借用编号",
    paths: { direct_lan: "局域网直连", direct_p2p: "点对点直连", turn_udp: "经对方的中转服务器", relay: "经中继服务" },
    localPath: "本机",
    linkHistory: (l) =>
      [l.reconnects ? `重连 ${l.reconnects} 次` : "", l.switches ? `切换 ${l.switches} 次` : ""]
        .filter(Boolean)
        .join("，"),
    rights: { view: "仅观看", interact: "查看与操作", debug: "查看、操作与调试" },
    language: "语言",
    raw: "技术信息",
  },
  en: {
    langAttr: "en",
    title: "Device screen",
    screenAria: "Device screen, use the mouse and keyboard",
    keysAria: "Device keys",

    live: "Live",
    viewOnly: "View only",
    timeLeft: "Left",
    fallbackDevice: "Device",

    connecting: { title: "Connecting", detail: "The picture appears here once connected" },
    waiting: {
      status: "Waiting for the owner",
      title: "Send the link to the owner",
      detail: "The picture appears here once they agree",
    },
    waitingWithoutLink: { title: "Waiting for the owner", detail: "The picture appears here once they agree" },
    booting: { title: "Starting the device", detail: "This can take a minute or two" },
    switching: "Switching connection",
    reconnecting: "Reconnecting, picture paused",
    released: { title: "Device returned", detail: "You can close this tab" },
    endedWaiting: { title: "The loan never started", detail: "The invitation ended. Ask to borrow again if you still need it" },
    disconnected: { title: "Picture disconnected", detail: "device-slot stopped serving it on this computer" },
    ended: {
      preempted: { title: "Device taken back", detail: "The owner took it back, or another session took over" },
      owner_revoked: { title: "The owner took the device back", detail: "Ask to borrow again if you still need it" },
      lease_expired: { title: "Time is up", detail: "Ask to borrow again if you still need it" },
      not_found: { title: "This link is no longer active", detail: "No remote device is waiting for this link (it may have been used, stopped, or disconnected). Ask for a new link" },
      device_code_expired: { title: "Link expired", detail: "The claim window has ended. Ask for a new link" },
      lend_route_occupied: { title: "Link already in use", detail: "Another connection is already claiming this link. Ask for a new link if needed" },
      broker_unreachable: { title: "Connection interrupted", detail: "The remote host disconnected before the session started, or the relay could not be reached. Ask for a new link" },
      broker_rate_limited: { title: "Relay service busy", detail: "The relay is temporarily rate-limiting or at capacity. Try again in a moment" },
      lease_not_approved: { title: "Connection not approved", detail: "The owner declined or the connection was cancelled" },
      approval_binding_failed: { title: "Verification failed", detail: "Remote identity or grant verification failed. Ask for a new link" },
      resource_locked: { title: "Device is busy", detail: "The remote device is currently in use. Try again later" },
      slot_offline: { title: "Device disconnected", detail: "Check that it is still plugged in and switched on" },
      cleanup_pending: { title: "Device not available", detail: "The last loan was not cleaned up. Restore it on the computer it is attached to" },
      screen_budget_exhausted: { title: "Picture data used up", detail: "Each loan has a picture limit. The command line may still work" },
      capability_unsupported: { title: "No picture for this device", detail: "The command line may still work" },
      wda_unavailable: { title: "No picture right now", detail: "The iOS screen component did not start. The command line may still work" },
      superseded: { title: "Opened somewhere else", detail: "Close this tab and use the newer one" },
      internal: { title: "Picture interrupted", detail: "Run device-slot screen ui to try again" },
      ok: { title: "Loan finished", detail: "You can close this tab" },
      caller_released: { title: "Device returned", detail: "You can close this tab" },
      fallback: { title: "Loan finished", detail: "Ask to borrow again if you still need it" },
    },
    fatal: {
      already_used: { title: "This link was already used", detail: "Run device-slot screen ui to get a new one" },
      released: { title: "Device returned", detail: "You can close this tab" },
      unreachable: { title: "Screen service stopped", detail: "Run device-slot screen ui to get a new link" },
      exchange_failed: { title: "This link does not open", detail: "It may have expired. Run device-slot screen ui to get a new one" },
    },

    copyLink: "Copy link",
    linkCopied: "Copied",
    copyFailed: "The browser blocked copying. Copy the link from your terminal",
    fingerprint: "Your fingerprint, for them to check",

    returnDevice: "Return",
    returning: "Returning",
    returnTitle: (d) => `Return ${d}?`,
    returnDetail: (borrowed) =>
      borrowed
        ? "The picture stops right away. To use it again, the owner has to agree again."
        : "The picture stops right away and others can use the device.",
    returnCancel: "Keep using",
    returnConfirm: "Return",
    returnFailed: (err) => `The device was not returned. Try again (${err})`,

    keys: {
      back: "Back (Esc)",
      home: "Home",
      recents: "Recent apps",
      volumeUp: "Volume up",
      volumeDown: "Volume down",
      power: "Power",
      lock: "Lock",
      type: "Type text",
    },
    typeAria: "Text to type on the device",
    typePlaceholder: "Tap a text field on the device first",
    typeClose: "Close",
    typeSend: "Type on device",
    inputRefused: (code) => `The device did not accept that (${code})`,

    details: "Details",
    detailsAria: (s) => `Connection details, ${s}`,
    linkPaused: "Paused",
    factPath: "Connection",
    factRtt: "Round trip",
    factHistory: "Changes",
    none: "None yet",
    factPicture: "Picture",
    factRights: "Access",
    factLease: "Loan ID",
    paths: { direct_lan: "Direct, same network", direct_p2p: "Direct, over the internet", turn_udp: "Through the owner's relay", relay: "Through the relay service" },
    localPath: "This computer",
    linkHistory: (l) =>
      [
        l.reconnects ? `reconnected ${l.reconnects}×` : "",
        l.switches ? `switched ${l.switches}×` : "",
      ]
        .filter(Boolean)
        .join(", "),
    rights: { view: "View only", interact: "View and control", debug: "View, control and debug" },
    language: "Language",
    raw: "Technical details",
  },
};

export function endMessage(lang: Lang, reason: EndReason): Message {
  const c = SCREEN_COPY[lang];
  switch (reason.by) {
    case "released":
      return c.released;
    case "waiting":
      return c.endedWaiting;
    case "disconnected":
      return c.disconnected;
    case "fatal":
      return c.fatal[reason.fatal];
    case "host": {
      const code =
        reason.code === "capability_unsupported" && /wda_unavailable/i.test(reason.message ?? "")
          ? "wda_unavailable"
          : reason.code;
      return Object.hasOwn(c.ended, code) ? c.ended[code]! : c.ended.fallback;
    }
  }
}

export interface PhaseText {
  /** The state in a few words: the header before a device is known, and what a screen reader hears. */
  status: string;
  /** What the glass says, or null when the picture speaks for itself. */
  message: Message | null;
}

export function phaseText(lang: Lang, phase: ScreenPhase, hasLink: boolean): PhaseText {
  const c = SCREEN_COPY[lang];
  const say = (message: Message): PhaseText => ({ status: message.title, message });
  switch (phase.kind) {
    case "live":
      return { status: c.live, message: null };
    case "waiting":
      return hasLink ? { status: c.waiting.status, message: c.waiting } : say(c.waitingWithoutLink);
    case "connecting":
      return say(c.connecting);
    case "booting":
      return say(c.booting);
    case "switching":
      return say({ title: c.switching, detail: "" });
    case "reconnecting":
      return say({ title: c.reconnecting, detail: "" });
    case "ended":
      return say(endMessage(lang, phase.reason));
  }
}
