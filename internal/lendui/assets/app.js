(() => {
  // src/lend/copy.ts
  var COPY = {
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
      deviceFilteredEmpty: function(filterLabel) {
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
      keepAwakeDescUntil: function(hhmm) {
        return "至 " + hhmm + " 运行 caffeinate -i（不阻止息屏或合盖，结束后不重启）。";
      },
      keepAwakeDescDefault: "至截止时间运行 caffeinate -i（不阻止息屏或合盖，结束后不重启）。",
      consentDebug: function(hhmm) {
        return "使用请求方电脑账号的任何人都可以在 " + hhmm + " 前通过 ADB shell（可推送并运行自有程序）、安装应用、读取应用数据以及查看和操作屏幕。借出结束后，已安装的应用或所做更改仍会保留。";
      },
      consentDebugIOSCLI: function(hhmm) {
        return "使用请求方电脑账号的任何人都可以在 " + hhmm + " 前通过远程 iOS CLI 在此设备上安装、启动应用、查看应用与日志、截图以及读写应用数据（仅 CLI，无实时屏幕画面）。借出结束后，已安装的应用或所做更改仍会保留。";
      },
      consentDebugIOSScreen: function(hhmm) {
        return "使用请求方电脑账号的任何人都可以在 " + hhmm + " 前通过远程 iOS 调试在此设备上安装、启动应用、查看应用与日志、读写应用数据以及查看和操作屏幕。借出结束后，已安装的应用或所做更改仍会保留。";
      },
      consentInteract: function(hhmm) {
        return "使用请求方电脑账号的任何人都可以在 " + hhmm + " 前查看这部设备的实时屏幕并进行点击、滑动、按键和文本输入（禁止剪贴板与 ADB shell）。借出期间在界面上所做的操作会保留。";
      },
      consentView: function(hhmm) {
        return "使用请求方电脑账号的任何人都可以在 " + hhmm + " 前查看这部设备的实时屏幕画面（只读查看，不能点击、输入、访问剪贴板或运行 ADB shell）。";
      },
      consentInfo: function(hhmm) {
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
      btnGrantDebug: function(model) {
        return model ? "授权 " + model + " 完整 ADB 调试" : "授权完整 ADB 调试（请先选择就绪设备）";
      },
      btnGrantDebugIOS: function(model) {
        return model ? "仅 CLI 授权 " + model + "（远程 iOS CLI 调试）" : "仅 CLI 授权（请先选择就绪 iOS 设备）";
      },
      btnGrantDebugIOSScreen: function(model) {
        return model ? "授权 " + model + " 远程 iOS 调试" : "授权远程 iOS 调试（请先选择就绪 iOS 设备）";
      },
      btnGrantInteract: function(model) {
        return model ? "授权 " + model + " 查看并操作屏幕" : "授权查看并操作屏幕（请先选择就绪设备）";
      },
      btnGrantView: function(model) {
        return model ? "授权 " + model + " 仅查看屏幕" : "授权仅查看屏幕（请先选择就绪设备）";
      },
      btnGrantInfo: function(model) {
        return model ? "授权 " + model + " 只读设备信息" : "授权只读设备信息（请先选择就绪设备）";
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
      wdaStatusFailed: function(r) {
        return "已降级为仅 CLI (wda_unavailable: " + r + ")";
      },
      deviceCLIOnly: function(elig, kind, needsScreen) {
        const cmd = kind === "physical" ? "device-slot lend setup --ios --apple-team-id <TEAM>" : "device-slot lend setup --ios";
        const prefix = needsScreen ? "不可用于屏幕请求 · CLI only" : "仅 CLI (CLI only)";
        return prefix + " (" + elig + "): " + cmd;
      },
      deviceMutexLocked: "已锁定 · 虚拟设备独占 (virtual_device_exclusive)",
      deviceInUse: function(reason) {
        return "使用中：" + (reason || "当前已借出");
      },
      linkLive: "在线",
      linkReconnecting: "重连中",
      linkEnded: "已结束",
      linkEpoch: function(n) {
        return "第 " + n + " 代";
      },
      linkReconnects: function(n) {
        return "重连 " + n + " 次";
      },
      linkSwitches: function(n) {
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
      deviceBusy: function(reason) {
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
      durUntil: function(dur, hhmm, clamped) {
        return dur + "，至本地时间 " + hhmm + "（不可续期）" + (clamped ? "（已按本机上限截断）" : "");
      },
      activeUntil: function(hhmmss) {
        return "至本地时间 " + hhmmss + "（不可续期）";
      },
      leaseFence: function(leaseId, fence) {
        return (leaseId || "") + " (fence " + String(fence || 0) + ")";
      },
      kaOff: "未开启",
      kaActive: function(hhmm) {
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
      pickerChecked: function(count) {
        return "已检查：共发现 " + count + " 台符合条件的设备。";
      },
      pickerRefreshFailed: function(msg) {
        return "刷新失败：" + msg;
      },
      pollRetryWarn: "与本地借出服务的连接暂时中断，正在重试… 如果服务仍在运行，停止按钮仍可使用（持续异常可运行 device-slot lend status 查看）。",
      ended: {
        caller_released: {
          heading: "请求方已释放",
          summary: function(dev) {
            return dev ? "请求方已结束使用并释放 " + dev + "。" : "请求方已结束使用并释放设备。";
          }
        },
        owner_revoked: {
          heading: "你已停止借出",
          summary: function(dev) {
            return dev ? "你已停止借出 " + dev + "，设备访问权限已撤销。" : "你已停止借出，设备访问权限已撤销。";
          }
        },
        expired: {
          heading: "借出已到期",
          summary: function(dev) {
            return dev ? "已到达截止时间，" + dev + " 的借出已自动结束。" : "已到达借出截止时间。";
          }
        },
        liveness_lost: {
          heading: "连接已超时断开",
          summary: function() {
            return "加密通道在 30 秒内未收到对端存活确认，本次借出已自动结束。";
          }
        },
        path_negotiation_lost: {
          heading: "路径协商失败",
          summary: function() {
            return "未能在超时前完成数据路径协商，本次借出已中止。";
          }
        },
        transport_error: {
          heading: "传输连接异常",
          summary: function() {
            return "加密传输通道发生异常，本次借出已结束。";
          }
        },
        broker_closed: {
          heading: "中继已关闭连接",
          summary: function() {
            return "中继服务关闭了本次会话通道，本次借出已结束。";
          }
        },
        interrupted: {
          heading: "会话已中断",
          summary: function() {
            return "本次借出已被本地信号中断并撤销。";
          }
        },
        disconnected: {
          heading: "连接已断开",
          summary: function() {
            return "中继连接已断开，本次借出已结束。";
          }
        },
        denied: {
          heading: "已拒绝请求",
          summary: function() {
            return "你已拒绝此次借出请求，并已通知请求方。";
          }
        },
        cancelled: {
          heading: "已取消",
          summary: function() {
            return "未借出任何设备。该邀请链接未被消耗，在过期前仍可再次使用。";
          }
        },
        offer_expired: {
          heading: "邀请链接已过期",
          summary: function() {
            return "在完成授权前，该邀请链接已过期。请让对方重新发送链接。";
          }
        },
        caller_gone: {
          heading: "请求方已离开",
          summary: function() {
            return "中继服务上已没有等待中的请求方，或该链接已被使用。请让对方重新发起借用。";
          }
        },
        broker_unreachable: {
          heading: "无法连接中继服务",
          summary: function() {
            return "无法连接到已配置的中继服务，或网络已中断。请检查网络后重试。";
          }
        },
        tls_pin_failed: {
          heading: "安全校验失败",
          summary: function() {
            return "远程请求方的 TLS 1.3 密钥指纹或协议校验未通过，连接已中止，未共享任何设备。";
          }
        },
        superseded: {
          heading: "邀请链接已被使用",
          summary: function() {
            return "该邀请链接已被消耗，请让对方发送新的链接。";
          }
        },
        lend_route_occupied: {
          heading: "此邀请已有连接正在处理",
          summary: function() {
            return "此邀请已有连接正在处理。若误开，请在误开的授权窗口取消，再用同一条未过期的邀请重试。";
          }
        },
        broker_rate_limited: {
          heading: "中继服务容量已满或触发限流",
          summary: function() {
            return "中继服务当前请求过多或容量已满，请稍等片刻后用同一条未过期的邀请重试。";
          }
        },
        local_duplicate: {
          heading: "此邀请已在本地打开",
          summary: function() {
            return "本机已有另一个 device-slot 授权窗口正在处理这条邀请，请切换到已打开的授权窗口继续。";
          }
        },
        own_invitation: {
          heading: "这是你创建的邀请",
          summary: function() {
            return "这是你创建的邀请，请发给设备持有人，不要在发起借用的电脑上打开。";
          }
        },
        resource_locked: {
          heading: "本地设备锁暂时不可用",
          summary: function() {
            return "本机设备锁正被其他进程持有，请稍后重试。";
          }
        },
        cleanup_pending: {
          heading: "设备等待清理恢复",
          summary: function() {
            return "上次会话的清理未完成，设备已被安全隔离。请运行 device-slot unpark 后重试。";
          }
        },
        failed: {
          heading: "借出失败",
          summary: function() {
            return "无法完成此次借出会话，未共享任何设备或会话已中止。请查看下方详情后重试。";
          }
        },
        fallback: {
          heading: "借出已结束",
          summary: function(_dev, detail) {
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
      deviceFilteredEmpty: function(filterLabel) {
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
      keepAwakeDescUntil: function(hhmm) {
        return "Holds caffeinate -i until " + hhmm + " (display and lid sleep are not held; never re-armed).";
      },
      keepAwakeDescDefault: "Holds caffeinate -i until the lend deadline (display and lid sleep are not held; never re-armed).",
      consentDebug: function(hhmm) {
        return "Anyone using the caller's computer account gets ADB shell (can push and run their own binaries), install/app data access, and screen view/input on this device until " + hhmm + ". Apps installed or changes made remain after the lend ends.";
      },
      consentDebugIOSCLI: function(hhmm) {
        return "Anyone using the caller's computer account can install, launch, inspect apps/logs, capture screenshots, and read/write app data on this iOS device until " + hhmm + " (CLI-only; no live screen stream). Apps installed or changes made remain after the lend ends.";
      },
      consentDebugIOSScreen: function(hhmm) {
        return "Anyone using the caller's computer account can install, launch, inspect apps/logs, read/write app data, and view/control the screen on this iOS device until " + hhmm + ". Apps installed or changes made remain after the lend ends.";
      },
      consentInteract: function(hhmm) {
        return "Anyone using the caller's computer account can view this device's live screen and inject touch, key, text, and scroll input until " + hhmm + " (no clipboard or ADB shell). UI actions made on the device remain after the lend ends.";
      },
      consentView: function(hhmm) {
        return "Anyone using the caller's computer account can watch this device's live screen until " + hhmm + " (view-only; cannot tap, type, access clipboard, or run ADB shell).";
      },
      consentInfo: function(hhmm) {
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
      btnGrantDebug: function(model) {
        return model ? "Grant full ADB debugging on " + model : "Grant full ADB debugging (select a ready device)";
      },
      btnGrantDebugIOS: function(model) {
        return model ? "Grant CLI-only access on " + model : "Grant CLI-only access (select a ready iOS device)";
      },
      btnGrantDebugIOSScreen: function(model) {
        return model ? "Grant iOS debugging on " + model : "Grant iOS debugging (select a ready iOS device)";
      },
      btnGrantInteract: function(model) {
        return model ? "Grant screen view and input on " + model : "Grant screen view and input (select a ready device)";
      },
      btnGrantView: function(model) {
        return model ? "Grant view-only screen on " + model : "Grant view-only screen (select a ready device)";
      },
      btnGrantInfo: function(model) {
        return model ? "Grant read-only device info on " + model : "Grant read-only device info (select a ready device)";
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
      wdaStatusFailed: function(r) {
        return "CLI only: wda_unavailable(" + r + ")";
      },
      deviceCLIOnly: function(elig, kind, needsScreen) {
        const cmd = kind === "physical" ? "device-slot lend setup --ios --apple-team-id <TEAM>" : "device-slot lend setup --ios";
        const prefix = needsScreen ? "Screen unavailable · CLI only" : "CLI only";
        return prefix + " (" + elig + "): " + cmd;
      },
      deviceMutexLocked: "Locked · virtual device exclusive",
      deviceInUse: function(reason) {
        return "In use: " + (reason || "currently leased");
      },
      linkLive: "live",
      linkReconnecting: "reconnecting",
      linkEnded: "ended",
      linkEpoch: function(n) {
        return "epoch " + n;
      },
      linkReconnects: function(n) {
        return n + (n === 1 ? " reconnect" : " reconnects");
      },
      linkSwitches: function(n) {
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
      deviceBusy: function(reason) {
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
      durUntil: function(dur, hhmm, clamped) {
        return dur + ", until " + hhmm + " local (non-renewable)" + (clamped ? " (clamped to owner max)" : "");
      },
      activeUntil: function(hhmmss) {
        return "Until " + hhmmss + " local (non-renewable)";
      },
      leaseFence: function(leaseId, fence) {
        return (leaseId || "") + " (fence " + String(fence || 0) + ")";
      },
      kaOff: "Off",
      kaActive: function(hhmm) {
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
      pickerChecked: function(count) {
        return "Checked devices: " + count + " matching device(s) found.";
      },
      pickerRefreshFailed: function(msg) {
        return "Refresh failed: " + msg;
      },
      pollRetryWarn: "Connection to local lend worker interrupted, retrying… Stop remains available if the worker is still running (check device-slot lend status if this persists).",
      ended: {
        caller_released: {
          heading: "Caller released",
          summary: function(dev) {
            return dev ? "The caller finished and released " + dev + "." : "The caller finished and released the device.";
          }
        },
        owner_revoked: {
          heading: "Stopped by owner",
          summary: function(dev) {
            return dev ? "You stopped lending " + dev + ". Device access has been revoked." : "You stopped lending. Device access has been revoked.";
          }
        },
        expired: {
          heading: "Lend expired",
          summary: function(dev) {
            return dev ? "The deadline passed and lending " + dev + " ended automatically." : "The lend deadline passed.";
          }
        },
        liveness_lost: {
          heading: "Connection timed out",
          summary: function() {
            return "No authenticated peer liveness acknowledgement arrived within 30 s, so the lend ended.";
          }
        },
        path_negotiation_lost: {
          heading: "Path negotiation failed",
          summary: function() {
            return "The data path could not be negotiated before the timeout, so the lend aborted.";
          }
        },
        transport_error: {
          heading: "Transport error",
          summary: function() {
            return "The encrypted transport closed unexpectedly and the lend ended.";
          }
        },
        broker_closed: {
          heading: "Relay closed connection",
          summary: function() {
            return "The relay broker closed the session and the lend ended.";
          }
        },
        interrupted: {
          heading: "Interrupted",
          summary: function() {
            return "The lend was interrupted and revoked.";
          }
        },
        disconnected: {
          heading: "Disconnected",
          summary: function() {
            return "The relay connection closed and the lend ended.";
          }
        },
        denied: {
          heading: "Request denied",
          summary: function() {
            return "You denied the request. The caller was notified.";
          }
        },
        cancelled: {
          heading: "Cancelled",
          summary: function() {
            return "No device was lent. The link was not consumed and can still be used until its offer expires.";
          }
        },
        offer_expired: {
          heading: "Invitation expired",
          summary: function() {
            return "The invitation expired before a device was granted. Ask the caller to send a new link.";
          }
        },
        caller_gone: {
          heading: "Caller no longer waiting",
          summary: function() {
            return "No caller is waiting on the relay for this invitation, or the link was already used. Ask the caller to send a new link.";
          }
        },
        broker_unreachable: {
          heading: "Could not reach relay broker",
          summary: function() {
            return "Could not connect to the configured relay broker. Check your network and ask the caller to retry.";
          }
        },
        tls_pin_failed: {
          heading: "Connection verification failed",
          summary: function() {
            return "TLS 1.3 key pinning or protocol verification failed. The connection was closed and no device was shared.";
          }
        },
        superseded: {
          heading: "Invitation already used",
          summary: function() {
            return "This invitation was already consumed. Ask the caller to send a new link.";
          }
        },
        lend_route_occupied: {
          heading: "Invitation already being handled",
          summary: function() {
            return "Another connection is already handling this invitation. If you opened it by mistake, cancel that approval window and retry with the same unexpired invitation.";
          }
        },
        broker_rate_limited: {
          heading: "Relay at capacity or rate-limited",
          summary: function() {
            return "The relay broker is temporarily at capacity or rate-limiting connections. Wait a moment and retry with the same unexpired invitation.";
          }
        },
        local_duplicate: {
          heading: "Invitation already open locally",
          summary: function() {
            return "Another local device-slot approval window is already handling this invitation. Switch to that window to continue.";
          }
        },
        own_invitation: {
          heading: "This is your own invitation",
          summary: function() {
            return "This invitation was created by a running borrow on this machine. Send the link to the device owner instead of opening it yourself.";
          }
        },
        resource_locked: {
          heading: "Local device lock temporarily held",
          summary: function() {
            return "Another local device-slot process holds the device lock. Retry in a moment.";
          }
        },
        cleanup_pending: {
          heading: "Device pending cleanup",
          summary: function() {
            return "Previous session cleanup did not finish; the device is parked safely. Run device-slot unpark before lending again.";
          }
        },
        failed: {
          heading: "Lend failed",
          summary: function() {
            return "The lend session could not be completed. Review the details below and retry.";
          }
        },
        fallback: {
          heading: "Lend ended",
          summary: function(_dev, detail) {
            return detail || "The lend session ended.";
          }
        }
      }
    }
  };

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
  function formatPathSummary(pathVal, fallbackVal, attr) {
    const p = safeEnum(pathVal, VALID_PATHS);
    let fb = safeEnum(fallbackVal, VALID_FALLBACK_REASONS);
    if (!fb && attr && typeof attr === "object") {
      fb = safeEnum(attr.fallback_reason, VALID_FALLBACK_REASONS);
    }
    let pairPart = "";
    if (attr && attr.selected_pair && typeof attr.selected_pair === "object") {
      const lt = safeEnum(attr.selected_pair.local_type, VALID_CAND_TYPES) || "unknown";
      const rt = safeEnum(attr.selected_pair.remote_type, VALID_CAND_TYPES) || "unknown";
      const fam = safeEnum(attr.selected_pair.family, VALID_FAMILIES) || "unknown";
      if (lt !== "unknown" || rt !== "unknown" || fam !== "unknown") {
        pairPart = lt + "/" + rt + " (" + fam + ")";
      }
    }
    if (!p && !fb && !pairPart) return "";
    let out = p || "unknown";
    if (fb) {
      out += " (" + fb + ")";
    } else if (pairPart) {
      out += " (" + pairPart + ")";
    }
    return out;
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
  function formatLinkSummary(c, link) {
    if (!link || typeof link !== "object") return "";
    const state = safeEnum(link.state, VALID_LINK_STATES);
    if (!state) return "";
    const parts = [
      state === "live" ? c.linkLive : state === "reconnecting" ? c.linkReconnecting : c.linkEnded
    ];
    const p = safeEnum(link.path, VALID_PATHS);
    if (p) parts.push(p);
    const epoch = safePosInt(link.epoch);
    if (epoch) parts.push(c.linkEpoch(epoch));
    const rtt = safePosInt(link.rtt_ms);
    if (rtt) parts.push(rtt + " ms");
    const rc = typeof link.reconnects === "number" && link.reconnects >= 0 ? Math.floor(link.reconnects) : 0;
    const sw = typeof link.switches === "number" && link.switches >= 0 ? Math.floor(link.switches) : 0;
    parts.push(c.linkReconnects(rc));
    parts.push(c.linkSwitches(sw));
    return parts.join(" · ");
  }
  function formatLocalHHMM(unixSec) {
    const d = new Date(unixSec * 1e3);
    const hh = String(d.getHours()).padStart(2, "0");
    const mm = String(d.getMinutes()).padStart(2, "0");
    return hh + ":" + mm;
  }
  function formatLocalHHMMSS(unixSec) {
    const d = new Date(unixSec * 1e3);
    const hh = String(d.getHours()).padStart(2, "0");
    const mm = String(d.getMinutes()).padStart(2, "0");
    const ss = String(d.getSeconds()).padStart(2, "0");
    return hh + ":" + mm + ":" + ss;
  }
  function formatLocalDateTime(isoStr, localSuffix) {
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
    return yyyy + "-" + mo + "-" + dd + " " + hh + ":" + mm + ":" + ss + localSuffix;
  }
  function formatDuration(sec) {
    const clamped = sec < 0 ? 0 : sec;
    const h = Math.floor(clamped / 3600);
    const m = Math.floor(clamped % 3600 / 60);
    const s = Math.floor(clamped % 60);
    if (h > 0) {
      return h + "h " + String(m).padStart(2, "0") + "m " + String(s).padStart(2, "0") + "s";
    }
    return String(m).padStart(2, "0") + ":" + String(s).padStart(2, "0");
  }
  function isIOSContext(st, dev) {
    if (dev && dev.platform) return dev.platform === "ios";
    if (st && st.active && st.active.platform) return st.active.platform === "ios";
    if (st && st.platform_filter === "ios") return true;
    return false;
  }
  function formatRightsFull(c, r, st, dev) {
    if (r === "debug") {
      if (isIOSContext(st, dev)) {
        return dev && dev.wda_eligibility === "eligible" ? c.rightsDebugIOSScreen : c.rightsDebugIOS;
      }
      return c.rightsDebug;
    }
    if (r === "interact") return c.rightsInteract;
    if (r === "view") return c.rightsView;
    if (r === "info") return c.rightsInfo;
    return r || "";
  }
  function formatRightsShort(c, r, st, dev) {
    if (r === "debug") {
      if (isIOSContext(st, dev)) {
        const hasScreen = dev && "wda_eligibility" in dev ? dev.wda_eligibility === "eligible" : Boolean(dev && "wda_status" in dev && dev.wda_status === "ready");
        return hasScreen ? c.rightsDebugShortIOSScreen : c.rightsDebugShortIOS;
      }
      return c.rightsDebugShort;
    }
    if (r === "interact") return c.rightsInteractShort;
    if (r === "view") return c.rightsViewShort;
    if (r === "info") return c.rightsInfoShort;
    return r || "";
  }
  function formatConsent(c, r, hhmm, st, dev) {
    if (r === "debug") {
      if (isIOSContext(st, dev)) {
        return dev && dev.wda_eligibility === "eligible" ? c.consentDebugIOSScreen(hhmm) : c.consentDebugIOSCLI(hhmm);
      }
      return c.consentDebug(hhmm);
    }
    if (r === "interact") return c.consentInteract(hhmm);
    if (r === "view") return c.consentView(hhmm);
    return c.consentInfo(hhmm);
  }
  function formatVirtualDebugNotice(c, dev, rights) {
    if (!dev || rights !== "debug") return "";
    if (dev.kind === "simulator") return c.virtualDebugNoticeSimulator;
    if (dev.kind === "emulator") return c.virtualDebugNoticeEmulator;
    return "";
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
  function deviceGroupLabel(c, key) {
    switch (key) {
      case "android-physical":
        return c.groupAndroidPhysical;
      case "android-emulator":
        return c.groupAndroidEmulator;
      case "ios-physical":
        return c.groupIOSPhysical;
      case "ios-simulator":
        return c.groupIOSSimulator;
    }
  }
  function groupOrderDevices(devices) {
    return devices.map((d, idx) => ({ d, idx, rank: GROUP_RANK[deviceGroupKey(d)] })).sort((a, b) => a.rank !== b.rank ? a.rank - b.rank : a.idx - b.idx).map((x) => x.d);
  }
  function formatFilterChip(c, st) {
    const parts = [];
    if (st.platform_filter === "android") parts.push(c.filterAndroid);
    else if (st.platform_filter === "ios") parts.push(c.filterIOS);
    if (st.kind_filter === "physical") parts.push(c.filterPhysical);
    else if (st.kind_filter === "simulator") parts.push(c.filterSimulator);
    if (st.require_screen) parts.push(c.filterScreenRequired);
    return parts.length > 0 ? parts.join(" · ") : c.filterAllDevices;
  }
  function hasRestrictiveFilter(st) {
    return Boolean(
      st.platform_filter && st.platform_filter !== "all" || st.kind_filter && st.kind_filter !== "any" || st.require_screen
    );
  }
  function activeCapabilityChips(c, rights, act, st) {
    const isIOS = isIOSContext(st, act);
    if (isIOS) {
      const wdaReady = act.wda_status === "ready";
      if (rights === "debug") {
        return wdaReady ? [c.capIOSCLI, c.capLiveScreen, c.capTouch] : [c.capIOSCLI];
      }
      if (rights === "interact") {
        return wdaReady ? [c.capLiveScreen, c.capTouch] : [];
      }
      if (rights === "view") {
        return wdaReady ? [c.capLiveScreen, c.capViewOnly] : [];
      }
      return [c.capInfoOnly];
    }
    if (rights === "debug") return [c.capADB, c.capLiveScreen, c.capTouch];
    if (rights === "interact") return [c.capLiveScreen, c.capTouch];
    if (rights === "view") return [c.capLiveScreen, c.capViewOnly];
    return [c.capInfoOnly];
  }

  // src/lend/app.ts
  var SESSION_STORAGE_KEY = "device-slot-lend-session";
  var SVG_NS = "http://www.w3.org/2000/svg";
  var PENDING_FOCUS_IDS = {
    "btn-refresh": true,
    "btn-cancel": true,
    "btn-deny": true,
    "btn-grant": true,
    "keep-awake": true
  };
  var currentLang = "zh";
  var sessionToken = "";
  var authLost = false;
  var currentState = null;
  var renderedDevices = [];
  var currentViewId = "view-loading";
  var sawPending = false;
  var sawGranting = false;
  var sawActive = false;
  var busyAction = "";
  var grantInFlight = false;
  var selectedSerial = "";
  var selectedToken = "";
  var everSawReady = false;
  var keepAwakeTouched = false;
  var lastDevicesKey = "";
  var lastActiveSemanticKey = "";
  var pendingRefreshTimer = null;
  var countdownTimer = null;
  var pollAbort = null;
  var focusedInitial = false;
  var pickerStatusState = { kind: "none", count: 0, msg: "" };
  var activeErrorState = { kind: "none", msg: "" };
  var actionErrorMsg = "";
  var connectingErrorMsg = "";
  function byId(id) {
    return document.getElementById(id);
  }
  function setText(id, text) {
    const el = byId(id);
    if (el) el.textContent = text;
  }
  function setAttr(el, name, val) {
    if (el && typeof el.setAttribute === "function") el.setAttribute(name, val);
  }
  function copy() {
    return COPY[currentLang] || COPY.zh;
  }
  function formatCallerLabel(raw) {
    if (!raw || raw === DEFAULT_CALLER_LABEL) {
      return copy().unverifiedCaller;
    }
    return raw;
  }
  function setMetaRow(dtId, wrapId, valId, text) {
    const dt = byId(dtId);
    const wrap = byId(wrapId);
    const show = Boolean(text);
    if (dt) dt.hidden = !show;
    if (wrap) wrap.hidden = !show;
    setText(valId, show ? text : "");
  }
  function readStoredSession() {
    try {
      if (window.sessionStorage && typeof window.sessionStorage.getItem === "function") {
        return window.sessionStorage.getItem(SESSION_STORAGE_KEY) || "";
      }
    } catch {
    }
    return "";
  }
  function writeStoredSession(tok) {
    try {
      if (window.sessionStorage && typeof window.sessionStorage.setItem === "function") {
        window.sessionStorage.setItem(SESSION_STORAGE_KEY, tok);
      }
    } catch {
    }
  }
  function clearStoredSession() {
    try {
      if (window.sessionStorage && typeof window.sessionStorage.removeItem === "function") {
        window.sessionStorage.removeItem(SESSION_STORAGE_KEY);
      }
    } catch {
    }
  }
  function extractBootToken() {
    const hash = window.location.hash || "";
    try {
      window.history.replaceState(null, "", window.location.pathname || "/");
    } catch {
    }
    if (hash.indexOf("#boot=") !== 0) return "";
    const tok = hash.slice(6);
    if (!/^[A-Za-z0-9_-]{32,128}$/.test(tok)) return "";
    return tok;
  }
  function apiPost(path, payload) {
    const headers = { "Content-Type": "application/json" };
    if (sessionToken) {
      headers["X-Device-Slot-Token"] = sessionToken;
    }
    return fetch(path, {
      method: "POST",
      credentials: "omit",
      cache: "no-store",
      headers,
      body: JSON.stringify(payload || {})
    }).then(
      (resp) => resp.json().catch(() => ({})).then((raw) => {
        const body = raw && typeof raw === "object" ? raw : {};
        if (!resp.ok) {
          const msg = body.error ? body.error : "HTTP " + resp.status;
          const err = new Error(msg);
          err.status = resp.status;
          if (body.state) err.state = body.state;
          throw err;
        }
        return raw;
      })
    );
  }
  function apiGetState(waitVersion, signal) {
    let url = "/api/state";
    if (waitVersion && waitVersion > 0) {
      url += "?wait_version=" + encodeURIComponent(String(waitVersion));
    }
    return fetch(url, {
      method: "GET",
      credentials: "omit",
      cache: "no-store",
      headers: { "X-Device-Slot-Token": sessionToken },
      signal
    }).then(
      (resp) => resp.json().catch(() => ({})).then((raw) => {
        const body = raw && typeof raw === "object" ? raw : {};
        if (!resp.ok) {
          const msg = body.error ? body.error : "HTTP " + resp.status;
          const err = new Error(msg);
          err.status = resp.status;
          if (body.state) err.state = body.state;
          throw err;
        }
        return raw;
      })
    );
  }
  function showOnly(viewId) {
    currentViewId = viewId;
    const ids = [
      "view-loading",
      "view-connecting",
      "view-auth-error",
      "view-pending",
      "view-granting",
      "view-active",
      "view-ended"
    ];
    for (const id of ids) {
      const el = byId(id);
      if (el) el.hidden = id !== viewId;
    }
  }
  function stopTimers() {
    if (pendingRefreshTimer !== null) {
      clearInterval(pendingRefreshTimer);
      pendingRefreshTimer = null;
    }
    if (countdownTimer !== null) {
      clearInterval(countdownTimer);
      countdownTimer = null;
    }
  }
  function selectedDevice(st) {
    if (!st || !st.devices) return null;
    for (const d of st.devices) {
      if (d.serial === selectedSerial && (d.selection_token || "") === selectedToken && d.ready) {
        return d;
      }
    }
    return null;
  }
  function setButtonVisual(btnId, labelId, spinId, text, showSpinner) {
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
  function isTransitionalView() {
    return currentViewId === "view-loading" || currentViewId === "view-connecting" || currentViewId === "view-granting";
  }
  function renderStepper() {
    const nav = byId("stepper-nav");
    const workspace = byId("workspace");
    if (currentViewId === "view-auth-error") {
      if (nav) nav.hidden = true;
      if (workspace) workspace.className = "bench is-error";
      return;
    }
    if (nav) nav.hidden = false;
    const phase = currentState ? currentState.phase : "loading";
    const isErrEnd = phase === "ended" && Boolean(currentState && currentState.terminal_cause && ERROR_CAUSES[currentState.terminal_cause]);
    if (workspace) workspace.className = isErrEnd ? "bench is-error" : "bench";
    const steps = [
      { id: "step-connect", dot: "step-connect-dot", num: "1" },
      { id: "step-review", dot: "step-review-dot", num: "2" },
      { id: "step-active", dot: "step-active-dot", num: "3" },
      { id: "step-ended", dot: "step-ended-dot", num: "4" }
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
      const step = steps[i];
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
  function renderPickerStatus() {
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
  function renderActiveErrors() {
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
  function renderPendingErrors() {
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
  function syncInteractionLocks() {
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
    const btnCancelConn = byId("btn-cancel-connecting");
    if (btnCancelConn) {
      const cancellingConn = busyAction === "cancel-connecting";
      btnCancelConn.disabled = busyAction !== "";
      setButtonVisual(
        "btn-cancel-connecting",
        "label-cancel-connecting",
        "spin-cancel-connecting",
        cancellingConn ? c.btnCancelling : c.btnCancel,
        cancellingConn
      );
    }
    const pendingLocked = busyAction !== "" || grantInFlight || !currentState || currentState.phase !== "pending";
    const btnRefresh = byId("btn-refresh");
    if (btnRefresh) {
      const refreshing = busyAction === "refresh";
      btnRefresh.disabled = pendingLocked;
      setButtonVisual("btn-refresh", "label-refresh", "spin-refresh", refreshing ? c.btnRefreshing : c.btnRefresh, refreshing);
    }
    const btnCancel = byId("btn-cancel");
    if (btnCancel) {
      const cancelling = busyAction === "cancel";
      btnCancel.disabled = pendingLocked;
      setButtonVisual("btn-cancel", "label-cancel", "spin-cancel", cancelling ? c.btnCancelling : c.btnCancel, cancelling);
    }
    const btnDeny = byId("btn-deny");
    if (btnDeny) {
      const denying = busyAction === "deny";
      btnDeny.disabled = pendingLocked;
      setButtonVisual("btn-deny", "label-deny", "spin-deny", denying ? c.btnDenying : c.btnDeny, denying);
    }
    const kaBox = byId("keep-awake");
    if (kaBox) {
      kaBox.disabled = pendingLocked;
      const parent = kaBox.parentNode;
      if (parent && typeof parent.className === "string") {
        parent.className = pendingLocked ? "checkbox-row is-disabled" : "checkbox-row";
      }
    }
    const list = byId("device-list");
    if (list && list.children) {
      const devices = renderedDevices.length === list.children.length ? renderedDevices : currentState && currentState.devices || [];
      for (let i = 0; i < list.children.length; i++) {
        const label = list.children[i];
        const radio = label && label.children ? label.children[0] : void 0;
        const dev = devices[i];
        const ready = Boolean(dev && dev.ready);
        const isSelected = Boolean(
          dev && ready && dev.serial === selectedSerial && (dev.selection_token || "") === selectedToken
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
    const btnGrant = byId("btn-grant");
    if (btnGrant) {
      const granting = busyAction === "grant" || grantInFlight;
      const devSel = currentState ? selectedDevice(currentState) : null;
      const model = devSel ? devSel.display_name : "";
      let grantText;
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
        grantText = devSel && devSel.wda_eligibility === "eligible" ? c.btnGrantDebugIOSScreen(model) : c.btnGrantDebugIOS(model);
      } else {
        grantText = c.btnGrantDebug(model);
      }
      btnGrant.disabled = pendingLocked || !devSel;
      setButtonVisual("btn-grant", "label-grant", "spin-grant", grantText, granting);
    }
    const stopping = busyAction === "stop";
    const btnStopPending = byId("btn-stop-pending");
    if (btnStopPending) {
      const showPendingStop = currentState !== null && currentState.phase === "pending" && (grantInFlight || busyAction === "stop");
      btnStopPending.hidden = !showPendingStop;
      btnStopPending.disabled = !showPendingStop || stopping;
      setButtonVisual(
        "btn-stop-pending",
        "label-stop-pending",
        "spin-stop-pending",
        stopping ? c.btnStopping : c.btnStopGranting,
        stopping
      );
    }
    const btnStopGranting = byId("btn-stop-granting");
    if (btnStopGranting) {
      btnStopGranting.disabled = stopping;
      setButtonVisual(
        "btn-stop-granting",
        "label-stop-granting",
        "spin-stop-granting",
        stopping ? c.btnStopping : c.btnStopGranting,
        stopping
      );
    }
    const btnStop = byId("btn-stop");
    if (btnStop) {
      btnStop.disabled = stopping;
      setButtonVisual("btn-stop", "label-stop", "spin-stop", stopping ? c.btnStopping : c.btnStop, stopping);
    }
    renderStepper();
  }
  function applyStaticTranslations() {
    const c = copy();
    if (document.documentElement) document.documentElement.lang = c.langAttr;
    const langSwitch = byId("lang-switch");
    if (langSwitch) {
      langSwitch.className = currentLang === "en" ? "lang-switch is-en" : "lang-switch";
      setAttr(langSwitch, "aria-label", c.langLabel);
    }
    setAttr(byId("stepper-nav"), "aria-label", c.stepperLabel);
    const btnZh = byId("btn-lang-zh");
    const btnEn = byId("btn-lang-en");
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
  function updateConsentAndGrantButton(st) {
    const c = copy();
    const deadlineUnix = (st.now_unix || Math.floor(Date.now() / 1e3)) + (st.effective_ttl_sec || 0);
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
  function makeSilhouette(kind) {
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
  function formatDeviceIdentity(model, serial) {
    const m = (model || "").trim();
    const s = (serial || "").trim();
    if (m && s && m !== s) return m + " (" + s + ")";
    return m || s;
  }
  function formatLinkPill(c, link, fallbackPath) {
    if (!link || !link.state) return fallbackPath;
    const parts = [];
    if (link.state === "reconnecting") {
      parts.push(c.linkReconnecting);
    } else if (link.state === "ended") {
      parts.push(c.linkEnded);
    }
    if (link.path) parts.push(link.path);
    if (typeof link.rtt_ms === "number" && link.rtt_ms > 0) parts.push(link.rtt_ms + " ms");
    return parts.length > 0 ? parts.join(" · ") : fallbackPath;
  }
  function updateDeviceScrollCue() {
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
  function renderDevices(st) {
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
        countEl.textContent = readyCount === devices.length ? `${devices.length} ready` : `${readyCount} of ${devices.length} ready`;
      } else {
        countEl.textContent = readyCount === devices.length ? `${devices.length} 台就绪` : `${readyCount}/${devices.length} 台就绪`;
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
      (d) => d.serial === selectedSerial && (d.selection_token || "") === selectedToken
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
        const only = readyDevices[0];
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
      r: Boolean(st.require_screen)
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
        emptyEl.textContent = hasRestrictiveFilter(st) ? c.deviceFilteredEmpty(formatFilterChip(c, st)) : c.deviceEmpty;
        emptyEl.hidden = Boolean(st.discovery_error);
      }
      updateConsentAndGrantButton(st);
      return selectionCleared;
    }
    if (emptyEl) emptyEl.hidden = true;
    const pendingLocked = busyAction !== "";
    const needsScreen = Boolean(
      st.require_screen || st.requested_rights === "view" || st.requested_rights === "interact"
    );
    let lastGroup = "";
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
      const radio = document.createElement("input");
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
        d.platform === "ios" && d.wda_eligibility && d.wda_eligibility !== "eligible"
      );
      if (d.busy) {
        detail.className += " device-warn";
        detail.textContent = c.deviceBusy(d.busy_reason);
      } else if (isIneligibleIOS && (d.state === "device" || d.state === "booted" || d.state === "shutdown" && d.requires_boot)) {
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
        detail.textContent = isIneligibleIOS ? c.deviceCLIOnly(d.wda_eligibility || "", d.kind || "", needsScreen) : c.deviceUnauthorized;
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
  function renderActiveCaps(c, effRights, act, st) {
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
  function updateCountdown(st) {
    if (!st || !st.active || typeof st.active.expires_unix !== "number") return;
    let rem = st.active.expires_unix - Math.floor(Date.now() / 1e3);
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
  function abortPoll() {
    if (pollAbort) {
      pollAbort.abort();
      pollAbort = null;
    }
  }
  function enterAuthError() {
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
  function focusNoScroll(el) {
    if (!el || typeof el.focus !== "function") return;
    try {
      el.focus({ preventScroll: true });
    } catch {
      el.focus();
    }
  }
  function capturePendingFocus() {
    const el = document.activeElement;
    if (!el) return null;
    if (el.id && PENDING_FOCUS_IDS[el.id]) {
      return { kind: "id", id: el.id };
    }
    if (el.type === "radio" && el.name === "serial" && typeof el._serial === "string") {
      return { kind: "radio", serial: el._serial, selectionToken: el._selectionToken || "" };
    }
    return null;
  }
  function restorePendingFocus(saved) {
    if (!saved || authLost || busyAction !== "" || !currentState || currentState.phase !== "pending") return;
    const cur = document.activeElement;
    if (cur && cur !== document.body && cur !== document.documentElement) return;
    if (saved.kind === "id") {
      const target = byId(saved.id);
      if (target && !target.disabled && !target.hidden) {
        focusNoScroll(target);
      }
      return;
    }
    const list = byId("device-list");
    if (!list || !list.children) return;
    for (let i = 0; i < list.children.length; i++) {
      const label = list.children[i];
      const radio = label && label.children ? label.children[0] : void 0;
      if (radio && !radio.disabled && radio._serial === saved.serial && (radio._selectionToken || "") === saved.selectionToken) {
        focusNoScroll(radio);
        return;
      }
    }
  }
  function runRefresh(isAuto) {
    if (authLost || busyAction !== "" || !currentState || currentState.phase !== "pending") return;
    const savedFocus = isAuto ? capturePendingFocus() : null;
    busyAction = "refresh";
    if (!isAuto) {
      pickerStatusState = { kind: "checking", count: 0, msg: "" };
      renderPickerStatus();
    }
    syncInteractionLocks();
    apiPost("/api/refresh", {}).then((st) => {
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
    }).catch((err) => {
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
  function renderState(st, allowTerminalRecovery = false) {
    if (!st) return { accepted: false, selectionCleared: false };
    if (authLost) {
      if (allowTerminalRecovery && st.phase === "ended") {
        authLost = false;
      } else {
        return { accepted: false, selectionCleared: false };
      }
    }
    if (currentState && typeof st.version === "number" && typeof currentState.version === "number" && st.version < currentState.version) {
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
    } else if (st.phase !== "pending" && (busyAction === "grant" || busyAction === "deny" || busyAction === "cancel" || busyAction === "refresh")) {
      busyAction = "";
    } else if (st.phase !== "connecting" && busyAction === "cancel-connecting") {
      busyAction = "";
    }
    const callerBanner = byId("caller-banner");
    const hasCaller = st.phase !== "connecting" && st.phase !== "ended" && Boolean(st.caller_label || st.caller_fingerprint);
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
      const deadlineUnix = (st.now_unix || Math.floor(Date.now() / 1e3)) + (st.effective_ttl_sec || 0);
      const clamped = Boolean(
        st.requested_ttl_sec && st.effective_ttl_sec && st.effective_ttl_sec < st.requested_ttl_sec
      );
      setText(
        "meta-deadline",
        c.durUntil(formatDuration(st.effective_ttl_sec || 0), formatLocalHHMM(deadlineUnix), clamped)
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
        const ka = byId("keep-awake");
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
      const act = st.active || {};
      setText("active-device", formatDeviceIdentity(act.model, act.serial));
      setText("active-fp", st.caller_fingerprint || "");
      const effRights = act.rights || st.requested_rights || "";
      setText("active-rights", formatRightsShort(c, effRights, st, act));
      setText("active-lease", c.leaseFence(act.lease_id, act.fence));
      const activePathText = formatPathSummary(act.path || "relay", act.fallback_reason, act.owner_attribution) || act.path || "relay";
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
      const linkPath = act.link?.path || act.path || "";
      const semanticKey = currentLang + "|" + linkState + "|" + linkPath + "|" + (act.wda_status || "") + "|" + kaState;
      if (semanticKey !== lastActiveSemanticKey) {
        lastActiveSemanticKey = semanticKey;
        const announce = byId("active-status-announce");
        if (announce) {
          const linkSemantic = linkState === "reconnecting" ? c.linkReconnecting : linkState === "ended" ? c.linkEnded : linkPath || activePathText;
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
        }, 1e3);
      }
      return { accepted: true, selectionCleared: false };
    }
    stopTimers();
    clearStoredSession();
    showOnly("view-ended");
    let devText = "";
    if (st.active && st.active.serial) {
      devText = st.active.model ? st.active.model + " (" + st.active.serial + ")" : st.active.serial;
    }
    const endedEntry = st.terminal_cause && c.ended[st.terminal_cause] || c.ended.fallback;
    setText("ended-heading", endedEntry.heading);
    setText("ended-summary", endedEntry.summary(devText, st.terminal_detail));
    const detailEl = byId("ended-detail");
    if (detailEl) {
      const isErrCause = Boolean(st.terminal_cause && ERROR_CAUSES[st.terminal_cause]);
      const showDetail = Boolean(
        st.terminal_detail && isErrCause && st.terminal_detail !== endedEntry.summary(devText, st.terminal_detail)
      );
      detailEl.textContent = showDetail ? st.terminal_detail || "" : "";
      detailEl.hidden = !showDetail;
    }
    const metaEl = byId("ended-meta");
    const rep = st.close_report || null;
    const ownerAttr = st.owner_attribution || rep && rep.attribution || null;
    const callerAttr = st.caller_attribution || rep && rep.peer_attribution || null;
    const endedPathText = formatPathSummary(
      rep && rep.path || st.active && st.active.path || "",
      rep?.fallback_reason,
      ownerAttr
    );
    const endedTimingText = formatTimingSummary(rep, ownerAttr);
    const endedOwnerAttrText = formatAttributionSummary(ownerAttr);
    const endedCallerAttrText = formatAttributionSummary(callerAttr);
    if (devText || st.terminal_cause || endedPathText || endedTimingText || endedOwnerAttrText || endedCallerAttrText) {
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
  function setLanguage(lang) {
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
  function startStatePollLoop() {
    if (!sessionToken || authLost) return;
    if (currentState && currentState.phase === "ended") return;
    abortPoll();
    const ctrl = new AbortController();
    pollAbort = ctrl;
    let retryDelayMs = 500;
    function tick() {
      if (ctrl.signal.aborted || authLost || currentState && currentState.phase === "ended") return;
      const ver = currentState ? currentState.version : 0;
      apiGetState(ver, ctrl.signal).then((st) => {
        if (ctrl.signal.aborted || authLost || currentState && currentState.phase === "ended") return;
        retryDelayMs = 500;
        if (activeErrorState.kind === "poll_retry") {
          activeErrorState = { kind: "none", msg: "" };
          renderActiveErrors();
        }
        renderState(st);
        if (currentState && currentState.phase !== "ended" && !ctrl.signal.aborted && !authLost) {
          tick();
        }
      }).catch((err) => {
        if (ctrl.signal.aborted || authLost || currentState && currentState.phase === "ended") return;
        if (err && (err.status === 401 || err.status === 403)) {
          enterAuthError();
          return;
        }
        if (currentState && (currentState.phase === "active" || currentState.phase === "granting")) {
          activeErrorState = { kind: "poll_retry", msg: "" };
          renderActiveErrors();
        }
        const wait = retryDelayMs;
        retryDelayMs = Math.min(retryDelayMs * 2, 5e3);
        setTimeout(tick, wait);
      });
    }
    tick();
  }
  function wireActions() {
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
      langSwitch.addEventListener("keydown", (ev) => {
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
        apiPost("/api/cancel", {}).then((st) => {
          if (busyAction === "cancel-connecting") busyAction = "";
          renderState(st, true);
        }).catch((err) => {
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
            apiGetState(0).then((st) => {
              if (!authLost && busyAction === "") renderState(st);
            }).catch(() => {
            });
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
        apiPost("/api/cancel", {}).then((st) => {
          if (busyAction === "cancel") busyAction = "";
          renderState(st, true);
        }).catch((err) => {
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
        apiPost("/api/deny", {}).then((st) => {
          if (busyAction === "deny") busyAction = "";
          renderState(st, true);
        }).catch((err) => {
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
        const kaInput = byId("keep-awake");
        apiPost("/api/grant", {
          serial: dev.serial,
          selection_token: dev.selection_token,
          rights: currentState.requested_rights,
          ttl_sec: currentState.effective_ttl_sec,
          keep_awake: Boolean(kaInput && kaInput.checked)
        }).then((st) => {
          grantInFlight = false;
          if (busyAction === "stop" || currentState && currentState.phase === "ended") return;
          if (busyAction === "grant") busyAction = "";
          renderState(st, true);
        }).catch((err) => {
          grantInFlight = false;
          if (busyAction === "stop" || currentState && currentState.phase === "ended") return;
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
            apiGetState(0).then((st) => {
              if (!authLost && busyAction === "" && !grantInFlight) renderState(st);
            }).catch(() => {
            });
          }
        });
      });
    }
    function doStop() {
      if (authLost || busyAction === "stop" || !currentState || currentState.phase !== "active" && currentState.phase !== "granting" && !grantInFlight) {
        return;
      }
      busyAction = "stop";
      activeErrorState = { kind: "none", msg: "" };
      renderActiveErrors();
      syncInteractionLocks();
      apiPost("/api/stop", {}).then((st) => {
        if (busyAction === "stop") busyAction = "";
        renderState(st, true);
      }).catch((err) => {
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
            apiGetState(0).then((st) => {
              if (!authLost && busyAction === "" && !grantInFlight) renderState(st);
            }).catch(() => {
            });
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
  function boot() {
    applyStaticTranslations();
    wireActions();
    syncInteractionLocks();
    const bootTok = extractBootToken();
    let sessionPromise;
    if (bootTok) {
      sessionPromise = apiPost("/api/session", { boot: bootTok }).then((res) => {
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
    sessionPromise.then((tok) => {
      sessionToken = tok;
      return apiGetState(0);
    }).then((st) => {
      renderState(st);
      if (currentState && currentState.phase !== "ended") {
        startStatePollLoop();
      }
    }).catch(() => {
      enterAuthError();
    });
  }
  if (document.readyState === "loading") {
    document.addEventListener("DOMContentLoaded", boot);
  } else {
    boot();
  }
})();
