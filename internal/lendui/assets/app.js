(() => {
  // src/lang.ts
  function pickLang(preferred) {
    for (const tag of preferred ?? []) {
      const primary = tag.toLowerCase().split("-")[0];
      if (primary === "zh" || primary === "en") return primary;
    }
    return "en";
  }
  function browserLang() {
    return pickLang(typeof navigator === "undefined" ? void 0 : navigator.languages);
  }

  // src/lend/api.ts
  var STORAGE_KEY = "device-slot-lend-session";
  var token = "";
  function storage() {
    try {
      return window.sessionStorage ?? null;
    } catch {
      return null;
    }
  }
  function remember(tok) {
    try {
      storage()?.setItem(STORAGE_KEY, tok);
    } catch {
    }
  }
  function forgetStoredSession() {
    try {
      storage()?.removeItem(STORAGE_KEY);
    } catch {
    }
  }
  function dropSession() {
    token = "";
    forgetStoredSession();
  }
  function takeBootToken() {
    const hash = window.location.hash || "";
    try {
      window.history.replaceState(null, "", window.location.pathname || "/");
    } catch {
    }
    return /^#boot=([A-Za-z0-9_-]{32,128})$/.exec(hash)?.[1] ?? "";
  }
  async function call(path, init) {
    const resp = await fetch(path, { credentials: "omit", cache: "no-store", ...init });
    const raw = await resp.json().catch(() => ({}));
    if (resp.ok) return raw;
    const body = raw && typeof raw === "object" ? raw : {};
    const err = new Error(body.error || `HTTP ${resp.status}`);
    err.status = resp.status;
    if (body.state) err.state = body.state;
    throw err;
  }
  function headers() {
    return token ? { "X-Device-Slot-Token": token } : {};
  }
  function post(path, payload = {}) {
    return call(path, {
      method: "POST",
      headers: { "Content-Type": "application/json", ...headers() },
      body: JSON.stringify(payload)
    });
  }
  function getState(afterVersion = 0, signal) {
    const query = afterVersion > 0 ? `?wait_version=${encodeURIComponent(String(afterVersion))}` : "";
    return call(`/api/state${query}`, { method: "GET", headers: headers(), signal });
  }
  async function openSession() {
    const boot2 = takeBootToken();
    if (boot2) {
      const res = await post("/api/session", { boot: boot2 });
      token = res?.token ?? "";
      if (token) remember(token);
    } else {
      token = storage()?.getItem(STORAGE_KEY) ?? "";
    }
    return token !== "";
  }
  function isAuthFailure(err) {
    return err?.status === 401 || err?.status === 403;
  }

  // src/lend/copy.ts
  var same = (heading, summary) => ({ heading: () => heading, summary });
  function zhSpan(seconds) {
    const h = Math.floor(seconds / 3600);
    const m = Math.floor(seconds % 3600 / 60);
    const s = Math.floor(seconds % 60);
    const parts = [h && `${h} 小时`, m && `${m} 分钟`, !h && s && `${s} 秒`].filter(Boolean);
    return parts.join(" ") || "0 秒";
  }
  function enSpan(seconds) {
    const unit = (n, name) => n ? `${n} ${name}${n === 1 ? "" : "s"}` : "";
    const h = Math.floor(seconds / 3600);
    const parts = [
      unit(h, "hour"),
      unit(Math.floor(seconds % 3600 / 60), "minute"),
      h ? "" : unit(Math.floor(seconds % 60), "second")
    ].filter(Boolean);
    return parts.join(" ") || "0 seconds";
  }
  var zh = {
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
    until: (hhmm, asked) => `${hhmm} 自动收回，不能续期` + (asked ? `。对方想要 ${zhSpan(asked)}，已按你的上限缩短` : ""),
    checkFingerprint: "先核对指纹，和对方发给你的一致再继续",
    rightsHeading: "对方可以",
    canScreen: { use: "查看并操作屏幕", watch: "只能看屏幕，不能操作", none: "看不到实时屏幕画面" },
    canApps: {
      android: "安装应用，读取应用数据",
      ios: "安装和启动应用，读写应用数据，看日志和截图",
      none: "不能安装应用"
    },
    canShell: (yes) => yes ? "在设备上运行任意命令" : "不能在设备上运行任意命令",
    cannotInstallOrRun: "不能安装应用，不能运行命令",
    canReadInfo: "只能查看型号、系统版本等信息",
    consent: {
      debug: "对方电脑账号下的任何程序都能使用这些权限。收回后，装上的应用和改动仍会留在设备上。",
      interact: "对方电脑账号下的任何程序都能使用这些权限。屏幕上出现的通知和消息，对方也会看到。",
      view: "屏幕上出现的通知和消息，对方也会看到。",
      info: "对方看不到屏幕，也不能操作设备。"
    },
    virtualNotice: {
      emulator: "选了模拟器：对方还能访问这台 Mac 的本机回环服务。",
      simulator: "选了模拟器：对方能以你的本机用户身份在这台 Mac 上运行程序。",
      unselected: "如果选模拟器，对方还会接触到这台 Mac。"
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
      unavailable: "暂时不能借出"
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
    failure: (f) => f === "retry" ? "和本机 device-slot 的连接断了，正在重试。按钮仍然可以用。" : `没有成功，请再试一次（${f.raw}）`,
    grantingHeading: (d) => d ? `正在借出 ${d}` : "正在借出",
    grantingDetail: "正在等对方的电脑确认",
    activeHeading: (d) => `${d} 正在借出`,
    activeAccess: (a, pending) => {
      if (a.apps === "none" && a.screen === "none") return pending ? "暂时没有屏幕画面" : "对方只能查看设备信息";
      if (a.screen === "watch") return "对方只能看屏幕";
      const can = [
        a.screen === "use" ? "操作屏幕" : "",
        a.apps !== "none" ? "安装应用" : "",
        a.shell ? "运行命令" : "",
        a.apps === "ios" ? "看日志" : ""
      ].filter(Boolean);
      return `对方可以${can.join("、")}` + (pending ? "，暂时没有屏幕画面" : "");
    },
    reclaimedAt: (hhmm) => `${hhmm} 收回`,
    activeFoot: "关闭这个页面不会收回设备。想再打开，用访达里的 device-slot Approver。",
    linkLive: (rtt) => rtt ? `连接正常，${rtt} ms` : "连接正常",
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
      unavailable: "阻止失败"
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
        heading: (d) => d ? `对方归还了 ${d}` : "对方已归还设备",
        summary: "对方已无法访问，可以关闭这个页面。"
      },
      owner_revoked: {
        heading: (d) => d ? `已收回 ${d}` : "已停止，没有借出设备",
        summary: "对方已无法访问，可以关闭这个页面。"
      },
      expired: {
        heading: (d) => d ? `到时间了，已收回 ${d}` : "到时间了，已收回设备",
        summary: "对方已无法访问，可以关闭这个页面。"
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
        "如果是误开，关掉那边的页面，等一分多钟，再点开同一个链接。"
      ),
      broker_rate_limited: same("中继服务现在太忙", "稍等片刻，再点开同一个链接。"),
      local_duplicate: same("这个邀请已经打开了", "切换到这台 Mac 上已经打开的页面继续。"),
      own_invitation: same("这是你自己发起的邀请", "把链接发给设备主人，不要在发起借用的电脑上打开。"),
      resource_locked: same("设备正被别的任务占着", "稍等片刻，再点一次链接。"),
      cleanup_pending: same("设备还没清理完", "上次借用没有正常收尾，设备已被隔离。先在终端运行 device-slot unpark。"),
      failed: same("借出失败", "没有完成这次借用。原因在下面的详情里。"),
      fallback: same("借用已结束", "对方已无法访问，可以关闭这个页面。")
    }
  };
  var en = {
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
    until: (hhmm, asked) => `Returns to you at ${hhmm} and cannot be extended` + (asked ? `. They asked for ${enSpan(asked)}; your limit is shorter` : ""),
    checkFingerprint: "Continue only if this matches the fingerprint they sent you",
    rightsHeading: "They will be able to",
    canScreen: {
      use: "See and use the screen",
      watch: "Watch the screen, not touch it",
      none: "No live screen"
    },
    canApps: {
      android: "Install apps and read app data",
      ios: "Install and open apps, read and write app data, see logs and screenshots",
      none: "No installing apps"
    },
    canShell: (yes) => yes ? "Run any command on the device" : "No running commands on the device",
    cannotInstallOrRun: "No installing apps, no running commands",
    canReadInfo: "Only see the model, system version and similar details",
    consent: {
      debug: "Any program under the borrower’s computer account can use this access. Installed apps and changes stay on the device after the loan.",
      interact: "Any program under the borrower’s computer account can use this access. They also see notifications and messages that appear on the screen.",
      view: "They also see notifications and messages that appear on the screen.",
      info: "They cannot see the screen or control the device."
    },
    virtualNotice: {
      emulator: "Emulator picked: they can also reach loopback services on this Mac.",
      simulator: "Simulator picked: they can run programs on this Mac as you.",
      unselected: "Picking an emulator or simulator also exposes this Mac."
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
      unavailable: "not available right now"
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
    failure: (f) => f === "retry" ? "Lost contact with device-slot on this Mac, retrying. The buttons still work." : `That did not work. Try again (${f.raw})`,
    grantingHeading: (d) => d ? `Lending ${d}` : "Lending",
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
        a.apps === "ios" ? "see logs" : ""
      ].filter(Boolean);
      return `They can ${can.join(", ")}` + (pending ? "; no screen right now" : "");
    },
    reclaimedAt: (hhmm) => `Returns at ${hhmm}`,
    activeFoot: "Closing this page does not end the loan. To open it again, use device-slot Approver in Finder.",
    linkLive: (rtt) => rtt ? `Connected, ${rtt} ms` : "Connected",
    linkReconnecting: "Reconnecting",
    linkEnded: "Disconnected",
    path: "Connection",
    paths: {
      direct_lan: "Direct, same network",
      direct_p2p: "Direct, over the internet",
      turn_udp: "Through your relay",
      relay: "Through the relay service"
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
      unavailable: "Could not prevent"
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
        heading: (d) => d ? `${d} was returned` : "The device was returned",
        summary: "They no longer have access. You can close this page."
      },
      owner_revoked: {
        heading: (d) => d ? `You took back ${d}` : "Stopped, nothing was lent",
        summary: "They no longer have access. You can close this page."
      },
      expired: {
        heading: (d) => d ? `Time is up, ${d} is yours again` : "Time is up, the device is yours again",
        summary: "They no longer have access. You can close this page."
      },
      liveness_lost: same("Lost contact with the borrower", "They did not respond for 30 seconds, so the loan ended."),
      path_negotiation_lost: same(
        "Could not connect to the borrower",
        "The two computers did not agree on a connection, so the loan was cancelled. Ask them to start again."
      ),
      transport_error: same(
        "The connection failed and the loan ended",
        "They no longer have access. To continue, ask them to start again."
      ),
      broker_closed: same(
        "The relay service disconnected",
        "The loan ended and they no longer have access. To continue, ask them to start again."
      ),
      interrupted: same("The loan was interrupted", "device-slot stopped on this Mac. They no longer have access."),
      disconnected: same(
        "The connection dropped",
        "The loan ended and they no longer have access. To continue, ask them to start again."
      ),
      denied: same("Request denied", "Nothing was lent. They will be told."),
      cancelled: same("Cancelled", "Nothing was lent. You can open the link again until it expires."),
      offer_expired: same("The invitation expired", "Nothing was lent. Ask them for a new link."),
      caller_gone: same(
        "They are no longer waiting",
        "They stopped waiting, or this link was already used. Ask them to start again."
      ),
      broker_unreachable: same("Could not reach the relay service", "Check this Mac’s network and open the link again."),
      tls_pin_failed: same(
        "The security check failed",
        "Their key does not match the invitation. The connection was closed and nothing was lent. Check the link with them."
      ),
      superseded: same("This invitation was already used", "Ask them for a new link."),
      lend_route_occupied: same(
        "This invitation is open somewhere else",
        "If that was a mistake, close that page, wait a little over a minute and open the same link again."
      ),
      broker_rate_limited: same("The relay service is overloaded", "Wait a moment and open the same link again."),
      local_duplicate: same("This invitation is already open", "Continue in the page already open on this Mac."),
      own_invitation: same(
        "This is your own invitation",
        "Send the link to the device’s owner. Do not open it on the computer that asked."
      ),
      resource_locked: same("Another task is using the devices", "Wait a moment and open the link again."),
      cleanup_pending: same(
        "The device is not cleaned up yet",
        "The last loan did not finish properly and the device is set aside. Run device-slot unpark in Terminal first."
      ),
      failed: same("Lending failed", "The loan could not be completed. The reason is in the details below."),
      fallback: same("The loan ended", "They no longer have access. You can close this page.")
    }
  };
  var COPY = { zh, en };

  // src/lend/format.ts
  var DEFAULT_CALLER_LABEL = "[UNVERIFIED REMOTE CALLER]";
  var VALID_PATHS = {
    relay: true,
    direct_lan: true,
    direct_p2p: true,
    turn_udp: true
  };
  var VALID_FALLBACK_REASONS = {
    forced_relay: true,
    no_candidates: true,
    stun_unreachable: true,
    turn_unreachable: true,
    ice_timeout: true,
    ice_pair_aborted: true,
    quic_handshake_timeout: true,
    quic_failed: true,
    lane_handshake_failed: true,
    udp_blocked: true
  };
  var VALID_CAND_TYPES = {
    unknown: true,
    host: true,
    srflx: true,
    prflx: true,
    relay: true
  };
  var VALID_FAMILIES = {
    unknown: true,
    ipv4: true,
    ipv6: true
  };
  var VALID_LINK_STATES = {
    live: true,
    reconnecting: true,
    ended: true
  };
  var ERROR_CAUSES = {
    broker_unreachable: true,
    caller_gone: true,
    offer_expired: true,
    tls_pin_failed: true,
    superseded: true,
    lend_route_occupied: true,
    broker_rate_limited: true,
    local_duplicate: true,
    own_invitation: true,
    resource_locked: true,
    cleanup_pending: true,
    liveness_lost: true,
    path_negotiation_lost: true,
    transport_error: true,
    broker_closed: true,
    disconnected: true,
    failed: true
  };
  function safeEnum(val, allow) {
    return typeof val === "string" && allow[val] === true ? val : "";
  }
  function safePosInt(val) {
    return typeof val === "number" && Number.isFinite(val) && val > 0 ? Math.floor(val) : 0;
  }
  function countFamilyTotal(fc) {
    if (!fc || typeof fc !== "object") return 0;
    let sum = 0;
    const fams = ["ipv4", "ipv6"];
    const types = ["host", "srflx", "prflx", "relay"];
    for (const fam of fams) {
      const bucket = fc[fam];
      if (!bucket || typeof bucket !== "object") continue;
      for (const ty of types) {
        sum += safePosInt(bucket[ty]);
      }
    }
    return sum;
  }
  function formatPath(names, path, fallback, attr) {
    const p = safeEnum(path, VALID_PATHS);
    const reason = safeEnum(fallback, VALID_FALLBACK_REASONS) || safeEnum(attr?.fallback_reason, VALID_FALLBACK_REASONS);
    return [p && names[p], reason && `(${reason})`].filter(Boolean).join(" ");
  }
  function formatTimingSummary(rep, ownerAttr) {
    const parts = [];
    const neg = safePosInt(rep?.negotiate_ms) || safePosInt(ownerAttr?.negotiate_ms);
    const dir = safePosInt(rep?.direct_attempt_ms) || safePosInt(ownerAttr?.direct_attempt_ms);
    const setup = safePosInt(rep?.setup_ms);
    if (neg > 0) parts.push("negotiate=" + neg + "ms");
    if (dir > 0) parts.push("direct=" + dir + "ms");
    if (setup > 0) parts.push("setup=" + setup + "ms");
    return parts.join(" ");
  }
  function formatAttributionSummary(attr) {
    if (!attr || typeof attr !== "object") return "";
    const parts = [];
    const neg = safePosInt(attr.negotiate_ms);
    const dir = safePosInt(attr.direct_attempt_ms);
    if (neg > 0) parts.push("neg=" + neg + "ms");
    if (dir > 0) parts.push("dir=" + dir + "ms");
    const ph = attr.phases;
    if (ph && typeof ph === "object") {
      const phaseMap = [
        ["gather_ms", "gather"],
        ["first_remote_wave_ms", "wave"],
        ["ice_selected_ms", "ice"],
        ["quic_ms", "quic"],
        ["lane_auth_ms", "lane"],
        ["ws_setup_ms", "ws"],
        ["commit_ms", "commit"]
      ];
      for (const [key, label] of phaseMap) {
        const v = safePosInt(ph[key]);
        if (v > 0) parts.push(label + "=" + v + "ms");
      }
    }
    const cands = attr.candidates;
    if (cands && typeof cands === "object") {
      const cTot = countFamilyTotal(cands.collected);
      const sTot = countFamilyTotal(cands.sent);
      const aTot = countFamilyTotal(cands.accepted);
      if (cTot > 0 || sTot > 0 || aTot > 0) {
        parts.push("cand=" + cTot + "/" + sTot + "/" + aTot);
      }
    }
    const sp = attr.selected_pair;
    if (sp && typeof sp === "object") {
      const lt = safeEnum(sp.local_type, VALID_CAND_TYPES) || "unknown";
      const rt = safeEnum(sp.remote_type, VALID_CAND_TYPES) || "unknown";
      const fam = safeEnum(sp.family, VALID_FAMILIES) || "unknown";
      parts.push("pair=" + lt + "/" + rt + "/" + fam);
    }
    const fb = safeEnum(attr.fallback_reason, VALID_FALLBACK_REASONS);
    if (fb) parts.push("fb=" + fb);
    return parts.join(" ");
  }
  function formatLocalHHMM(unixSec) {
    const d = new Date(unixSec * 1e3);
    const hh = String(d.getHours()).padStart(2, "0");
    const mm = String(d.getMinutes()).padStart(2, "0");
    return hh + ":" + mm;
  }
  function formatLocalDateTime(isoStr) {
    if (!isoStr) return "";
    const ms = Date.parse(isoStr);
    if (Number.isNaN(ms)) return isoStr;
    const d = new Date(ms);
    const yyyy = String(d.getFullYear());
    const mo = String(d.getMonth() + 1).padStart(2, "0");
    const dd = String(d.getDate()).padStart(2, "0");
    const hh = String(d.getHours()).padStart(2, "0");
    const mm = String(d.getMinutes()).padStart(2, "0");
    const ss = String(d.getSeconds()).padStart(2, "0");
    return yyyy + "-" + mo + "-" + dd + " " + hh + ":" + mm + ":" + ss;
  }
  function formatCountdown(sec) {
    const left = Math.max(0, Math.floor(sec));
    const h = Math.floor(left / 3600);
    const m = Math.floor(left % 3600 / 60);
    const ss = String(left % 60).padStart(2, "0");
    return h > 0 ? `${h}:${String(m).padStart(2, "0")}:${ss}` : `${m}:${ss}`;
  }
  function deviceName(model, serial) {
    return (model || serial || "").replace(/_/g, " ").trim();
  }
  function isVirtual(d) {
    return d.kind === "emulator" || d.kind === "simulator";
  }
  function accessFor(rights, ios, hasScreen) {
    switch (rights) {
      case "debug":
        return { screen: ios && !hasScreen ? "none" : "use", apps: ios ? "ios" : "android", shell: !ios };
      case "interact":
        return { screen: ios && !hasScreen ? "none" : "use", apps: "none", shell: false };
      case "view":
        return { screen: ios && !hasScreen ? "none" : "watch", apps: "none", shell: false };
      default:
        return { screen: "none", apps: "none", shell: false };
    }
  }
  function needsScreen(st) {
    return Boolean(st.require_screen || st.requested_rights === "view" || st.requested_rights === "interact");
  }
  function deviceStatus(d, screenNeeded) {
    if (d.busy) return [d.busy_reason === "virtual_device_exclusive" ? "virtualBusy" : "busy"];
    if (d.state === "offline") return ["offline"];
    if (lacksScreen(d) && screenNeeded) return ["screenRequired"];
    if (!d.ready) return [d.state === "unauthorized" ? "unauthorized" : "unavailable"];
    const out = [];
    if (lacksScreen(d)) out.push("noScreen");
    if (d.state === "shutdown" && d.requires_boot) out.push("boots");
    return out;
  }
  function lacksScreen(d) {
    return Boolean(d.platform === "ios" && d.wda_eligibility && d.wda_eligibility !== "eligible");
  }
  var GROUP_RANK = {
    "android-physical": 0,
    "android-emulator": 1,
    "ios-physical": 2,
    "ios-simulator": 3
  };
  function deviceGroupKey(d) {
    const plat = d.platform === "ios" ? "ios" : "android";
    if (plat === "ios") {
      return d.kind === "simulator" ? "ios-simulator" : "ios-physical";
    }
    return d.kind === "emulator" ? "android-emulator" : "android-physical";
  }
  function groupOrderDevices(devices) {
    return devices.map((d, idx) => ({ d, idx, rank: GROUP_RANK[deviceGroupKey(d)] })).sort((a, b) => a.rank !== b.rank ? a.rank - b.rank : a.idx - b.idx).map((x) => x.d);
  }
  function hasRestrictiveFilter(st) {
    return Boolean(
      st.platform_filter && st.platform_filter !== "all" || st.kind_filter && st.kind_filter !== "any" || st.require_screen
    );
  }

  // src/lend/app.ts
  var REFRESH_MS = 2500;
  var LOW_SECONDS = 60;
  var VIEWS = ["loading", "connecting", "auth-error", "pending", "granting", "active", "ended"];
  var lang = browserLang();
  var view = "loading";
  var state = null;
  var authLost = false;
  var busy = "";
  var grantInFlight = false;
  var refreshInFlight = false;
  var failure = null;
  var picked = null;
  var pickLost = false;
  var everSawReady = false;
  var keepAwakeTouched = false;
  var drawnDevices = "";
  var announced = "";
  var refreshTimer = null;
  var countdownTimer = null;
  var poll = null;
  var copy = () => COPY[lang];
  function byId(id) {
    const el = document.getElementById(id);
    if (!el) throw new Error(`missing #${id}`);
    return el;
  }
  function setText(id, text) {
    const el = byId(id);
    if (el.textContent !== text) el.textContent = text;
  }
  function make(tag, className, text = "") {
    const el = document.createElement(tag);
    el.className = className;
    if (text) el.textContent = text;
    return el;
  }
  function clear(el) {
    while (el.firstChild) el.removeChild(el.firstChild);
  }
  function setFact(id, label, value) {
    setText(`dt-${id}`, label);
    setText(id, value);
    byId(`dt-${id}`).hidden = value === "";
    byId(id).hidden = value === "";
  }
  function setFingerprint(id, fp) {
    const el = byId(id);
    if (el.getAttribute("aria-label") === fp) return;
    el.setAttribute("aria-label", fp);
    clear(el);
    for (const group of fp.match(/.{1,4}/g) ?? []) el.appendChild(make("span", "", group));
  }
  function show(next) {
    if (view === next) return;
    view = next;
    for (const v of VIEWS) byId(`view-${v}`).hidden = v !== next;
    byId(`view-${next}`).focus({ preventScroll: true });
  }
  function stopTimer(timer) {
    if (timer !== null) clearInterval(timer);
    return null;
  }
  function pickedDevice() {
    if (!picked) return null;
    const { serial, token: token2 } = picked;
    return state?.devices?.find((d) => d.ready && d.serial === serial && (d.selection_token ?? "") === token2) ?? null;
  }
  function renderStatic() {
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
  function setAllowed(id, text, allowed) {
    byId(id).hidden = text === "";
    byId(id).setAttribute("data-allowed", String(allowed));
    setText(`${id}-text`, text);
  }
  function pendingAccess(st) {
    const dev = pickedDevice();
    const pool = dev ? [dev] : (st.devices ?? []).filter((d) => d.ready);
    const ios = pool.length ? pool.every((d) => d.platform === "ios") : st.platform_filter === "ios";
    return accessFor(st.requested_rights, ios, pool.some((d) => !lacksScreen(d)));
  }
  function renderAccess(st) {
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
    setText("consent-text", c.consent[rights] ?? c.consent.info);
    const dev = pickedDevice();
    const virtual = dev && isVirtual(dev) ? dev.kind : null;
    byId("virtual-notice").hidden = rights !== "debug" || !(st.devices ?? []).some(isVirtual);
    byId("virtual-notice").setAttribute("data-active", String(virtual !== null));
    setText("virtual-notice", c.virtualNotice[virtual ?? "unselected"]);
  }
  function setButton(id, text, disabled) {
    setText(id, text);
    byId(id).disabled = disabled;
  }
  function renderControls() {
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
    byId("btn-deny").hidden = pending && grantInFlight;
    byId("btn-stop-pending").hidden = !(pending && grantInFlight);
    byId("keep-awake").disabled = locked;
    const rows = byId("device-list").children;
    for (let i = 0; i < rows.length; i++) {
      const radio = rows[i].children[0];
      radio.disabled = locked || rows[i].getAttribute("data-ready") !== "true";
    }
    const dev = pickedDevice();
    const label = dev && state ? c.grant(deviceName(dev.display_name, dev.serial), pendingAccess(state)) : c.pickFirst;
    setButton("btn-grant", grantInFlight ? c.granting : label, locked || !dev);
  }
  function renderFailure() {
    const text = failure ? copy().failure(failure) : "";
    for (const id of ["connecting-error", "action-error", "granting-error", "active-error"]) {
      setText(id, text);
      byId(id).hidden = text === "";
    }
  }
  function setFailure(next) {
    failure = next;
    renderFailure();
  }
  function setupStep(c, d) {
    const name = deviceName(d.display_name, d.serial);
    const step = make("div", "setup-step");
    if (d.wda_eligibility === "device_locked" || d.wda_eligibility === "developer_mode_off") {
      const text = d.wda_eligibility === "device_locked" ? c.setupUnlock(name) : c.setupDeveloperMode(name);
      step.appendChild(make("p", "cap", text));
      return step;
    }
    const command = d.kind === "simulator" ? "device-slot lend setup --ios" : "device-slot lend setup --ios --apple-team-id <TEAM>";
    step.appendChild(make("p", "cap", c.setupRun(name)));
    const row = make("div", "cmd");
    row.appendChild(make("code", "", command));
    const button = make("button", "", c.copy);
    button.type = "button";
    button.addEventListener("click", () => {
      void navigator.clipboard.writeText(command).then(() => {
        button.textContent = c.copied;
        setTimeout(() => button.textContent = c.copy, 2e3);
      });
    });
    row.appendChild(button);
    step.appendChild(row);
    return step;
  }
  function deviceRow(c, d, screenNeeded, showSerial) {
    const token2 = d.selection_token ?? "";
    const row = make("label", "device-option");
    row.setAttribute("data-ready", String(d.ready));
    row.setAttribute("title", d.serial);
    const radio = document.createElement("input");
    radio.type = "radio";
    radio.name = "serial";
    radio.value = d.serial;
    radio.checked = d.ready && picked?.serial === d.serial && picked.token === token2;
    radio.setAttribute("data-token", token2);
    radio.addEventListener("change", () => {
      if (busy !== "" || grantInFlight) return;
      picked = { serial: d.serial, token: token2 };
      pickLost = false;
      if (state) renderPick(state);
    });
    row.appendChild(radio);
    const name = deviceName(d.display_name, d.serial);
    row.appendChild(make("span", "device-name", showSerial && name !== d.serial ? `${name} (${d.serial})` : name));
    const about = [
      d.os_version || (d.platform === "ios" ? "iOS" : "Android"),
      isVirtual(d) ? c.kinds.virtual : c.kinds.physical,
      ...deviceStatus(d, screenNeeded).map((s) => c.deviceStatus[s])
    ];
    row.appendChild(make("span", "device-meta", about.join(c.separator)));
    return row;
  }
  function settlePick(devices) {
    const ready = devices.filter((d) => d.ready);
    if (!pickedDevice()) {
      if (picked) {
        picked = null;
        pickLost = true;
      } else if (ready.length === 1 && !everSawReady) {
        picked = { serial: ready[0].serial, token: ready[0].selection_token ?? "" };
      }
    }
    everSawReady ||= ready.length > 0;
  }
  function renderDevices(st) {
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
    const held = focused && focused.name === "serial" ? { serial: focused.value, token: focused.getAttribute("data-token") } : null;
    clear(list);
    const names = devices.map((d) => deviceName(d.display_name, d.serial));
    devices.forEach((d, i) => {
      const row = deviceRow(c, d, needsScreen(st), names.indexOf(names[i]) !== names.lastIndexOf(names[i]));
      list.appendChild(row);
      if (held && d.ready && held.serial === d.serial && held.token === (d.selection_token ?? "")) {
        row.children[0].focus({ preventScroll: true });
      }
    });
    const steps = byId("screen-setup-steps");
    clear(steps);
    const setup = devices.filter((d) => lacksScreen(d) && !d.busy);
    for (const d of setup) steps.appendChild(setupStep(c, d));
    byId("screen-setup").hidden = setup.length === 0;
  }
  function renderPick(st) {
    setText("picker-status", pickLost ? copy().pickerChanged : "");
    renderAccess(st);
    renderControls();
  }
  function renderPending(st) {
    const c = copy();
    const ttl = st.effective_ttl_sec ?? 0;
    const label = st.caller_label ?? "";
    const claimed = label === DEFAULT_CALLER_LABEL ? "" : label;
    const now = st.now_unix || Math.floor(Date.now() / 1e3);
    const asked = st.requested_ttl_sec ?? 0;
    setText("pending-heading", c.ask({ claimed, rights: st.requested_rights ?? "", seconds: ttl }));
    setText("pending-lead", c.until(formatLocalHHMM(now + ttl), asked > ttl ? asked : 0));
    setFingerprint("meta-fp", st.caller_fingerprint ?? "");
    setText("dt-broker", c.broker);
    setText("meta-broker", st.broker ?? "");
    setText("dt-advisory", c.advisory);
    setText("meta-advisory", st.advisory_command || c.none);
    if (!keepAwakeTouched) byId("keep-awake").checked = Boolean(st.keep_awake_default);
    renderDevices(st);
    renderPick(st);
    refreshTimer ??= setInterval(refreshDevices, REFRESH_MS);
  }
  function renderGranting(st) {
    const dev = pickedDevice();
    const name = st.active?.serial ? deviceName(st.active.model, st.active.serial) : deviceName(dev?.display_name, dev?.serial);
    setText("granting-heading", copy().grantingHeading(name));
  }
  function renderCountdown() {
    const expires = state?.active?.expires_unix;
    if (typeof expires !== "number") return;
    const left = Math.max(0, expires - Math.floor(Date.now() / 1e3));
    const ttl = state?.active?.ttl_sec || state?.effective_ttl_sec || 0;
    setText("active-countdown", formatCountdown(left));
    byId("active-countdown").setAttribute("data-low", String(left <= LOW_SECONDS));
    byId("countdown-fill").style.transform = `scaleX(${ttl > 0 ? Math.min(1, left / ttl).toFixed(4) : 0})`;
  }
  function renderActive(st) {
    const c = copy();
    const act2 = st.active ?? {};
    const rights = act2.rights || st.requested_rights;
    const ios = act2.platform === "ios";
    const wantsScreen = rights === "debug" || rights === "interact" || rights === "view";
    const wda = act2.wda_status ?? "";
    setText("active-heading", c.activeHeading(deviceName(act2.model, act2.serial)));
    setText("active-access", c.activeAccess(accessFor(rights, ios, wda === "ready"), ios && wantsScreen && wda !== "ready"));
    byId("view-active").setAttribute("data-reserve", String(ios && wantsScreen));
    setText("active-until", c.reclaimedAt(formatLocalHHMM(act2.expires_unix ?? 0)));
    const link = act2.link ?? {};
    const linkState = safeEnum(link.state, VALID_LINK_STATES) || "live";
    const linkText = (rtt) => linkState === "reconnecting" ? c.linkReconnecting : linkState === "ended" ? c.linkEnded : c.linkLive(rtt);
    byId("active-link-pill").setAttribute("data-link-state", linkState);
    setText("active-link-pill", linkText(safePosInt(link.rtt_ms)));
    const livePath = safeEnum(link.path, VALID_PATHS);
    const path = livePath || act2.path;
    const attr = path === act2.path ? act2.owner_attribution : null;
    setFact("active-path", c.path, formatPath(c.paths, path, path === act2.path ? act2.fallback_reason : "", attr));
    setFact("active-link", c.linkHistory, c.linkCounts(safePosInt(link.reconnects), safePosInt(link.switches)));
    const screen = wda === "ready" ? c.screenReady : wda ? c.screenFailed(wda) : c.screenStarting;
    setFact("active-screen", c.screen, ios && wantsScreen ? screen : "");
    byId("active-screen").setAttribute("data-wda-state", wda === "ready" ? "ready" : wda ? "degraded" : "none");
    const awake = st.keep_awake_active ? "active" : st.keep_awake_status ?? "off";
    const awakeLost = awake === "ended" || awake === "unavailable";
    setText("dt-active-awake", c.awake);
    setText("active-keep-awake", c.awakeStatus[awake] ?? c.awakeStatus["off"]);
    setText("active-awake-warn", awakeLost ? c.awakeWarn : "");
    byId("active-awake-warn").hidden = !awakeLost;
    setText("dt-active-fp", c.borrowerFingerprint);
    setFingerprint("active-fp", st.caller_fingerprint ?? "");
    setText("dt-active-lease", c.lease);
    setText("active-lease", c.leaseValue(act2.lease_id ?? "", act2.fence ?? 0));
    const key = [lang, linkState, livePath, wda, awake].join("|");
    if (key !== announced) {
      announced = key;
      const said = [linkText(0), ios && wantsScreen ? `${c.screen} ${screen}` : "", awakeLost ? c.awakeWarn : ""];
      setText("active-status-announce", said.filter(Boolean).join(c.separator));
    }
    renderCountdown();
    countdownTimer ??= setInterval(renderCountdown, 1e3);
  }
  function renderEnded(st) {
    const c = copy();
    const act2 = st.active?.serial ? st.active : null;
    const cause = st.terminal_cause ?? "";
    const known = Object.hasOwn(c.ended, cause);
    const words = known ? c.ended[cause] : c.ended["fallback"];
    const lent = act2?.started_at && st.ended_at ? (Date.parse(st.ended_at) - Date.parse(act2.started_at)) / 1e3 : 0;
    setText("ended-heading", words.heading(act2 ? deviceName(act2.model, act2.serial) : ""));
    setText("ended-summary", (lent >= 1 ? c.lentFor(c.span(lent)) : "") + words.summary);
    const rep = st.close_report ?? null;
    const mine = st.owner_attribution || rep?.attribution || null;
    const theirs = st.caller_attribution || rep?.peer_attribution || null;
    const failed = Boolean(ERROR_CAUSES[cause]) || !known;
    setFact("ended-at", c.endedAt, formatLocalDateTime(st.ended_at ?? ""));
    setFact("ended-path", c.path, formatPath(c.paths, rep?.path || act2?.path, rep?.fallback_reason, mine));
    setFact("ended-cause", c.endedCause, cause);
    setFact("ended-detail", c.endedDetail, failed ? st.terminal_detail ?? "" : "");
    setFact("ended-timing", c.endedTiming, formatTimingSummary(rep, mine));
    setFact("ended-owner-attr", c.endedOwnerAttr, formatAttributionSummary(mine));
    setFact("ended-caller-attr", c.endedCallerAttr, formatAttributionSummary(theirs));
    if (view !== "ended" && (cause === "failed" || !known)) {
      byId("ended-details").open = true;
    }
  }
  function render() {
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
  function accept(st, answersAction = false) {
    if (authLost && !(answersAction && st.phase === "ended")) return;
    if (state && st.version < state.version) {
      renderControls();
      return;
    }
    authLost = false;
    const moved = state?.phase !== st.phase;
    state = st;
    if (moved) {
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
  function loseSession() {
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
  function reconcile() {
    getState().then((st) => {
      if (busy === "" && !grantInFlight) accept(st);
    }).catch(() => {
    });
  }
  function settleError(err) {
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
  function act(action, path) {
    busy = action;
    setFailure(null);
    renderControls();
    post(path).then((st) => {
      if (busy === action) busy = "";
      accept(st, true);
    }).catch((err) => {
      if (busy === action) busy = grantInFlight ? "grant" : "";
      settleError(err);
    });
  }
  function grant() {
    const dev = pickedDevice();
    if (authLost || busy !== "" || grantInFlight || state?.phase !== "pending" || !dev) return;
    busy = "grant";
    grantInFlight = true;
    setFailure(null);
    renderControls();
    const overtaken = () => busy === "stop" || state?.phase === "ended";
    const settled = () => {
      grantInFlight = false;
      if (busy === "grant") busy = "";
    };
    post("/api/grant", {
      serial: dev.serial,
      selection_token: dev.selection_token,
      rights: state.requested_rights,
      ttl_sec: state.effective_ttl_sec,
      keep_awake: byId("keep-awake").checked
    }).then((st) => {
      settled();
      if (!overtaken()) accept(st, true);
    }).catch((err) => {
      settled();
      if (!overtaken()) settleError(err);
    });
  }
  function stop() {
    const stoppable = state?.phase === "active" || state?.phase === "granting" || grantInFlight;
    if (!authLost && busy !== "stop" && stoppable) act("stop", "/api/stop");
  }
  function refreshDevices() {
    if (authLost || refreshInFlight || busy !== "" || grantInFlight || state?.phase !== "pending") return;
    refreshInFlight = true;
    post("/api/refresh").then((st) => {
      refreshInFlight = false;
      accept(st);
    }).catch((err) => {
      refreshInFlight = false;
      if (err.state) accept(err.state);
      else if (isAuthFailure(err) && !authLost) loseSession();
    });
  }
  function startPolling() {
    const ctrl = new AbortController();
    poll = ctrl;
    let retryMs = 500;
    const over = () => ctrl.signal.aborted || authLost || state?.phase === "ended";
    const tick = () => {
      if (over()) return;
      getState(state?.version ?? 0, ctrl.signal).then((st) => {
        if (over()) return;
        retryMs = 500;
        if (failure === "retry") setFailure(null);
        accept(st);
        tick();
      }).catch((err) => {
        if (over()) return;
        if (isAuthFailure(err)) {
          loseSession();
          return;
        }
        if (!failure) setFailure("retry");
        setTimeout(tick, retryMs);
        retryMs = Math.min(retryMs * 2, 5e3);
      });
    };
    tick();
  }
  function setLanguage(next) {
    lang = next;
    render();
  }
  function wire() {
    byId("btn-lang-zh").addEventListener("click", () => setLanguage("zh"));
    byId("btn-lang-en").addEventListener("click", () => setLanguage("en"));
    byId("keep-awake").addEventListener("change", () => keepAwakeTouched = true);
    byId("btn-cancel-connecting").addEventListener("click", () => {
      if (!authLost && busy === "" && state?.phase === "connecting") act("cancel", "/api/cancel");
    });
    byId("btn-deny").addEventListener("click", () => {
      if (!authLost && busy === "" && !grantInFlight && state?.phase === "pending") act("deny", "/api/deny");
    });
    byId("btn-grant").addEventListener("click", grant);
    for (const id of ["btn-stop", "btn-stop-granting", "btn-stop-pending"]) byId(id).addEventListener("click", stop);
  }
  function boot() {
    wire();
    render();
    openSession().then((open) => {
      if (!open) {
        loseSession();
        return;
      }
      return getState().then((st) => {
        accept(st);
        if (state?.phase !== "ended") startPolling();
      });
    }).catch(loseSession);
  }
  if (document.readyState === "loading") document.addEventListener("DOMContentLoaded", boot);
  else boot();
})();
