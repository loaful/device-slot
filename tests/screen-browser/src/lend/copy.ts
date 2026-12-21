import type { Lang } from "./types.js";

export interface EndedCopyEntry {
  heading: string;
  summary: (dev: string, detail?: string) => string;
}

export interface LendCopy {
  langAttr: string;
  langLabel: string;
  stepperLabel: string;
  stepConnect: string;
  stepReview: string;
  stepActive: string;
  stepEnded: string;
  unverifiedCaller: string;
  loadingHeading: string;
  loadingDesc: string;
  connectingHeading: string;
  connectingDesc: string;
  authHeading: string;
  authMsg: string;
  authHint1: string;
  authHint2: string;
  authHint3: string;
  pendingHeading: string;
  pendingLead: string;
  dtCaller: string;
  dtFp: string;
  dtBroker: string;
  dtRights: string;
  dtDeadline: string;
  advisoryLabel: string;
  rightsDebug: string;
  rightsDebugIOS: string;
  rightsDebugIOSScreen: string;
  rightsInteract: string;
  rightsView: string;
  rightsInfo: string;
  rightsDebugShort: string;
  rightsDebugShortIOS: string;
  rightsDebugShortIOSScreen: string;
  rightsInteractShort: string;
  rightsViewShort: string;
  rightsInfoShort: string;
  pickerHeading: string;
  pickerLegend: string;
  deviceEmpty: string;
  deviceFilteredEmpty: (filterLabel: string) => string;
  discoveryErrPrefix: string;
  filterAllDevices: string;
  filterAndroid: string;
  filterIOS: string;
  filterPhysical: string;
  filterSimulator: string;
  filterScreenRequired: string;
  groupAndroidPhysical: string;
  groupAndroidEmulator: string;
  groupIOSPhysical: string;
  groupIOSSimulator: string;
  keepAwakeTitle: string;
  keepAwakeDescUntil: (hhmm: string) => string;
  keepAwakeDescDefault: string;
  consentDebug: (hhmm: string) => string;
  consentDebugIOSCLI: (hhmm: string) => string;
  consentDebugIOSScreen: (hhmm: string) => string;
  consentInteract: (hhmm: string) => string;
  consentView: (hhmm: string) => string;
  consentInfo: (hhmm: string) => string;
  virtualDebugNoticeEmulator: string;
  virtualDebugNoticeSimulator: string;
  btnRefresh: string;
  btnRefreshing: string;
  btnCancel: string;
  btnCancelling: string;
  btnDeny: string;
  btnDenying: string;
  btnGrantDebug: (model: string) => string;
  btnGrantDebugIOS: (model: string) => string;
  btnGrantDebugIOSScreen: (model: string) => string;
  btnGrantInteract: (model: string) => string;
  btnGrantView: (model: string) => string;
  btnGrantInfo: (model: string) => string;
  btnGranting: string;
  btnStopGranting: string;
  btnStop: string;
  btnStopping: string;
  pendingFootnote: string;
  grantingHeading: string;
  grantingDesc: string;
  dtGrantingDevice: string;
  dtGrantingFp: string;
  dtGrantingRights: string;
  localTimeSuffix: string;
  activeHeading: string;
  countdownLabel: string;
  dtActiveFp: string;
  dtActiveRights: string;
  dtActiveLease: string;
  dtActivePath: string;
  dtActiveLink: string;
  dtActiveWDA: string;
  activeDetailsSummary: string;
  deviceScrollCue: string;
  capADB: string;
  capIOSCLI: string;
  capLiveScreen: string;
  capTouch: string;
  capViewOnly: string;
  capInfoOnly: string;
  wdaStatusReady: string;
  wdaStatusFailed: (reason: string) => string;
  deviceCLIOnly: (elig: string, kind: string, needsScreen: boolean) => string;
  deviceMutexLocked: string;
  deviceInUse: (reason: string) => string;
  linkLive: string;
  linkReconnecting: string;
  linkEnded: string;
  linkEpoch: (n: number) => string;
  linkReconnects: (n: number) => string;
  linkSwitches: (n: number) => string;
  dtActiveKA: string;
  activeFoot1: string;
  activeFoot2: string;
  dtEndedDevice: string;
  dtEndedCause: string;
  dtEndedPath: string;
  dtEndedTiming: string;
  dtEndedOwnerAttr: string;
  dtEndedCallerAttr: string;
  dtEndedAt: string;
  endedFootnote: string;
  noneDevice: string;
  deviceBusy: (reason?: string) => string;
  deviceReady: string;
  deviceReadyBoot: string;
  deviceUnauthorized: string;
  deviceOffline: string;
  deviceUnavailable: string;
  durUntil: (dur: string, hhmm: string, clamped: boolean) => string;
  activeUntil: (hhmmss: string) => string;
  leaseFence: (leaseId?: string, fence?: number) => string;
  kaOff: string;
  kaActive: (hhmm: string) => string;
  kaStarting: string;
  kaEnded: string;
  kaUnavailable: string;
  kaPillOff: string;
  kaPillActive: string;
  kaPillStarting: string;
  kaPillEnded: string;
  kaPillUnavailable: string;
  pickerChanged: string;
  pickerChecking: string;
  pickerChecked: (count: number) => string;
  pickerRefreshFailed: (msg: string) => string;
  pollRetryWarn: string;
  ended: Record<string, EndedCopyEntry> & { fallback: EndedCopyEntry };
}

export const COPY: Record<Lang, LendCopy> = {
  zh: {
    langAttr: "zh-CN",
    langLabel: "语言",
    stepperLabel: "借出流程进度",
    stepConnect: "连接中",
    stepReview: "核对并选设备",
    stepActive: "借出中",
    stepEnded: "已结束",
    unverifiedCaller: "[未验证的远程请求方]",
    loadingHeading: "正在连接本地借出服务…",
    loadingDesc: "正在完成本地会话认证并读取当前状态。",
    connectingHeading: "正在连接远程请求方…",
    connectingDesc: "正在通过中继建立加密连接并校验指纹；此时尚未共享或读取任何设备。",
    authHeading: "会话链接不可用",
    authMsg: "此标签页未持有有效的会话令牌。关闭或刷新标签页不会批准、拒绝或撤销借出。",
    authHint1: "如果当前正在借出设备，可从访达打开 ",
    authHint2: "（或运行 ",
    authHint3: "）重新打开实时页面；如果尚未授权，请重新点击原链接。",
    pendingHeading: "核对远程借出请求",
    pendingLead: "授权前请与聊天中的请求方指纹逐字比对。",
    dtCaller: "请求方",
    dtFp: "请求方密钥指纹 (C)",
    dtBroker: "中继服务",
    dtRights: "申请权限",
    dtDeadline: "时长与截止",
    advisoryLabel: "参考命令（未验证，请求方可执行授权范围内任意操作）",
    rightsDebug: "debug（完整 ADB shell、安装、logcat 及屏幕画面与操作；授予 shell 权限，对方可自行推送并运行程序；禁止 forward、reverse 与 DevTools）",
    rightsDebugIOS: "debug（远程 iOS CLI 调试：安装、启动、查看应用与日志、截图及应用数据读写；未启用 WDA 时无实时屏幕画面）",
    rightsDebugIOSScreen: "debug（远程 iOS 调试：安装、启动、查看应用与日志、应用数据读写及屏幕画面与操作）",
    rightsInteract: "interact（实时屏幕画面与点击/滑动/按键/文本输入；禁止剪贴板、ADB shell 与设备属性）",
    rightsView: "view（仅实时屏幕画面；禁止点击或输入、禁止 ADB shell 与设备属性）",
    rightsInfo: "info（只读设备状态与固定型号、SDK 属性；禁止屏幕与 ADB shell）",
    rightsDebugShort: "debug（完整 ADB 调试 + 屏幕）",
    rightsDebugShortIOS: "debug（远程 iOS CLI 调试）",
    rightsDebugShortIOSScreen: "debug（远程 iOS 调试 + 屏幕）",
    rightsInteractShort: "interact（屏幕查看与操作）",
    rightsViewShort: "view（仅查看屏幕）",
    rightsInfoShort: "info（只读设备信息）",
    pickerHeading: "可用设备",
    pickerLegend: "选择要借出的设备",
    deviceEmpty: "未检测到可用设备。请通过 USB 连接手机或启动模拟器后点击“重新检查”。",
    deviceFilteredEmpty: function (filterLabel: string): string {
      return "没有符合筛选条件（" + filterLabel + "）的设备。请连接对应设备后点击“重新检查”，或点击“拒绝”。";
    },
    discoveryErrPrefix: "设备检测失败：",
    filterAllDevices: "全部设备",
    filterAndroid: "Android",
    filterIOS: "iOS",
    filterPhysical: "真机",
    filterSimulator: "模拟器",
    filterScreenRequired: "需要屏幕",
    groupAndroidPhysical: "Android · 真机",
    groupAndroidEmulator: "Android · 模拟器",
    groupIOSPhysical: "iOS · 真机",
    groupIOSSimulator: "iOS · 模拟器",
    keepAwakeTitle: "借出期间保持这台 Mac 不休眠",
    keepAwakeDescUntil: function (hhmm: string): string {
      return "至 " + hhmm + " 运行 caffeinate -i（不阻止息屏或合盖，结束后不重启）。";
    },
    keepAwakeDescDefault: "至截止时间运行 caffeinate -i（不阻止息屏或合盖，结束后不重启）。",
    consentDebug: function (hhmm: string): string {
      return "使用请求方电脑账号的任何人都可以在 " + hhmm + " 前通过 ADB shell（可推送并运行自有程序）、安装应用、读取应用数据以及查看和操作屏幕。借出结束后，已安装的应用或所做更改仍会保留。";
    },
    consentDebugIOSCLI: function (hhmm: string): string {
      return "使用请求方电脑账号的任何人都可以在 " + hhmm + " 前通过远程 iOS CLI 在此设备上安装、启动应用、查看应用与日志、截图以及读写应用数据（仅 CLI，无实时屏幕画面）。借出结束后，已安装的应用或所做更改仍会保留。";
    },
    consentDebugIOSScreen: function (hhmm: string): string {
      return "使用请求方电脑账号的任何人都可以在 " + hhmm + " 前通过远程 iOS 调试在此设备上安装、启动应用、查看应用与日志、读写应用数据以及查看和操作屏幕。借出结束后，已安装的应用或所做更改仍会保留。";
    },
    consentInteract: function (hhmm: string): string {
      return "使用请求方电脑账号的任何人都可以在 " + hhmm + " 前查看这部设备的实时屏幕并进行点击、滑动、按键和文本输入（禁止剪贴板与 ADB shell）。借出期间在界面上所做的操作会保留。";
    },
    consentView: function (hhmm: string): string {
      return "使用请求方电脑账号的任何人都可以在 " + hhmm + " 前查看这部设备的实时屏幕画面（只读查看，不能点击、输入、访问剪贴板或运行 ADB shell）。";
    },
    consentInfo: function (hhmm: string): string {
      return "使用请求方电脑账号的任何人都可以在 " + hhmm + " 前读取这部设备的设备状态与固定型号、SDK 属性（只读，不能查看屏幕或运行 ADB shell）。";
    },
    virtualDebugNoticeEmulator: "注意：调试权限下，虚拟设备可访问这台 Mac 的本机回环服务。",
    virtualDebugNoticeSimulator: "注意：调试权限允许借用方以你的本机用户身份在这台 Mac 上运行程序。",
    btnRefresh: "重新检查",
    btnRefreshing: "正在检查…",
    btnCancel: "取消",
    btnCancelling: "正在取消…",
    btnDeny: "拒绝",
    btnDenying: "正在拒绝…",
    btnGrantDebug: function (model: string): string {
      return model ? ("授权 " + model + " 完整 ADB 调试") : "授权完整 ADB 调试（请先选择就绪设备）";
    },
    btnGrantDebugIOS: function (model: string): string {
      return model ? ("仅 CLI 授权 " + model + "（远程 iOS CLI 调试）") : "仅 CLI 授权（请先选择就绪 iOS 设备）";
    },
    btnGrantDebugIOSScreen: function (model: string): string {
      return model ? ("授权 " + model + " 远程 iOS 调试") : "授权远程 iOS 调试（请先选择就绪 iOS 设备）";
    },
    btnGrantInteract: function (model: string): string {
      return model ? ("授权 " + model + " 查看并操作屏幕") : "授权查看并操作屏幕（请先选择就绪设备）";
    },
    btnGrantView: function (model: string): string {
      return model ? ("授权 " + model + " 仅查看屏幕") : "授权仅查看屏幕（请先选择就绪设备）";
    },
    btnGrantInfo: function (model: string): string {
      return model ? ("授权 " + model + " 只读设备信息") : "授权只读设备信息（请先选择就绪设备）";
    },
    btnGranting: "正在授权…",
    btnStopGranting: "停止",
    btnStop: "立即停止借出",
    btnStopping: "正在停止…",
    pendingFootnote: "“取消”仅关闭本页（链接过期前可重开）；“拒绝”会拒绝请求并通知对方。关闭标签页不会授权或撤销。",
    grantingHeading: "正在激活借出…",
    grantingDesc: "正在等待远程请求方确认授权并建立加密数据通道。",
    dtGrantingDevice: "已选设备",
    dtGrantingFp: "请求方密钥指纹 (C)",
    dtGrantingRights: "授权范围",
    localTimeSuffix: "（本地时间）",
    activeHeading: "正在借出",
    countdownLabel: "剩余时间",
    dtActiveFp: "请求方密钥指纹 (C)",
    dtActiveRights: "已授权限",
    dtActiveLease: "租约与代际",
    dtActivePath: "初始路径",
    dtActiveLink: "链路状态",
    dtActiveWDA: "iOS 屏幕 (WDA)",
    activeDetailsSummary: "连接与防休眠详情",
    deviceScrollCue: "向下滚动查看更多设备",
    capADB: "ADB",
    capIOSCLI: "iOS CLI",
    capLiveScreen: "实时屏幕",
    capTouch: "触控与按键",
    capViewOnly: "仅查看",
    capInfoOnly: "只读信息",
    wdaStatusReady: "已就绪 (ready)",
    wdaStatusFailed: function (r: string): string {
      return "已降级为仅 CLI (wda_unavailable: " + r + ")";
    },
    deviceCLIOnly: function (elig: string, kind: string, needsScreen: boolean): string {
      const cmd = (kind === "physical")
        ? "device-slot lend setup --ios --apple-team-id <TEAM>"
        : "device-slot lend setup --ios";
      const prefix = needsScreen ? "不可用于屏幕请求 · CLI only" : "仅 CLI (CLI only)";
      return prefix + " (" + elig + "): " + cmd;
    },
    deviceMutexLocked: "已锁定 · 虚拟设备独占 (virtual_device_exclusive)",
    deviceInUse: function (reason: string): string {
      return "使用中：" + (reason || "当前已借出");
    },
    linkLive: "在线",
    linkReconnecting: "重连中",
    linkEnded: "已结束",
    linkEpoch: function (n: number): string {
      return "第 " + n + " 代";
    },
    linkReconnects: function (n: number): string {
      return "重连 " + n + " 次";
    },
    linkSwitches: function (n: number): string {
      return "切换 " + n + " 次";
    },
    dtActiveKA: "防休眠状态",
    activeFoot1: "关闭此标签页不会中断借出，直到到期或对方释放。随时可从访达打开 ",
    activeFoot2: " 重新查看本页。",
    dtEndedDevice: "设备",
    dtEndedCause: "原因代码",
    dtEndedPath: "连接路径",
    dtEndedTiming: "建连耗时",
    dtEndedOwnerAttr: "本机归因",
    dtEndedCallerAttr: "请求方归因",
    dtEndedAt: "结束时间",
    endedFootnote: "现在可以安全关闭此标签页，本地工作进程与监听端口均已停止。",
    noneDevice: "无",
    deviceBusy: function (reason?: string): string {
      if (reason === "virtual_device_exclusive") {
        return "已锁定 · 虚拟设备独占 (virtual_device_exclusive)";
      }
      return "使用中：" + (reason || "当前已借出");
    },
    deviceReady: "就绪",
    deviceReadyBoot: "已关机 · 授权后启动",
    deviceUnauthorized: "未授权：请在设备上确认 USB 调试授权弹窗，再点击“重新检查”",
    deviceOffline: "离线：请检查 USB 连接线或重新插拔设备",
    deviceUnavailable: "不可用",
    durUntil: function (dur: string, hhmm: string, clamped: boolean): string {
      return dur + "，至本地时间 " + hhmm + "（不可续期）" + (clamped ? "（已按本机上限截断）" : "");
    },
    activeUntil: function (hhmmss: string): string {
      return "至本地时间 " + hhmmss + "（不可续期）";
    },
    leaseFence: function (leaseId?: string, fence?: number): string {
      return (leaseId || "") + " (fence " + String(fence || 0) + ")";
    },
    kaOff: "未开启",
    kaActive: function (hhmm: string): string {
      return "运行中（caffeinate -i 至 " + hhmm + "）";
    },
    kaStarting: "正在启动（请求 caffeinate -i…）",
    kaEnded: "已结束（防休眠已退出，不自动重启）",
    kaUnavailable: "不可用（caffeinate 启动失败，不自动重启）",
    kaPillOff: "防休眠：关",
    kaPillActive: "防休眠：开",
    kaPillStarting: "防休眠：启动中",
    kaPillEnded: "防休眠：已退出",
    kaPillUnavailable: "防休眠：不可用",
    pickerChanged: "已选手机发生变化，请核对更新后的设备并重新选择。",
    pickerChecking: "正在检查已连接的设备…",
    pickerChecked: function (count: number): string {
      return "已检查：共发现 " + count + " 台符合条件的设备。";
    },
    pickerRefreshFailed: function (msg: string): string {
      return "刷新失败：" + msg;
    },
    pollRetryWarn: "与本地借出服务的连接暂时中断，正在重试… 如果服务仍在运行，停止按钮仍可使用（持续异常可运行 device-slot lend status 查看）。",
    ended: {
      caller_released: {
        heading: "请求方已释放",
        summary: function (dev: string): string {
          return dev ? ("请求方已结束使用并释放 " + dev + "。") : "请求方已结束使用并释放设备。";
        }
      },
      owner_revoked: {
        heading: "你已停止借出",
        summary: function (dev: string): string {
          return dev ? ("你已停止借出 " + dev + "，设备访问权限已撤销。") : "你已停止借出，设备访问权限已撤销。";
        }
      },
      expired: {
        heading: "借出已到期",
        summary: function (dev: string): string {
          return dev ? ("已到达截止时间，" + dev + " 的借出已自动结束。") : "已到达借出截止时间。";
        }
      },
      liveness_lost: {
        heading: "连接已超时断开",
        summary: function (): string {
          return "加密通道在 30 秒内未收到对端存活确认，本次借出已自动结束。";
        }
      },
      path_negotiation_lost: {
        heading: "路径协商失败",
        summary: function (): string {
          return "未能在超时前完成数据路径协商，本次借出已中止。";
        }
      },
      transport_error: {
        heading: "传输连接异常",
        summary: function (): string {
          return "加密传输通道发生异常，本次借出已结束。";
        }
      },
      broker_closed: {
        heading: "中继已关闭连接",
        summary: function (): string {
          return "中继服务关闭了本次会话通道，本次借出已结束。";
        }
      },
      interrupted: {
        heading: "会话已中断",
        summary: function (): string {
          return "本次借出已被本地信号中断并撤销。";
        }
      },
      disconnected: {
        heading: "连接已断开",
        summary: function (): string {
          return "中继连接已断开，本次借出已结束。";
        }
      },
      denied: {
        heading: "已拒绝请求",
        summary: function (): string {
          return "你已拒绝此次借出请求，并已通知请求方。";
        }
      },
      cancelled: {
        heading: "已取消",
        summary: function (): string {
          return "未借出任何设备。该邀请链接未被消耗，在过期前仍可再次使用。";
        }
      },
      offer_expired: {
        heading: "邀请链接已过期",
        summary: function (): string {
          return "在完成授权前，该邀请链接已过期。请让对方重新发送链接。";
        }
      },
      caller_gone: {
        heading: "请求方已离开",
        summary: function (): string {
          return "中继服务上已没有等待中的请求方，或该链接已被使用。请让对方重新发起借用。";
        }
      },
      broker_unreachable: {
        heading: "无法连接中继服务",
        summary: function (): string {
          return "无法连接到已配置的中继服务，或网络已中断。请检查网络后重试。";
        }
      },
      tls_pin_failed: {
        heading: "安全校验失败",
        summary: function (): string {
          return "远程请求方的 TLS 1.3 密钥指纹或协议校验未通过，连接已中止，未共享任何设备。";
        }
      },
      superseded: {
        heading: "邀请链接已被使用",
        summary: function (): string {
          return "该邀请链接已被消耗，请让对方发送新的链接。";
        }
      },
      lend_route_occupied: {
        heading: "此邀请已有连接正在处理",
        summary: function (): string {
          return "此邀请已有连接正在处理。若误开，请在误开的授权窗口取消，再用同一条未过期的邀请重试。";
        }
      },
      broker_rate_limited: {
        heading: "中继服务容量已满或触发限流",
        summary: function (): string {
          return "中继服务当前请求过多或容量已满，请稍等片刻后用同一条未过期的邀请重试。";
        }
      },
      local_duplicate: {
        heading: "此邀请已在本地打开",
        summary: function (): string {
          return "本机已有另一个 device-slot 授权窗口正在处理这条邀请，请切换到已打开的授权窗口继续。";
        }
      },
      own_invitation: {
        heading: "这是你创建的邀请",
        summary: function (): string {
          return "这是你创建的邀请，请发给设备持有人，不要在发起借用的电脑上打开。";
        }
      },
      resource_locked: {
        heading: "本地设备锁暂时不可用",
        summary: function (): string {
          return "本机设备锁正被其他进程持有，请稍后重试。";
        }
      },
      cleanup_pending: {
        heading: "设备等待清理恢复",
        summary: function (): string {
          return "上次会话的清理未完成，设备已被安全隔离。请运行 device-slot unpark 后重试。";
        }
      },
      failed: {
        heading: "借出失败",
        summary: function (): string {
          return "无法完成此次借出会话，未共享任何设备或会话已中止。请查看下方详情后重试。";
        }
      },
      fallback: {
        heading: "借出已结束",
        summary: function (_dev: string, detail?: string): string {
          return detail || "本次借出会话已结束。";
        }
      }
    }
  },
  en: {
    langAttr: "en",
    langLabel: "Language",
    stepperLabel: "Lend progress",
    stepConnect: "Connecting",
    stepReview: "Review & Pick",
    stepActive: "Lending",
    stepEnded: "Ended",
    unverifiedCaller: "[UNVERIFIED REMOTE CALLER]",
    loadingHeading: "Connecting to local lend worker…",
    loadingDesc: "Authenticating this tab with the local worker and loading live status.",
    connectingHeading: "Connecting to remote caller…",
    connectingDesc: "Establishing an encrypted connection through the configured broker and verifying the invitation fingerprint. No device has been shared yet.",
    authHeading: "Session link unavailable",
    authMsg: "This tab does not hold an active session token. Closing or reloading a tab never approves, denies, or revokes a lend.",
    authHint1: "If a lend is active, open ",
    authHint2: " from Finder (or run ",
    authHint3: ") to reopen the live page. If you have not granted yet, click the original link again.",
    pendingHeading: "Review remote lend request",
    pendingLead: "Compare this caller fingerprint with the one in your chat message before granting access.",
    dtCaller: "Caller",
    dtFp: "Caller key fingerprint (C)",
    dtBroker: "Broker",
    dtRights: "Rights",
    dtDeadline: "Duration",
    advisoryLabel: "Advisory command (unverified; caller may run anything allowed by granted rights):",
    rightsDebug: "debug (full ADB shell/install/logcat plus screen video and input; grants shell so caller can push/run binaries; no forward, reverse, or DevTools)",
    rightsDebugIOS: "debug (remote iOS CLI debugging: install, launch, inspect apps/logs, screenshot, and app data pull/push; CLI-only, no live screen stream)",
    rightsDebugIOSScreen: "debug (remote iOS debugging: install, launch, inspect apps/logs, app data pull/push, and screen video/input)",
    rightsInteract: "interact (live screen video plus touch/key/text/scroll input; no clipboard, no ADB shell, no device properties)",
    rightsView: "view (live screen video only; no input injection, no ADB shell, no device properties)",
    rightsInfo: "info (read-only device state and fixed model/SDK properties; no screen or ADB shell)",
    rightsDebugShort: "debug (full ADB debugging + screen)",
    rightsDebugShortIOS: "debug (remote iOS CLI debugging)",
    rightsDebugShortIOSScreen: "debug (remote iOS debugging + screen)",
    rightsInteractShort: "interact (screen view & input)",
    rightsViewShort: "view (view-only screen)",
    rightsInfoShort: "info (read-only device info)",
    pickerHeading: "Available devices",
    pickerLegend: "Choose a device to lend",
    deviceEmpty: "No matching devices detected. Connect a device over USB or start a simulator, then click Check Again.",
    deviceFilteredEmpty: function (filterLabel: string): string {
      return "No devices match the caller filter (" + filterLabel + "). Connect a matching device and click Check Again, or click Deny.";
    },
    discoveryErrPrefix: "Device discovery error: ",
    filterAllDevices: "All devices",
    filterAndroid: "Android",
    filterIOS: "iOS",
    filterPhysical: "Physical",
    filterSimulator: "Simulator",
    filterScreenRequired: "Screen required",
    groupAndroidPhysical: "Android · Physical",
    groupAndroidEmulator: "Android · Emulator",
    groupIOSPhysical: "iOS · Physical",
    groupIOSSimulator: "iOS · Simulator",
    keepAwakeTitle: "Keep this Mac awake while lending",
    keepAwakeDescUntil: function (hhmm: string): string {
      return "Holds caffeinate -i until " + hhmm + " (display and lid sleep are not held; never re-armed).";
    },
    keepAwakeDescDefault: "Holds caffeinate -i until the lend deadline (display and lid sleep are not held; never re-armed).",
    consentDebug: function (hhmm: string): string {
      return "Anyone using the caller's computer account gets ADB shell (can push and run their own binaries), install/app data access, and screen view/input on this device until " + hhmm + ". Apps installed or changes made remain after the lend ends.";
    },
    consentDebugIOSCLI: function (hhmm: string): string {
      return "Anyone using the caller's computer account can install, launch, inspect apps/logs, capture screenshots, and read/write app data on this iOS device until " + hhmm + " (CLI-only; no live screen stream). Apps installed or changes made remain after the lend ends.";
    },
    consentDebugIOSScreen: function (hhmm: string): string {
      return "Anyone using the caller's computer account can install, launch, inspect apps/logs, read/write app data, and view/control the screen on this iOS device until " + hhmm + ". Apps installed or changes made remain after the lend ends.";
    },
    consentInteract: function (hhmm: string): string {
      return "Anyone using the caller's computer account can view this device's live screen and inject touch, key, text, and scroll input until " + hhmm + " (no clipboard or ADB shell). UI actions made on the device remain after the lend ends.";
    },
    consentView: function (hhmm: string): string {
      return "Anyone using the caller's computer account can watch this device's live screen until " + hhmm + " (view-only; cannot tap, type, access clipboard, or run ADB shell).";
    },
    consentInfo: function (hhmm: string): string {
      return "Anyone using the caller's computer account can read device state and fixed model/SDK properties on this device until " + hhmm + " (read-only; no screen or ADB shell).";
    },
    virtualDebugNoticeEmulator: "Virtual device can reach this Mac's loopback services under Debug rights.",
    virtualDebugNoticeSimulator: "Debug rights let the borrower run programs on this Mac as you.",
    btnRefresh: "Check Again",
    btnRefreshing: "Checking…",
    btnCancel: "Cancel",
    btnCancelling: "Cancelling…",
    btnDeny: "Deny",
    btnDenying: "Denying…",
    btnGrantDebug: function (model: string): string {
      return model ? ("Grant full ADB debugging on " + model) : "Grant full ADB debugging (select a ready device)";
    },
    btnGrantDebugIOS: function (model: string): string {
      return model ? ("Grant CLI-only access on " + model) : "Grant CLI-only access (select a ready iOS device)";
    },
    btnGrantDebugIOSScreen: function (model: string): string {
      return model ? ("Grant iOS debugging on " + model) : "Grant iOS debugging (select a ready iOS device)";
    },
    btnGrantInteract: function (model: string): string {
      return model ? ("Grant screen view and input on " + model) : "Grant screen view and input (select a ready device)";
    },
    btnGrantView: function (model: string): string {
      return model ? ("Grant view-only screen on " + model) : "Grant view-only screen (select a ready device)";
    },
    btnGrantInfo: function (model: string): string {
      return model ? ("Grant read-only device info on " + model) : "Grant read-only device info (select a ready device)";
    },
    btnGranting: "Granting…",
    btnStopGranting: "Stop",
    btnStop: "Stop lending now",
    btnStopping: "Stopping…",
    pendingFootnote: "Cancel closes this prompt (the link stays valid until expiry); Deny rejects and notifies the caller. Closing this tab never grants or revokes.",
    grantingHeading: "Activating lend…",
    grantingDesc: "Waiting for the remote caller to accept the grant and connect.",
    dtGrantingDevice: "Selected device",
    dtGrantingFp: "Caller key fingerprint (C)",
    dtGrantingRights: "Granted rights",
    localTimeSuffix: " local",
    activeHeading: "Lend active",
    countdownLabel: "Time remaining",
    dtActiveFp: "Caller key fingerprint (C)",
    dtActiveRights: "Rights",
    dtActiveLease: "Lease / Fence",
    dtActivePath: "Initial path",
    dtActiveLink: "Link",
    dtActiveWDA: "iOS Screen (WDA)",
    activeDetailsSummary: "Connection & keep-awake details",
    deviceScrollCue: "Scroll for more devices",
    capADB: "ADB",
    capIOSCLI: "iOS CLI",
    capLiveScreen: "Live screen",
    capTouch: "Touch",
    capViewOnly: "View only",
    capInfoOnly: "Info only",
    wdaStatusReady: "ready",
    wdaStatusFailed: function (r: string): string {
      return "CLI only: wda_unavailable(" + r + ")";
    },
    deviceCLIOnly: function (elig: string, kind: string, needsScreen: boolean): string {
      const cmd = (kind === "physical")
        ? "device-slot lend setup --ios --apple-team-id <TEAM>"
        : "device-slot lend setup --ios";
      const prefix = needsScreen ? "Screen unavailable · CLI only" : "CLI only";
      return prefix + " (" + elig + "): " + cmd;
    },
    deviceMutexLocked: "Locked · virtual device exclusive",
    deviceInUse: function (reason: string): string {
      return "In use: " + (reason || "currently leased");
    },
    linkLive: "live",
    linkReconnecting: "reconnecting",
    linkEnded: "ended",
    linkEpoch: function (n: number): string {
      return "epoch " + n;
    },
    linkReconnects: function (n: number): string {
      return n + (n === 1 ? " reconnect" : " reconnects");
    },
    linkSwitches: function (n: number): string {
      return n + (n === 1 ? " switch" : " switches");
    },
    dtActiveKA: "Keep-awake",
    activeFoot1: "Closing this tab keeps the lend running until the deadline or caller release. Open ",
    activeFoot2: " from Finder to reopen this page.",
    dtEndedDevice: "Device",
    dtEndedCause: "Cause",
    dtEndedPath: "Data path",
    dtEndedTiming: "Setup timing",
    dtEndedOwnerAttr: "Owner attribution",
    dtEndedCallerAttr: "Caller attribution",
    dtEndedAt: "Ended at",
    endedFootnote: "You can close this tab safely. The local worker and listener have stopped.",
    noneDevice: "(none)",
    deviceBusy: function (reason?: string): string {
      if (reason === "virtual_device_exclusive") {
        return "Locked · virtual device exclusive";
      }
      return "In use: " + (reason || "currently leased");
    },
    deviceReady: "Ready",
    deviceReadyBoot: "Shutdown · boots on grant",
    deviceUnauthorized: "Unauthorized: accept the USB debugging prompt on the device, then click Check Again",
    deviceOffline: "Offline: check USB cable or reconnect the device",
    deviceUnavailable: "Unavailable",
    durUntil: function (dur: string, hhmm: string, clamped: boolean): string {
      return dur + ", until " + hhmm + " local (non-renewable)" + (clamped ? " (clamped to owner max)" : "");
    },
    activeUntil: function (hhmmss: string): string {
      return "Until " + hhmmss + " local (non-renewable)";
    },
    leaseFence: function (leaseId?: string, fence?: number): string {
      return (leaseId || "") + " (fence " + String(fence || 0) + ")";
    },
    kaOff: "Off",
    kaActive: function (hhmm: string): string {
      return "Active (caffeinate -i until " + hhmm + ")";
    },
    kaStarting: "Starting (requesting caffeinate -i…)",
    kaEnded: "Ended (keep-awake assertion stopped; not re-armed)",
    kaUnavailable: "Unavailable (caffeinate could not start; not re-armed)",
    kaPillOff: "Keep-awake: off",
    kaPillActive: "Keep-awake: on",
    kaPillStarting: "Keep-awake: starting",
    kaPillEnded: "Keep-awake: ended",
    kaPillUnavailable: "Keep-awake: unavailable",
    pickerChanged: "Selected phone changed; please review the updated device and select again.",
    pickerChecking: "Checking attached devices…",
    pickerChecked: function (count: number): string {
      return "Checked devices: " + count + " matching device(s) found.";
    },
    pickerRefreshFailed: function (msg: string): string {
      return "Refresh failed: " + msg;
    },
    pollRetryWarn: "Connection to local lend worker interrupted, retrying… Stop remains available if the worker is still running (check device-slot lend status if this persists).",
    ended: {
      caller_released: {
        heading: "Caller released",
        summary: function (dev: string): string {
          return dev ? ("The caller finished and released " + dev + ".") : "The caller finished and released the device.";
        }
      },
      owner_revoked: {
        heading: "Stopped by owner",
        summary: function (dev: string): string {
          return dev ? ("You stopped lending " + dev + ". Device access has been revoked.") : "You stopped lending. Device access has been revoked.";
        }
      },
      expired: {
        heading: "Lend expired",
        summary: function (dev: string): string {
          return dev ? ("The deadline passed and lending " + dev + " ended automatically.") : "The lend deadline passed.";
        }
      },
      liveness_lost: {
        heading: "Connection timed out",
        summary: function (): string {
          return "No authenticated peer liveness acknowledgement arrived within 30 s, so the lend ended.";
        }
      },
      path_negotiation_lost: {
        heading: "Path negotiation failed",
        summary: function (): string {
          return "The data path could not be negotiated before the timeout, so the lend aborted.";
        }
      },
      transport_error: {
        heading: "Transport error",
        summary: function (): string {
          return "The encrypted transport closed unexpectedly and the lend ended.";
        }
      },
      broker_closed: {
        heading: "Relay closed connection",
        summary: function (): string {
          return "The relay broker closed the session and the lend ended.";
        }
      },
      interrupted: {
        heading: "Interrupted",
        summary: function (): string {
          return "The lend was interrupted and revoked.";
        }
      },
      disconnected: {
        heading: "Disconnected",
        summary: function (): string {
          return "The relay connection closed and the lend ended.";
        }
      },
      denied: {
        heading: "Request denied",
        summary: function (): string {
          return "You denied the request. The caller was notified.";
        }
      },
      cancelled: {
        heading: "Cancelled",
        summary: function (): string {
          return "No device was lent. The link was not consumed and can still be used until its offer expires.";
        }
      },
      offer_expired: {
        heading: "Invitation expired",
        summary: function (): string {
          return "The invitation expired before a device was granted. Ask the caller to send a new link.";
        }
      },
      caller_gone: {
        heading: "Caller no longer waiting",
        summary: function (): string {
          return "No caller is waiting on the relay for this invitation, or the link was already used. Ask the caller to send a new link.";
        }
      },
      broker_unreachable: {
        heading: "Could not reach relay broker",
        summary: function (): string {
          return "Could not connect to the configured relay broker. Check your network and ask the caller to retry.";
        }
      },
      tls_pin_failed: {
        heading: "Connection verification failed",
        summary: function (): string {
          return "TLS 1.3 key pinning or protocol verification failed. The connection was closed and no device was shared.";
        }
      },
      superseded: {
        heading: "Invitation already used",
        summary: function (): string {
          return "This invitation was already consumed. Ask the caller to send a new link.";
        }
      },
      lend_route_occupied: {
        heading: "Invitation already being handled",
        summary: function (): string {
          return "Another connection is already handling this invitation. If you opened it by mistake, cancel that approval window and retry with the same unexpired invitation.";
        }
      },
      broker_rate_limited: {
        heading: "Relay at capacity or rate-limited",
        summary: function (): string {
          return "The relay broker is temporarily at capacity or rate-limiting connections. Wait a moment and retry with the same unexpired invitation.";
        }
      },
      local_duplicate: {
        heading: "Invitation already open locally",
        summary: function (): string {
          return "Another local device-slot approval window is already handling this invitation. Switch to that window to continue.";
        }
      },
      own_invitation: {
        heading: "This is your own invitation",
        summary: function (): string {
          return "This invitation was created by a running borrow on this machine. Send the link to the device owner instead of opening it yourself.";
        }
      },
      resource_locked: {
        heading: "Local device lock temporarily held",
        summary: function (): string {
          return "Another local device-slot process holds the device lock. Retry in a moment.";
        }
      },
      cleanup_pending: {
        heading: "Device pending cleanup",
        summary: function (): string {
          return "Previous session cleanup did not finish; the device is parked safely. Run device-slot unpark before lending again.";
        }
      },
      failed: {
        heading: "Lend failed",
        summary: function (): string {
          return "The lend session could not be completed. Review the details below and retry.";
        }
      },
      fallback: {
        heading: "Lend ended",
        summary: function (_dev: string, detail?: string): string {
          return detail || "The lend session ended.";
        }
      }
    }
  }
};
