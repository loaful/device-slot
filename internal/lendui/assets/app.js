"use strict";

(function () {
  var DEFAULT_CALLER_LABEL = "[UNVERIFIED REMOTE CALLER]";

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
      connectingDesc: "正在通过中继建立加密连接并校验指纹；此时尚未共享或读取任何手机。",
      authHeading: "会话链接不可用",
      authMsg: "此标签页未持有有效的会话令牌。关闭或刷新标签页不会批准、拒绝或撤销借出。",
      authHint1: "如果当前正在借出手机，可从访达打开 ",
      authHint2: "（或运行 ",
      authHint3: "）重新打开实时页面；如果尚未授权，请重新点击原链接。",
      pendingHeading: "核对远程借出请求",
      pendingLead: "授权前请与聊天中的请求方指纹逐字比对。",
      dtCaller: "请求方",
      dtFp: "请求方密钥指纹 (C)",
      dtBroker: "中继服务",
      dtRights: "申请权限",
      dtDeadline: "借出时长与截止时间",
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
      pickerHeading: "已连接的 Android 真机",
      pickerLegend: "选择要借出的 Android 真机",
      deviceEmpty: "未检测到 Android 真机。请通过 USB 连接手机后点击“重新检查”。",
      discoveryErrPrefix: "ADB 检测失败：",
      keepAwakeTitle: "借出期间保持这台 Mac 不休眠",
      keepAwakeDescUntil: function (hhmm) {
        return "至 " + hhmm + " 运行 caffeinate -i（不阻止息屏或合盖，结束后不重启）。";
      },
      keepAwakeDescDefault: "至截止时间运行 caffeinate -i（不阻止息屏或合盖，结束后不重启）。",
      consentDebug: function (hhmm) {
        return "使用请求方电脑账号的任何人都可以在 " + hhmm + " 前通过 ADB shell（可推送并运行自有程序）、安装应用、读取应用数据以及查看和操作屏幕。借出结束后，已安装的应用或所做更改仍会保留。";
      },
      consentDebugIOSCLI: function (hhmm) {
        return "使用请求方电脑账号的任何人都可以在 " + hhmm + " 前通过远程 iOS CLI 在此设备上安装、启动应用、查看应用与日志、截图以及读写应用数据（仅 CLI，无实时屏幕画面）。借出结束后，已安装的应用或所做更改仍会保留。";
      },
      consentDebugIOSScreen: function (hhmm) {
        return "使用请求方电脑账号的任何人都可以在 " + hhmm + " 前通过远程 iOS 调试在此设备上安装、启动应用、查看应用与日志、读写应用数据以及查看和操作屏幕。借出结束后，已安装的应用或所做更改仍会保留。";
      },
      consentInteract: function (hhmm) {
        return "使用请求方电脑账号的任何人都可以在 " + hhmm + " 前查看这部手机的实时屏幕并进行点击、滑动、按键和文本输入（禁止剪贴板与 ADB shell）。借出期间在界面上所做的操作会保留。";
      },
      consentView: function (hhmm) {
        return "使用请求方电脑账号的任何人都可以在 " + hhmm + " 前查看这部手机的实时屏幕画面（只读查看，不能点击、输入、访问剪贴板或运行 ADB shell）。";
      },
      consentInfo: function (hhmm) {
        return "使用请求方电脑账号的任何人都可以在 " + hhmm + " 前读取这部手机的设备状态与固定型号、SDK 属性（只读，不能查看屏幕或运行 ADB shell）。";
      },
      virtualDebugNoticeEmulator: "注意：Virtual device can reach this Mac's loopback services under Debug rights。",
      virtualDebugNoticeSimulator: "注意：Debug rights let the borrower run programs on this Mac as you。",
      btnRefresh: "重新检查",
      btnRefreshing: "正在检查…",
      btnCancel: "取消",
      btnCancelling: "正在取消…",
      btnDeny: "拒绝",
      btnDenying: "正在拒绝…",
      btnGrantDebug: function (model) {
        return model ? ("授权 " + model + " 完整 ADB 调试") : "授权完整 ADB 调试（请先选择就绪手机）";
      },
      btnGrantDebugIOS: function (model) {
        return model ? ("仅 CLI 授权 " + model + "（远程 iOS CLI 调试）") : "仅 CLI 授权（请先选择就绪 iOS 设备）";
      },
      btnGrantDebugIOSScreen: function (model) {
        return model ? ("授权 " + model + " 远程 iOS 调试") : "授权远程 iOS 调试（请先选择就绪 iOS 设备）";
      },
      btnGrantInteract: function (model) {
        return model ? ("授权 " + model + " 查看并操作屏幕") : "授权查看并操作屏幕（请先选择就绪手机）";
      },
      btnGrantView: function (model) {
        return model ? ("授权 " + model + " 仅查看屏幕") : "授权仅查看屏幕（请先选择就绪手机）";
      },
      btnGrantInfo: function (model) {
        return model ? ("授权 " + model + " 只读设备信息") : "授权只读设备信息（请先选择就绪手机）";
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
      wdaStatusReady: "已就绪 (ready)",
      wdaStatusFailed: function (r) { return "已降级为仅 CLI (wda_unavailable: " + r + ")"; },
      deviceCLIOnly: function (elig, kind, needsScreen) {
        var cmd = (kind === "physical")
          ? "device-slot lend setup --ios --apple-team-id <TEAM>"
          : "device-slot lend setup --ios";
        var prefix = needsScreen ? "不可用于屏幕请求 · CLI only" : "仅 CLI (CLI only)";
        return prefix + " (" + elig + "): " + cmd;
      },
      linkLive: "在线",
      linkReconnecting: "重连中",
      linkEnded: "已结束",
      linkEpoch: function (n) { return "第 " + n + " 代"; },
      linkReconnects: function (n) { return "重连 " + n + " 次"; },
      linkSwitches: function (n) { return "切换 " + n + " 次"; },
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
      deviceBusy: function (reason) {
        return "占用中：" + (reason || "当前已借出");
      },
      deviceReady: "就绪",
      deviceReadyBoot: "就绪（授权后自动启动）",
      deviceUnauthorized: "未授权：请在手机上确认 USB 调试授权弹窗，再点击“重新检查”",
      deviceOffline: "离线：请检查 USB 连接线或重新插拔手机",
      deviceUnavailable: "不可用",
      durUntil: function (dur, hhmm, clamped) {
        return dur + "，至本地时间 " + hhmm + "（不可续期）" + (clamped ? "（已按本机上限截断）" : "");
      },
      activeUntil: function (hhmmss) {
        return "至本地时间 " + hhmmss + "（不可续期）";
      },
      leaseFence: function (leaseId, fence) {
        return (leaseId || "") + " (fence " + String(fence || 0) + ")";
      },
      kaOff: "未开启",
      kaActive: function (hhmm) {
        return "运行中（caffeinate -i 至 " + hhmm + "）";
      },
      kaStarting: "正在启动（请求 caffeinate -i…）",
      kaEnded: "已结束（防休眠已退出，不自动重启）",
      kaUnavailable: "不可用（caffeinate 启动失败，不自动重启）",
      pickerChanged: "已选手机发生变化，请核对更新后的设备并重新选择。",
      pickerChecking: "正在检查已连接的手机…",
      pickerChecked: function (count) {
        return "已检查：共发现 " + count + " 台 Android 真机。";
      },
      pickerRefreshFailed: function (msg) {
        return "刷新失败：" + msg;
      },
      pollRetryWarn: "与本地借出服务的连接暂时中断，正在重试… 如果服务仍在运行，停止按钮仍可使用（持续异常可运行 device-slot lend status 查看）。",
      ended: {
        caller_released: {
          heading: "请求方已释放",
          summary: function (dev) {
            return dev ? ("请求方已结束使用并释放 " + dev + "。") : "请求方已结束使用并释放手机。";
          }
        },
        owner_revoked: {
          heading: "你已停止借出",
          summary: function (dev) {
            return dev ? ("你已停止借出 " + dev + "，设备访问权限已撤销。") : "你已停止借出，设备访问权限已撤销。";
          }
        },
        expired: {
          heading: "借出已到期",
          summary: function (dev) {
            return dev ? ("已到达截止时间，" + dev + " 的借出已自动结束。") : "已到达借出截止时间。";
          }
        },
        liveness_lost: {
          heading: "连接已超时断开",
          summary: function () {
            return "加密通道在 30 秒内未收到对端存活确认，本次借出已自动结束。";
          }
        },
        path_negotiation_lost: {
          heading: "路径协商失败",
          summary: function () {
            return "未能在超时前完成数据路径协商，本次借出已中止。";
          }
        },
        transport_error: {
          heading: "传输连接异常",
          summary: function () {
            return "加密传输通道发生异常，本次借出已结束。";
          }
        },
        broker_closed: {
          heading: "中继已关闭连接",
          summary: function () {
            return "中继服务关闭了本次会话通道，本次借出已结束。";
          }
        },
        interrupted: {
          heading: "会话已中断",
          summary: function () {
            return "本次借出已被本地信号中断并撤销。";
          }
        },
        disconnected: {
          heading: "连接已断开",
          summary: function () {
            return "中继连接已断开，本次借出已结束。";
          }
        },
        denied: {
          heading: "已拒绝请求",
          summary: function () {
            return "你已拒绝此次借出请求，并已通知请求方。";
          }
        },
        cancelled: {
          heading: "已取消",
          summary: function () {
            return "未借出任何手机。该邀请链接未被消耗，在过期前仍可再次使用。";
          }
        },
        offer_expired: {
          heading: "邀请链接已过期",
          summary: function () {
            return "在完成授权前，该邀请链接已过期。请让对方重新发送链接。";
          }
        },
        caller_gone: {
          heading: "请求方已离开",
          summary: function () {
            return "中继服务上已没有等待中的请求方，或该链接已被使用。请让对方重新发起借用。";
          }
        },
        broker_unreachable: {
          heading: "无法连接中继服务",
          summary: function () {
            return "无法连接到已配置的中继服务，或网络已中断。请检查网络后重试。";
          }
        },
        tls_pin_failed: {
          heading: "安全校验失败",
          summary: function () {
            return "远程请求方的 TLS 1.3 密钥指纹或协议校验未通过，连接已中止，未共享任何设备。";
          }
        },
        superseded: {
          heading: "邀请链接已被使用",
          summary: function () {
            return "该邀请链接已被消耗，请让对方发送新的链接。";
          }
        },
        lend_route_occupied: {
          heading: "此邀请已有连接正在处理",
          summary: function () {
            return "此邀请已有连接正在处理。若误开，请在误开的授权窗口取消，再用同一条未过期的邀请重试。";
          }
        },
        broker_rate_limited: {
          heading: "中继服务容量已满或触发限流",
          summary: function () {
            return "中继服务当前请求过多或容量已满，请稍等片刻后用同一条未过期的邀请重试。";
          }
        },
        local_duplicate: {
          heading: "此邀请已在本地打开",
          summary: function () {
            return "本机已有另一个 device-slot 授权窗口正在处理这条邀请，请切换到已打开的授权窗口继续。";
          }
        },
        own_invitation: {
          heading: "这是你创建的邀请",
          summary: function () {
            return "这是你创建的邀请，请发给手机持有人，不要在发起借用的电脑上打开。";
          }
        },
        resource_locked: {
          heading: "本地设备锁暂时不可用",
          summary: function () {
            return "本机设备锁正被其他进程持有，请稍后重试。";
          }
        },
        failed: {
          heading: "借出失败",
          summary: function () {
            return "无法完成此次借出会话，未共享任何设备或会话已中止。请查看下方详情后重试。";
          }
        },
        fallback: {
          heading: "借出已结束",
          summary: function (dev, detail) {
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
      connectingDesc: "Establishing an encrypted connection through the configured broker and verifying the invitation fingerprint. No phone has been shared yet.",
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
      dtRights: "Requested rights",
      dtDeadline: "Duration & deadline",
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
      pickerHeading: "Physical Android phones",
      pickerLegend: "Choose a physical Android phone to lend",
      deviceEmpty: "No physical Android phones detected. Plug in a phone over USB and click Check Again.",
      discoveryErrPrefix: "ADB discovery error: ",
      keepAwakeTitle: "Keep this Mac awake while lending",
      keepAwakeDescUntil: function (hhmm) {
        return "Holds caffeinate -i until " + hhmm + " (display and lid sleep are not held; never re-armed).";
      },
      keepAwakeDescDefault: "Holds caffeinate -i until the lend deadline (display and lid sleep are not held; never re-armed).",
      consentDebug: function (hhmm) {
        return "Anyone using the caller's computer account gets ADB shell (can push and run their own binaries), install/app data access, and screen view/input on this phone until " + hhmm + ". Apps installed or changes made remain after the lend ends.";
      },
      consentDebugIOSCLI: function (hhmm) {
        return "Anyone using the caller's computer account can install, launch, inspect apps/logs, capture screenshots, and read/write app data on this iOS device until " + hhmm + " (CLI-only; no live screen stream). Apps installed or changes made remain after the lend ends.";
      },
      consentDebugIOSScreen: function (hhmm) {
        return "Anyone using the caller's computer account can install, launch, inspect apps/logs, read/write app data, and view/control the screen on this iOS device until " + hhmm + ". Apps installed or changes made remain after the lend ends.";
      },
      consentInteract: function (hhmm) {
        return "Anyone using the caller's computer account can view this phone's live screen and inject touch, key, text, and scroll input until " + hhmm + " (no clipboard or ADB shell). UI actions made on the phone remain after the lend ends.";
      },
      consentView: function (hhmm) {
        return "Anyone using the caller's computer account can watch this phone's live screen until " + hhmm + " (view-only; cannot tap, type, access clipboard, or run ADB shell).";
      },
      consentInfo: function (hhmm) {
        return "Anyone using the caller's computer account can read device state and fixed model/SDK properties on this phone until " + hhmm + " (read-only; no screen or ADB shell).";
      },
      virtualDebugNoticeEmulator: "Virtual device can reach this Mac's loopback services under Debug rights.",
      virtualDebugNoticeSimulator: "Debug rights let the borrower run programs on this Mac as you.",
      btnRefresh: "Check Again",
      btnRefreshing: "Checking…",
      btnCancel: "Cancel",
      btnCancelling: "Cancelling…",
      btnDeny: "Deny",
      btnDenying: "Denying…",
      btnGrantDebug: function (model) {
        return model ? ("Grant full ADB debugging on " + model) : "Grant full ADB debugging (select a ready phone)";
      },
      btnGrantDebugIOS: function (model) {
        return model ? ("Grant CLI-only access on " + model) : "Grant CLI-only access (select a ready iOS device)";
      },
      btnGrantDebugIOSScreen: function (model) {
        return model ? ("Grant iOS debugging on " + model) : "Grant iOS debugging (select a ready iOS device)";
      },
      btnGrantInteract: function (model) {
        return model ? ("Grant screen view and input on " + model) : "Grant screen view and input (select a ready phone)";
      },
      btnGrantView: function (model) {
        return model ? ("Grant view-only screen on " + model) : "Grant view-only screen (select a ready phone)";
      },
      btnGrantInfo: function (model) {
        return model ? ("Grant read-only device info on " + model) : "Grant read-only device info (select a ready phone)";
      },
      btnGranting: "Granting…",
      btnStopGranting: "Stop",
      btnStop: "Stop lending now",
      btnStopping: "Stopping…",
      pendingFootnote: "Cancel closes this prompt (the link stays valid until expiry); Deny rejects and notifies the caller. Closing this tab never grants or revokes.",
      grantingHeading: "Activating lend…",
      grantingDesc: "Waiting for the remote caller to accept the grant and connect.",
      dtGrantingDevice: "Selected phone",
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
      wdaStatusReady: "ready",
      wdaStatusFailed: function (r) { return "CLI only: wda_unavailable(" + r + ")"; },
      deviceCLIOnly: function (elig, kind, needsScreen) {
        var cmd = (kind === "physical")
          ? "device-slot lend setup --ios --apple-team-id <TEAM>"
          : "device-slot lend setup --ios";
        var prefix = needsScreen ? "Screen unavailable · CLI only" : "CLI only";
        return prefix + " (" + elig + "): " + cmd;
      },
      linkLive: "live",
      linkReconnecting: "reconnecting",
      linkEnded: "ended",
      linkEpoch: function (n) { return "epoch " + n; },
      linkReconnects: function (n) { return n + (n === 1 ? " reconnect" : " reconnects"); },
      linkSwitches: function (n) { return n + (n === 1 ? " switch" : " switches"); },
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
      deviceBusy: function (reason) {
        return "busy: " + (reason || "currently leased");
      },
      deviceReady: "ready",
      deviceReadyBoot: "ready (boots on grant)",
      deviceUnauthorized: "unauthorized: accept the USB debugging prompt on the phone, then click Check Again",
      deviceOffline: "offline: check USB cable or reconnect the phone",
      deviceUnavailable: "unavailable",
      durUntil: function (dur, hhmm, clamped) {
        return dur + ", until " + hhmm + " local (non-renewable)" + (clamped ? " (clamped to owner max)" : "");
      },
      activeUntil: function (hhmmss) {
        return "Until " + hhmmss + " local (non-renewable)";
      },
      leaseFence: function (leaseId, fence) {
        return (leaseId || "") + " (fence " + String(fence || 0) + ")";
      },
      kaOff: "Off",
      kaActive: function (hhmm) {
        return "Active (caffeinate -i until " + hhmm + ")";
      },
      kaStarting: "Starting (requesting caffeinate -i…)",
      kaEnded: "Ended (keep-awake assertion stopped; not re-armed)",
      kaUnavailable: "Unavailable (caffeinate could not start; not re-armed)",
      pickerChanged: "Selected phone changed; please review the updated phone and select again.",
      pickerChecking: "Checking attached phones…",
      pickerChecked: function (count) {
        return "Checked phones: " + count + " physical Android phone(s) found.";
      },
      pickerRefreshFailed: function (msg) {
        return "Refresh failed: " + msg;
      },
      pollRetryWarn: "Connection to local lend worker interrupted, retrying… Stop remains available if the worker is still running (check device-slot lend status if this persists).",
      ended: {
        caller_released: {
          heading: "Caller released",
          summary: function (dev) {
            return dev ? ("The caller finished and released " + dev + ".") : "The caller finished and released the phone.";
          }
        },
        owner_revoked: {
          heading: "Stopped by owner",
          summary: function (dev) {
            return dev ? ("You stopped lending " + dev + ". Device access has been revoked.") : "You stopped lending. Device access has been revoked.";
          }
        },
        expired: {
          heading: "Lend expired",
          summary: function (dev) {
            return dev ? ("The deadline passed and lending " + dev + " ended automatically.") : "The lend deadline passed.";
          }
        },
        liveness_lost: {
          heading: "Connection timed out",
          summary: function () {
            return "No authenticated peer liveness acknowledgement arrived within 30 s, so the lend ended.";
          }
        },
        path_negotiation_lost: {
          heading: "Path negotiation failed",
          summary: function () {
            return "The data path could not be negotiated before the timeout, so the lend aborted.";
          }
        },
        transport_error: {
          heading: "Transport error",
          summary: function () {
            return "The encrypted transport closed unexpectedly and the lend ended.";
          }
        },
        broker_closed: {
          heading: "Relay closed connection",
          summary: function () {
            return "The relay broker closed the session and the lend ended.";
          }
        },
        interrupted: {
          heading: "Interrupted",
          summary: function () {
            return "The lend was interrupted and revoked.";
          }
        },
        disconnected: {
          heading: "Disconnected",
          summary: function () {
            return "The relay connection closed and the lend ended.";
          }
        },
        denied: {
          heading: "Request denied",
          summary: function () {
            return "You denied the request. The caller was notified.";
          }
        },
        cancelled: {
          heading: "Cancelled",
          summary: function () {
            return "No phone was lent. The link was not consumed and can still be used until its offer expires.";
          }
        },
        offer_expired: {
          heading: "Invitation expired",
          summary: function () {
            return "The invitation expired before a phone was granted. Ask the caller to send a new link.";
          }
        },
        caller_gone: {
          heading: "Caller no longer waiting",
          summary: function () {
            return "No caller is waiting on the relay for this invitation, or the link was already used. Ask the caller to send a new link.";
          }
        },
        broker_unreachable: {
          heading: "Could not reach relay broker",
          summary: function () {
            return "Could not connect to the configured relay broker. Check your network and ask the caller to retry.";
          }
        },
        tls_pin_failed: {
          heading: "Connection verification failed",
          summary: function () {
            return "TLS 1.3 key pinning or protocol verification failed. The connection was closed and no phone was shared.";
          }
        },
        superseded: {
          heading: "Invitation already used",
          summary: function () {
            return "This invitation was already consumed. Ask the caller to send a new link.";
          }
        },
        lend_route_occupied: {
          heading: "Invitation already being handled",
          summary: function () {
            return "Another connection is already handling this invitation. If you opened it by mistake, cancel that approval window and retry with the same unexpired invitation.";
          }
        },
        broker_rate_limited: {
          heading: "Relay at capacity or rate-limited",
          summary: function () {
            return "The relay broker is temporarily at capacity or rate-limiting connections. Wait a moment and retry with the same unexpired invitation.";
          }
        },
        local_duplicate: {
          heading: "Invitation already open locally",
          summary: function () {
            return "Another local device-slot approval window is already handling this invitation. Switch to that window to continue.";
          }
        },
        own_invitation: {
          heading: "This is your own invitation",
          summary: function () {
            return "This invitation was created by a running borrow on this machine. Send the link to the phone owner instead of opening it yourself.";
          }
        },
        resource_locked: {
          heading: "Local device lock temporarily held",
          summary: function () {
            return "Another local device-slot process holds the device lock. Retry in a moment.";
          }
        },
        failed: {
          heading: "Lend failed",
          summary: function () {
            return "The lend session could not be completed. Review the details below and retry.";
          }
        },
        fallback: {
          heading: "Lend ended",
          summary: function (dev, detail) {
            return detail || "The lend session ended.";
          }
        }
      }
    }
  };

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

  function safeEnum(val, allow) {
    return (typeof val === "string" && allow[val]) ? val : "";
  }

  function safePosInt(val) {
    return (typeof val === "number" && isFinite(val) && val > 0) ? Math.floor(val) : 0;
  }

  function countFamilyTotal(fc) {
    if (!fc || typeof fc !== "object") return 0;
    var sum = 0;
    var fams = ["ipv4", "ipv6"];
    var types = ["host", "srflx", "prflx", "relay"];
    for (var i = 0; i < fams.length; i++) {
      var bucket = fc[fams[i]];
      if (!bucket || typeof bucket !== "object") continue;
      for (var j = 0; j < types.length; j++) {
        sum += safePosInt(bucket[types[j]]);
      }
    }
    return sum;
  }

  function formatPathSummary(pathVal, fallbackVal, attr) {
    var p = safeEnum(pathVal, VALID_PATHS);
    var fb = safeEnum(fallbackVal, VALID_FALLBACK_REASONS);
    if (!fb && attr && typeof attr === "object") {
      fb = safeEnum(attr.fallback_reason, VALID_FALLBACK_REASONS);
    }
    var pairPart = "";
    if (attr && attr.selected_pair && typeof attr.selected_pair === "object") {
      var lt = safeEnum(attr.selected_pair.local_type, VALID_CAND_TYPES) || "unknown";
      var rt = safeEnum(attr.selected_pair.remote_type, VALID_CAND_TYPES) || "unknown";
      var fam = safeEnum(attr.selected_pair.family, VALID_FAMILIES) || "unknown";
      if (lt !== "unknown" || rt !== "unknown" || fam !== "unknown") {
        pairPart = lt + "/" + rt + " (" + fam + ")";
      }
    }
    if (!p && !fb && !pairPart) return "";
    var out = p || "unknown";
    if (fb) {
      out += " (" + fb + ")";
    } else if (pairPart) {
      out += " (" + pairPart + ")";
    }
    return out;
  }

  function formatTimingSummary(rep, ownerAttr) {
    var parts = [];
    var neg = safePosInt(rep && rep.negotiate_ms) || safePosInt(ownerAttr && ownerAttr.negotiate_ms);
    var dir = safePosInt(rep && rep.direct_attempt_ms) || safePosInt(ownerAttr && ownerAttr.direct_attempt_ms);
    var setup = safePosInt(rep && rep.setup_ms);
    if (neg > 0) parts.push("negotiate=" + neg + "ms");
    if (dir > 0) parts.push("direct=" + dir + "ms");
    if (setup > 0) parts.push("setup=" + setup + "ms");
    return parts.join(" ");
  }

  function formatAttributionSummary(attr) {
    if (!attr || typeof attr !== "object") return "";
    var parts = [];
    var neg = safePosInt(attr.negotiate_ms);
    var dir = safePosInt(attr.direct_attempt_ms);
    if (neg > 0) parts.push("neg=" + neg + "ms");
    if (dir > 0) parts.push("dir=" + dir + "ms");
    var ph = attr.phases;
    if (ph && typeof ph === "object") {
      var phaseMap = [
        ["gather_ms", "gather"],
        ["first_remote_wave_ms", "wave"],
        ["ice_selected_ms", "ice"],
        ["quic_ms", "quic"],
        ["lane_auth_ms", "lane"],
        ["ws_setup_ms", "ws"],
        ["commit_ms", "commit"]
      ];
      for (var i = 0; i < phaseMap.length; i++) {
        var v = safePosInt(ph[phaseMap[i][0]]);
        if (v > 0) parts.push(phaseMap[i][1] + "=" + v + "ms");
      }
    }
    var cands = attr.candidates;
    if (cands && typeof cands === "object") {
      var cTot = countFamilyTotal(cands.collected);
      var sTot = countFamilyTotal(cands.sent);
      var aTot = countFamilyTotal(cands.accepted);
      if (cTot > 0 || sTot > 0 || aTot > 0) {
        parts.push("cand=" + cTot + "/" + sTot + "/" + aTot);
      }
    }
    var sp = attr.selected_pair;
    if (sp && typeof sp === "object") {
      var lt = safeEnum(sp.local_type, VALID_CAND_TYPES) || "unknown";
      var rt = safeEnum(sp.remote_type, VALID_CAND_TYPES) || "unknown";
      var fam = safeEnum(sp.family, VALID_FAMILIES) || "unknown";
      parts.push("pair=" + lt + "/" + rt + "/" + fam);
    }
    var fb = safeEnum(attr.fallback_reason, VALID_FALLBACK_REASONS);
    if (fb) parts.push("fb=" + fb);
    return parts.join(" ");
  }

  var VALID_LINK_STATES = {
    live: true,
    reconnecting: true,
    ended: true
  };

  // formatLinkSummary renders the zero-secret link telemetry (closed enums
  // and counters only): state, path, epoch, RTT, reconnects and switches.
  function formatLinkSummary(c, link) {
    if (!link || typeof link !== "object") return "";
    var state = safeEnum(link.state, VALID_LINK_STATES);
    if (!state) return "";
    var parts = [state === "live" ? c.linkLive : (state === "reconnecting" ? c.linkReconnecting : c.linkEnded)];
    var path = safeEnum(link.path, VALID_PATHS);
    if (path) parts.push(path);
    var epoch = safePosInt(link.epoch);
    if (epoch) parts.push(c.linkEpoch(epoch));
    var rtt = safePosInt(link.rtt_ms);
    if (rtt) parts.push(rtt + " ms");
    var rc = typeof link.reconnects === "number" && link.reconnects >= 0 ? Math.floor(link.reconnects) : 0;
    var sw = typeof link.switches === "number" && link.switches >= 0 ? Math.floor(link.switches) : 0;
    parts.push(c.linkReconnects(rc));
    parts.push(c.linkSwitches(sw));
    return parts.join(" · ");
  }

  function setMetaRow(dtId, wrapId, valId, text) {
    var dt = byId(dtId);
    var wrap = byId(wrapId);
    var show = Boolean(text);
    if (dt) dt.hidden = !show;
    if (wrap) wrap.hidden = !show;
    setText(valId, show ? text : "");
  }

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
    liveness_lost: true,
    path_negotiation_lost: true,
    transport_error: true,
    broker_closed: true,
    disconnected: true,
    failed: true
  };

  // Default Simplified Chinese per operator directive; optional toggle to English.
  var currentLang = "zh";
  var sessionToken = "";
  var authLost = false;
  var currentState = null;
  var currentViewId = "view-loading";
  var sawPending = false;
  var sawGranting = false;
  var sawActive = false;
  var busyAction = ""; // "" | "cancel-connecting" | "refresh" | "grant" | "deny" | "cancel" | "stop"
  var selectedSerial = "";
  var selectedToken = "";
  var everSawReady = false;
  var keepAwakeTouched = false;
  var lastDevicesKey = "";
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
    var el = byId(id);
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

  function formatLocalHHMM(unixSec) {
    var d = new Date(unixSec * 1000);
    var hh = String(d.getHours()).padStart(2, "0");
    var mm = String(d.getMinutes()).padStart(2, "0");
    return hh + ":" + mm;
  }

  function formatLocalHHMMSS(unixSec) {
    var d = new Date(unixSec * 1000);
    var hh = String(d.getHours()).padStart(2, "0");
    var mm = String(d.getMinutes()).padStart(2, "0");
    var ss = String(d.getSeconds()).padStart(2, "0");
    return hh + ":" + mm + ":" + ss;
  }

  function formatLocalDateTime(isoStr) {
    if (!isoStr) return "";
    var ms = Date.parse(isoStr);
    if (isNaN(ms)) return isoStr;
    var d = new Date(ms);
    var yyyy = String(d.getFullYear());
    var mo = String(d.getMonth() + 1).padStart(2, "0");
    var dd = String(d.getDate()).padStart(2, "0");
    var hh = String(d.getHours()).padStart(2, "0");
    var mm = String(d.getMinutes()).padStart(2, "0");
    var ss = String(d.getSeconds()).padStart(2, "0");
    return yyyy + "-" + mo + "-" + dd + " " + hh + ":" + mm + ":" + ss + copy().localTimeSuffix;
  }

  function formatDuration(sec) {
    if (sec < 0) sec = 0;
    var h = Math.floor(sec / 3600);
    var m = Math.floor((sec % 3600) / 60);
    var s = Math.floor(sec % 60);
    if (h > 0) {
      return h + "h " + String(m).padStart(2, "0") + "m " + String(s).padStart(2, "0") + "s";
    }
    return String(m).padStart(2, "0") + ":" + String(s).padStart(2, "0");
  }

  var SESSION_STORAGE_KEY = "device-slot-lend-session";

  function readStoredSession() {
    try {
      if (window.sessionStorage && typeof window.sessionStorage.getItem === "function") {
        return window.sessionStorage.getItem(SESSION_STORAGE_KEY) || "";
      }
    } catch (e) {}
    return "";
  }

  function writeStoredSession(tok) {
    try {
      if (window.sessionStorage && typeof window.sessionStorage.setItem === "function") {
        window.sessionStorage.setItem(SESSION_STORAGE_KEY, tok);
      }
    } catch (e) {}
  }

  function clearStoredSession() {
    try {
      if (window.sessionStorage && typeof window.sessionStorage.removeItem === "function") {
        window.sessionStorage.removeItem(SESSION_STORAGE_KEY);
      }
    } catch (e) {}
  }

  function extractBootToken() {
    var hash = window.location.hash || "";
    try {
      window.history.replaceState(null, "", window.location.pathname || "/");
    } catch (e) {}
    if (hash.indexOf("#boot=") !== 0) return "";
    var tok = hash.slice(6);
    if (!/^[A-Za-z0-9_-]{32,128}$/.test(tok)) return "";
    return tok;
  }

  function apiPost(path, payload) {
    var headers = { "Content-Type": "application/json" };
    if (sessionToken) {
      headers["X-Device-Slot-Token"] = sessionToken;
    }
    return fetch(path, {
      method: "POST",
      credentials: "omit",
      cache: "no-store",
      headers: headers,
      body: JSON.stringify(payload || {})
    }).then(function (resp) {
      return resp.json().catch(function () { return {}; }).then(function (body) {
        if (!resp.ok) {
          var msg = (body && body.error) ? body.error : ("HTTP " + resp.status);
          var err = new Error(msg);
          err.status = resp.status;
          if (body && body.state) {
            err.state = body.state;
          }
          throw err;
        }
        return body;
      });
    });
  }

  function apiGetState(waitVersion, signal) {
    var url = "/api/state";
    if (waitVersion && waitVersion > 0) {
      url += "?wait_version=" + encodeURIComponent(String(waitVersion));
    }
    return fetch(url, {
      method: "GET",
      credentials: "omit",
      cache: "no-store",
      headers: { "X-Device-Slot-Token": sessionToken },
      signal: signal
    }).then(function (resp) {
      return resp.json().catch(function () { return {}; }).then(function (body) {
        if (!resp.ok) {
          var msg = (body && body.error) ? body.error : ("HTTP " + resp.status);
          var err = new Error(msg);
          err.status = resp.status;
          if (body && body.state) {
            err.state = body.state;
          }
          throw err;
        }
        return body;
      });
    });
  }

  function showOnly(viewId) {
    currentViewId = viewId;
    var ids = ["view-loading", "view-connecting", "view-auth-error", "view-pending", "view-granting", "view-active", "view-ended"];
    for (var i = 0; i < ids.length; i++) {
      var el = byId(ids[i]);
      if (el) el.hidden = ids[i] !== viewId;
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
    for (var i = 0; i < st.devices.length; i++) {
      if (st.devices[i].serial === selectedSerial && st.devices[i].selection_token === selectedToken && st.devices[i].ready) {
        return st.devices[i];
      }
    }
    return null;
  }

  function setButtonVisual(btnId, labelId, spinId, text, showSpinner) {
    var labelEl = byId(labelId);
    var btnEl = byId(btnId);
    if (labelEl) {
      labelEl.textContent = text;
    } else if (btnEl) {
      btnEl.textContent = text;
    }
    var spinEl = byId(spinId);
    if (spinEl) spinEl.hidden = !showSpinner;
  }

  function isTransitionalView() {
    return currentViewId === "view-loading" || currentViewId === "view-connecting" || currentViewId === "view-granting";
  }

  function renderStepper() {
    var nav = byId("stepper-nav");
    var workspace = byId("workspace");
    if (currentViewId === "view-auth-error") {
      if (nav) nav.hidden = true;
      if (workspace) workspace.className = "bench is-error";
      return;
    }
    if (nav) nav.hidden = false;

    var phase = currentState ? currentState.phase : "loading";
    var isErrEnd = phase === "ended" && Boolean(currentState && ERROR_CAUSES[currentState.terminal_cause]);
    if (workspace) workspace.className = isErrEnd ? "bench is-error" : "bench";

    var steps = [
      { id: "step-connect", dot: "step-connect-dot", num: "1" },
      { id: "step-review", dot: "step-review-dot", num: "2" },
      { id: "step-active", dot: "step-active-dot", num: "3" },
      { id: "step-ended", dot: "step-ended-dot", num: "4" }
    ];

    var currentIdx = 0;
    var currentBusy = false;
    var maxDoneIdx = -1;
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

    for (var i = 0; i < steps.length; i++) {
      var li = byId(steps[i].id);
      var dot = byId(steps[i].dot);
      if (!li) continue;
      if (i < currentIdx && i <= maxDoneIdx) {
        li.className = "step is-done";
        setAttr(li, "aria-current", "false");
        if (dot) dot.textContent = "✓";
      } else if (i === currentIdx) {
        var cls = "step is-current";
        if (currentBusy) cls += " is-busy";
        if (isErrEnd && i === 3) cls += " is-error";
        li.className = cls;
        setAttr(li, "aria-current", "step");
        if (dot) dot.textContent = (isErrEnd && i === 3) ? "!" : steps[i].num;
      } else {
        li.className = "step is-upcoming";
        setAttr(li, "aria-current", "false");
        if (dot) dot.textContent = steps[i].num;
      }
    }
  }

  function renderPickerStatus() {
    var statusEl = byId("picker-status");
    if (!statusEl) return;
    var c = copy();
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
    var msg = "";
    if (activeErrorState.kind === "poll_retry") {
      msg = copy().pollRetryWarn;
    } else if (activeErrorState.kind === "raw") {
      msg = activeErrorState.msg;
    }
    var activeErr = byId("active-error");
    if (activeErr) {
      activeErr.textContent = msg;
      activeErr.hidden = msg === "";
    }
    var grantErr = byId("granting-error");
    if (grantErr) {
      grantErr.textContent = msg;
      grantErr.hidden = msg === "";
    }
  }

  function renderPendingErrors() {
    var actErr = byId("action-error");
    if (actErr) {
      actErr.textContent = actionErrorMsg;
      actErr.hidden = actionErrorMsg === "";
    }
    var connErr = byId("connecting-error");
    if (connErr) {
      connErr.textContent = connectingErrorMsg;
      connErr.hidden = connectingErrorMsg === "";
    }
  }

  function syncInteractionLocks() {
    var c = copy();
    var isBusy = busyAction !== "" || isTransitionalView();

    var progressTrack = byId("progress-track");
    if (progressTrack) progressTrack.hidden = !isBusy;

    var viewLoading = byId("view-loading");
    if (viewLoading) setAttr(viewLoading, "aria-busy", currentViewId === "view-loading" ? "true" : "false");

    var viewConnecting = byId("view-connecting");
    if (viewConnecting) setAttr(viewConnecting, "aria-busy", currentViewId === "view-connecting" ? "true" : "false");

    var viewPending = byId("view-pending");
    if (viewPending) setAttr(viewPending, "aria-busy", (currentViewId === "view-pending" && busyAction !== "") ? "true" : "false");

    var viewGranting = byId("view-granting");
    if (viewGranting) setAttr(viewGranting, "aria-busy", currentViewId === "view-granting" ? "true" : "false");

    var viewActive = byId("view-active");
    if (viewActive) setAttr(viewActive, "aria-busy", (currentViewId === "view-active" && busyAction === "stop") ? "true" : "false");

    // Connecting view cancel lock
    var btnCancelConn = byId("btn-cancel-connecting");
    if (btnCancelConn) {
      var cancellingConn = busyAction === "cancel-connecting";
      btnCancelConn.disabled = busyAction !== "";
      setButtonVisual("btn-cancel-connecting", "label-cancel-connecting", "spin-cancel-connecting", cancellingConn ? c.btnCancelling : c.btnCancel, cancellingConn);
    }

    // Pending view strict control locks: ANY in-flight action locks ALL controls
    var pendingLocked = busyAction !== "" || !currentState || currentState.phase !== "pending";
    var btnRefresh = byId("btn-refresh");
    if (btnRefresh) {
      var refreshing = busyAction === "refresh";
      btnRefresh.disabled = pendingLocked;
      setButtonVisual("btn-refresh", "label-refresh", "spin-refresh", refreshing ? c.btnRefreshing : c.btnRefresh, refreshing);
    }
    var btnCancel = byId("btn-cancel");
    if (btnCancel) {
      var cancelling = busyAction === "cancel";
      btnCancel.disabled = pendingLocked;
      setButtonVisual("btn-cancel", "label-cancel", "spin-cancel", cancelling ? c.btnCancelling : c.btnCancel, cancelling);
    }
    var btnDeny = byId("btn-deny");
    if (btnDeny) {
      var denying = busyAction === "deny";
      btnDeny.disabled = pendingLocked;
      setButtonVisual("btn-deny", "label-deny", "spin-deny", denying ? c.btnDenying : c.btnDeny, denying);
    }
    var kaBox = byId("keep-awake");
    if (kaBox) {
      kaBox.disabled = pendingLocked;
      if (kaBox.parentNode && typeof kaBox.parentNode.className === "string") {
        kaBox.parentNode.className = pendingLocked ? "checkbox-row is-disabled" : "checkbox-row";
      }
    }

    // Lock or restore all rendered device radio inputs
    var list = byId("device-list");
    if (list && list.children) {
      var devices = (currentState && currentState.devices) || [];
      for (var i = 0; i < list.children.length; i++) {
        var label = list.children[i];
        var radio = label && label.children ? label.children[0] : null;
        var dev = devices[i];
        var ready = Boolean(dev && dev.ready);
        var isSelected = Boolean(dev && ready && dev.serial === selectedSerial && dev.selection_token === selectedToken);
        if (radio) {
          radio.disabled = pendingLocked || !ready;
        }
        if (label) {
          var lcls = "device-option";
          if (isSelected) lcls += " is-selected";
          if (pendingLocked || !ready) lcls += " is-disabled";
          label.className = lcls;
        }
      }
    }

    // Grant button label + strict lock
    var btnGrant = byId("btn-grant");
    if (btnGrant) {
      var granting = busyAction === "grant";
      var devSel = currentState ? selectedDevice(currentState) : null;
      var model = devSel ? devSel.display_name : "";
      var grantText;
      var reqRights = currentState ? currentState.requested_rights : "";
      if (granting) {
        grantText = c.btnGranting;
      } else if (reqRights === "info") {
        grantText = c.btnGrantInfo(model);
      } else if (reqRights === "view") {
        grantText = c.btnGrantView(model);
      } else if (reqRights === "interact") {
        grantText = c.btnGrantInteract(model);
      } else if (isIOSContext(currentState, devSel)) {
        grantText = (devSel && devSel.wda_eligibility === "eligible") ? c.btnGrantDebugIOSScreen(model) : c.btnGrantDebugIOS(model);
      } else {
        grantText = c.btnGrantDebug(model);
      }
      btnGrant.disabled = pendingLocked || !devSel;
      setButtonVisual("btn-grant", "label-grant", "spin-grant", grantText, granting);
    }

    // Granting / active Stop buttons
    var stopping = busyAction === "stop";
    var btnStopGranting = byId("btn-stop-granting");
    if (btnStopGranting) {
      btnStopGranting.disabled = stopping;
      setButtonVisual("btn-stop-granting", "label-stop-granting", "spin-stop-granting", stopping ? c.btnStopping : c.btnStopGranting, stopping);
    }
    var btnStop = byId("btn-stop");
    if (btnStop) {
      btnStop.disabled = stopping;
      setButtonVisual("btn-stop", "label-stop", "spin-stop", stopping ? c.btnStopping : c.btnStop, stopping);
    }

    renderStepper();
  }

  function applyStaticTranslations() {
    var c = copy();
    if (document.documentElement) document.documentElement.lang = c.langAttr;
    var langSwitch = byId("lang-switch");
    if (langSwitch) {
      langSwitch.className = currentLang === "en" ? "lang-switch is-en" : "lang-switch";
      setAttr(langSwitch, "aria-label", c.langLabel);
    }
    setAttr(byId("stepper-nav"), "aria-label", c.stepperLabel);

    var btnZh = byId("btn-lang-zh");
    var btnEn = byId("btn-lang-en");
    if (btnZh) {
      btnZh.className = "lang-btn" + (currentLang === "zh" ? " is-active" : "");
      setAttr(btnZh, "aria-pressed", currentLang === "zh" ? "true" : "false");
    }
    if (btnEn) {
      btnEn.className = "lang-btn" + (currentLang === "en" ? " is-active" : "");
      setAttr(btnEn, "aria-pressed", currentLang === "en" ? "true" : "false");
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

  function isIOSContext(st, dev) {
    if (dev && dev.platform) return dev.platform === "ios";
    if (st && st.active && st.active.platform) return st.active.platform === "ios";
    if (st && st.platform_filter === "ios") return true;
    return false;
  }

  function formatRightsFull(c, r, st, dev) {
    if (r === "debug") {
      if (isIOSContext(st, dev)) {
        return (dev && dev.wda_eligibility === "eligible") ? c.rightsDebugIOSScreen : c.rightsDebugIOS;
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
        return (dev && dev.wda_eligibility === "eligible") ? c.rightsDebugShortIOSScreen : c.rightsDebugShortIOS;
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
        return (dev && dev.wda_eligibility === "eligible") ? c.consentDebugIOSScreen(hhmm) : c.consentDebugIOSCLI(hhmm);
      }
      return c.consentDebug(hhmm);
    }
    if (r === "interact") return c.consentInteract(hhmm);
    if (r === "view") return c.consentView(hhmm);
    return c.consentInfo(hhmm);
  }

  function selectedDeviceOf(st) {
    var devices = (st && st.devices) || [];
    for (var i = 0; i < devices.length; i++) {
      var d = devices[i];
      if (d.ready && d.serial === selectedSerial && d.selection_token === selectedToken) {
        return d;
      }
    }
    return null;
  }

  function formatVirtualDebugNotice(c, dev, rights) {
    if (!dev || rights !== "debug") return "";
    if (dev.kind === "simulator") return c.virtualDebugNoticeSimulator;
    if (dev.kind === "emulator") return c.virtualDebugNoticeEmulator;
    return "";
  }

  function updateConsentAndGrantButton(st) {
    var c = copy();
    var deadlineUnix = (st.now_unix || Math.floor(Date.now() / 1000)) + (st.effective_ttl_sec || 0);
    var hhmm = formatLocalHHMM(deadlineUnix);
    var dev = selectedDeviceOf(st);

    setText("meta-rights", formatRightsFull(c, st.requested_rights, st, dev));
    var consentText = byId("consent-text");
    if (consentText) {
      var msg = formatConsent(c, st.requested_rights, hhmm, st, dev);
      var vnotice = formatVirtualDebugNotice(c, dev, st.requested_rights);
      consentText.textContent = vnotice ? (msg + " " + vnotice) : msg;
    }
    var kaDesc = byId("keep-awake-desc");
    if (kaDesc) {
      kaDesc.textContent = st.effective_ttl_sec ? c.keepAwakeDescUntil(hhmm) : c.keepAwakeDescDefault;
    }
    syncInteractionLocks();
  }

  function renderDevices(st) {
    var c = copy();
    var devices = st.devices || [];
    var discErrEl = byId("discovery-error");
    if (discErrEl) {
      if (st.discovery_error) {
        discErrEl.textContent = c.discoveryErrPrefix + st.discovery_error;
        discErrEl.hidden = false;
      } else {
        discErrEl.textContent = "";
        discErrEl.hidden = true;
      }
    }

    var readyDevices = [];
    for (var i = 0; i < devices.length; i++) {
      if (devices[i].ready) readyDevices.push(devices[i]);
    }
    var stillValid = false;
    for (var j = 0; j < readyDevices.length; j++) {
      if (readyDevices[j].serial === selectedSerial && readyDevices[j].selection_token === selectedToken) {
        stillValid = true;
        break;
      }
    }
    var selectionCleared = false;
    if (!stillValid) {
      var hadSelection = selectedSerial !== "";
      selectedSerial = "";
      selectedToken = "";
      if (hadSelection) {
        selectionCleared = true;
        pickerStatusState = { kind: "changed", count: 0, msg: "" };
        renderPickerStatus();
      } else if (readyDevices.length === 1 && !everSawReady) {
        selectedSerial = readyDevices[0].serial;
        selectedToken = readyDevices[0].selection_token || "";
      }
    }
    if (readyDevices.length > 0) {
      everSawReady = true;
    }

    var key = JSON.stringify({ l: currentLang, d: devices, e: st.discovery_error || "", s: selectedSerial, t: selectedToken });
    if (key === lastDevicesKey) {
      updateConsentAndGrantButton(st);
      return selectionCleared;
    }
    lastDevicesKey = key;

    var list = byId("device-list");
    while (list.firstChild) {
      list.removeChild(list.firstChild);
    }

    var emptyEl = byId("device-empty");
    if (devices.length === 0) {
      if (emptyEl) emptyEl.hidden = Boolean(st.discovery_error);
      updateConsentAndGrantButton(st);
      return selectionCleared;
    }
    if (emptyEl) emptyEl.hidden = true;

    var pendingLocked = busyAction !== "";
    for (var k = 0; k < devices.length; k++) {
      var d = devices[k];
      var isSel = d.ready && d.serial === selectedSerial && d.selection_token === selectedToken;
      var label = document.createElement("label");
      var lcls = "device-option";
      if (isSel) lcls += " is-selected";
      if (pendingLocked || !d.ready) lcls += " is-disabled";
      label.className = lcls;

      var radio = document.createElement("input");
      radio.type = "radio";
      radio.name = "serial";
      radio.value = d.serial;
      radio._serial = d.serial;
      radio._selectionToken = d.selection_token || "";
      radio.disabled = pendingLocked || !d.ready;
      radio.checked = isSel;
      radio.addEventListener("change", (function (serial, tok) {
        return function () {
          if (busyAction !== "") return;
          selectedSerial = serial;
          selectedToken = tok || "";
          pickerStatusState = { kind: "none", count: 0, msg: "" };
          renderPickerStatus();
          if (currentState) updateConsentAndGrantButton(currentState);
        };
      })(d.serial, d.selection_token));

      var info = document.createElement("span");
      var title = document.createElement("span");
      title.className = "device-name";
      title.textContent = d.display_name + " (" + d.serial + ")";

      var detail = document.createElement("span");
      detail.className = "device-detail";
      var needsScreen = Boolean(st.require_screen || st.requested_rights === "view" || st.requested_rights === "interact");
      var isIneligibleIOS = d.platform === "ios" && d.wda_eligibility && d.wda_eligibility !== "eligible";
      if (d.busy) {
        detail.textContent = c.deviceBusy(d.busy_reason);
      } else if (isIneligibleIOS && (d.state === "device" || d.state === "booted" || (d.state === "shutdown" && d.requires_boot))) {
        detail.className += needsScreen ? " device-warn" : " device-ready";
        detail.textContent = c.deviceCLIOnly(d.wda_eligibility, d.kind, needsScreen);
      } else if (d.state === "device" || d.state === "booted") {
        detail.className += " device-ready";
        detail.textContent = c.deviceReady;
      } else if (d.state === "shutdown" && d.requires_boot) {
        detail.className += " device-ready";
        detail.textContent = c.deviceReadyBoot;
      } else if (d.state === "unauthorized") {
        detail.className += " device-warn";
        detail.textContent = isIneligibleIOS ? c.deviceCLIOnly(d.wda_eligibility, d.kind, needsScreen) : c.deviceUnauthorized;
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
      list.appendChild(label);
    }

    updateConsentAndGrantButton(st);
    return selectionCleared;
  }

  function updateCountdown(st) {
    if (!st || !st.active) return;
    var rem = st.active.expires_unix - Math.floor(Date.now() / 1000);
    if (rem < 0) rem = 0;
    setText("active-countdown", formatDuration(rem));
    setText("active-until", copy().activeUntil(formatLocalHHMMSS(st.active.expires_unix)));
    var fill = byId("countdown-fill");
    if (fill && fill.style) {
      var ttl = st.active.ttl_sec || st.effective_ttl_sec || 0;
      var pct = ttl > 0 ? Math.max(0, Math.min(100, (rem / ttl) * 100)) : 0;
      fill.style.width = pct.toFixed(1) + "%";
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
    stopTimers();
    abortPoll();
    var callerBanner = byId("caller-banner");
    if (callerBanner) callerBanner.hidden = true;
    showOnly("view-auth-error");
    syncInteractionLocks();
  }

  var PENDING_FOCUS_IDS = {
    "btn-refresh": true,
    "btn-cancel": true,
    "btn-deny": true,
    "btn-grant": true,
    "keep-awake": true
  };

  function focusNoScroll(el) {
    if (!el || typeof el.focus !== "function") return;
    try {
      el.focus({ preventScroll: true });
    } catch (e) {
      el.focus();
    }
  }

  function capturePendingFocus() {
    var el = document.activeElement;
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
    var cur = document.activeElement;
    if (cur && cur !== document.body && cur !== document.documentElement) return;
    if (saved.kind === "id") {
      var target = byId(saved.id);
      if (target && !target.disabled && !target.hidden) {
        focusNoScroll(target);
      }
      return;
    }
    if (saved.kind === "radio") {
      var list = byId("device-list");
      if (!list || !list.children) return;
      for (var i = 0; i < list.children.length; i++) {
        var label = list.children[i];
        var radio = label && label.children ? label.children[0] : null;
        if (radio && !radio.disabled && radio._serial === saved.serial && (radio._selectionToken || "") === saved.selectionToken) {
          focusNoScroll(radio);
          return;
        }
      }
    }
  }

  function runRefresh(isAuto) {
    if (authLost || busyAction !== "" || !currentState || currentState.phase !== "pending") return;
    var savedFocus = isAuto ? capturePendingFocus() : null;
    busyAction = "refresh";
    if (!isAuto) {
      pickerStatusState = { kind: "checking", count: 0, msg: "" };
      renderPickerStatus();
    }
    syncInteractionLocks();
    apiPost("/api/refresh", {}).then(function (st) {
      if (busyAction === "refresh") busyAction = "";
      var applied = renderState(st, true);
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
    }).catch(function (err) {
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

  function renderState(st, allowTerminalRecovery) {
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
    var c = copy();
    var prevPhase = currentState ? currentState.phase : "";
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

    // Clear stale busyAction only when the server has moved past that action's phase.
    if (st.phase === "ended") {
      busyAction = "";
      abortPoll();
    } else if (st.phase !== "pending" && (busyAction === "grant" || busyAction === "deny" || busyAction === "cancel" || busyAction === "refresh")) {
      busyAction = "";
    } else if (st.phase !== "connecting" && busyAction === "cancel-connecting") {
      busyAction = "";
    }

    var callerBanner = byId("caller-banner");
    var hasCaller = st.phase !== "connecting" && st.phase !== "ended" && Boolean(st.caller_label || st.caller_fingerprint);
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
      setText("meta-caller", formatCallerLabel(st.caller_label));
      setText("meta-fp", st.caller_fingerprint || "");
      setText("meta-broker", st.broker || "");
      setText("meta-rights", formatRightsFull(c, st.requested_rights, st, selectedDeviceOf(st)));
      var deadlineUnix = (st.now_unix || Math.floor(Date.now() / 1000)) + (st.effective_ttl_sec || 0);
      var clamped = Boolean(st.requested_ttl_sec && st.effective_ttl_sec && st.effective_ttl_sec < st.requested_ttl_sec);
      setText("meta-deadline", c.durUntil(formatDuration(st.effective_ttl_sec || 0), formatLocalHHMM(deadlineUnix), clamped));

      var advBlock = byId("advisory-block");
      if (st.advisory_command) {
        setText("meta-advisory", st.advisory_command);
        if (advBlock) advBlock.hidden = false;
      } else {
        setText("meta-advisory", "");
        if (advBlock) advBlock.hidden = true;
      }

      if (!keepAwakeTouched) {
        var ka = byId("keep-awake");
        if (ka) ka.checked = Boolean(st.keep_awake_default);
      }
      var selectionCleared = renderDevices(st);
      renderPendingErrors();

      if (!focusedInitial) {
        focusedInitial = true;
        var cancelBtn = byId("btn-cancel");
        if (cancelBtn && typeof cancelBtn.focus === "function") {
          try {
            cancelBtn.focus({ preventScroll: true });
          } catch (e) {
            cancelBtn.focus();
          }
        }
      }
      if (pendingRefreshTimer === null) {
        pendingRefreshTimer = setInterval(function () {
          runRefresh(true);
        }, 2500);
      }
      return { accepted: true, selectionCleared: selectionCleared };
    }

    if (st.phase === "granting") {
      stopTimers();
      showOnly("view-granting");
      var gMeta = byId("granting-meta");
      var gDev = selectedDevice(st);
      var gDevText = "";
      if (st.active && st.active.serial) {
        gDevText = st.active.model ? (st.active.model + " (" + st.active.serial + ")") : st.active.serial;
      } else if (gDev) {
        gDevText = gDev.display_name + " (" + gDev.serial + ")";
      }
      var gRights = formatRightsShort(c, st.requested_rights, st, gDev);
      if (gMeta) {
        var hasSummary = Boolean(gDevText || st.caller_fingerprint);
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
      var act = st.active || {};
      setText("active-device", (act.model ? (act.model + " (" + act.serial + ")") : act.serial) || "");
      setText("active-fp", st.caller_fingerprint || "");
      var effRights = act.rights || st.requested_rights || "";
      setText("active-rights", formatRightsShort(c, effRights, st, act));
      setText("active-lease", c.leaseFence(act.lease_id, act.fence));
      var activePathText = formatPathSummary(act.path || "relay", act.fallback_reason, act.owner_attribution) || (act.path || "relay");
      setText("active-path", activePathText);
      setMetaRow("dt-active-link", "active-link-wrap", "active-link", formatLinkSummary(c, act.link));
      var wdaText = "";
      if (act.wda_status === "ready") {
        wdaText = c.wdaStatusReady;
      } else if (act.wda_status) {
        wdaText = c.wdaStatusFailed(act.wda_status);
      }
      setMetaRow("dt-active-wda", "active-wda-wrap", "active-wda", wdaText);

      var kaText = c.kaOff;
      if (st.keep_awake_active) {
        kaText = c.kaActive(formatLocalHHMM(act.expires_unix));
      } else if (st.keep_awake_status === "starting") {
        kaText = c.kaStarting;
      } else if (st.keep_awake_status === "ended") {
        kaText = c.kaEnded;
      } else if (st.keep_awake_status === "unavailable") {
        kaText = c.kaUnavailable;
      }
      setText("active-keep-awake", kaText);
      updateCountdown(st);
      renderActiveErrors();
      syncInteractionLocks();
      if (countdownTimer === null) {
        countdownTimer = setInterval(function () {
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
    var devText = "";
    if (st.active && st.active.serial) {
      devText = st.active.model ? (st.active.model + " (" + st.active.serial + ")") : st.active.serial;
    }
    var endedEntry = c.ended[st.terminal_cause] || c.ended.fallback;
    setText("ended-heading", endedEntry.heading);
    setText("ended-summary", endedEntry.summary(devText, st.terminal_detail));

    var detailEl = byId("ended-detail");
    if (detailEl) {
      var showDetail = Boolean(st.terminal_detail && ERROR_CAUSES[st.terminal_cause] && st.terminal_detail !== endedEntry.summary(devText, st.terminal_detail));
      detailEl.textContent = showDetail ? st.terminal_detail : "";
      detailEl.hidden = !showDetail;
    }

    var metaEl = byId("ended-meta");
    var rep = st.close_report || null;
    var ownerAttr = st.owner_attribution || (rep && rep.attribution) || null;
    var callerAttr = st.caller_attribution || (rep && rep.peer_attribution) || null;
    var endedPathText = formatPathSummary((rep && rep.path) || (st.active && st.active.path) || "", rep && rep.fallback_reason, ownerAttr);
    var endedTimingText = formatTimingSummary(rep, ownerAttr);
    var endedOwnerAttrText = formatAttributionSummary(ownerAttr);
    var endedCallerAttrText = formatAttributionSummary(callerAttr);
    if (devText || st.terminal_cause || endedPathText || endedTimingText || endedOwnerAttrText || endedCallerAttrText) {
      setText("ended-device", devText || c.noneDevice);
      setText("ended-cause", st.terminal_cause || "ended");
      setMetaRow("dt-ended-path", "ended-path-wrap", "ended-path", endedPathText);
      setMetaRow("dt-ended-timing", "ended-timing-wrap", "ended-timing", endedTimingText);
      setMetaRow("dt-ended-owner-attr", "ended-owner-attr-wrap", "ended-owner-attr", endedOwnerAttrText);
      setMetaRow("dt-ended-caller-attr", "ended-caller-attr-wrap", "ended-caller-attr", endedCallerAttrText);
      setText("ended-at", formatLocalDateTime(st.ended_at || ""));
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
    var ctrl = new AbortController();
    pollAbort = ctrl;

    var retryDelayMs = 500;
    function tick() {
      if (ctrl.signal.aborted || authLost || (currentState && currentState.phase === "ended")) return;
      var ver = currentState ? currentState.version : 0;
      apiGetState(ver, ctrl.signal).then(function (st) {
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
      }).catch(function (err) {
        if (ctrl.signal.aborted || authLost || (currentState && currentState.phase === "ended")) return;
        if (err && (err.status === 401 || err.status === 403)) {
          enterAuthError();
          return;
        }
        // Keep the last confirmed view and Stop control visible on transient
        // poll failures; only a server terminal snapshot confirms the lend ended (S3).
        if (currentState && (currentState.phase === "active" || currentState.phase === "granting")) {
          activeErrorState = { kind: "poll_retry", msg: "" };
          renderActiveErrors();
        }
        var wait = retryDelayMs;
        retryDelayMs = Math.min(retryDelayMs * 2, 5000);
        setTimeout(tick, wait);
      });
    }
    tick();
  }

  function wireActions() {
    var btnZh = byId("btn-lang-zh");
    if (btnZh) {
      btnZh.addEventListener("click", function () {
        setLanguage("zh");
      });
    }
    var btnEn = byId("btn-lang-en");
    if (btnEn) {
      btnEn.addEventListener("click", function () {
        setLanguage("en");
      });
    }

    var kaBox = byId("keep-awake");
    if (kaBox) {
      kaBox.addEventListener("change", function () {
        if (busyAction !== "") return;
        keepAwakeTouched = true;
      });
    }

    var btnCancelConn = byId("btn-cancel-connecting");
    if (btnCancelConn) {
      btnCancelConn.addEventListener("click", function () {
        if (authLost || busyAction !== "" || !currentState || currentState.phase !== "connecting") return;
        busyAction = "cancel-connecting";
        connectingErrorMsg = "";
        renderPendingErrors();
        syncInteractionLocks();
        apiPost("/api/cancel", {}).then(function (st) {
          if (busyAction === "cancel-connecting") busyAction = "";
          renderState(st, true);
        }).catch(function (err) {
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
            apiGetState(0).then(function (st) {
              if (!authLost && busyAction === "") renderState(st);
            }).catch(function () {});
          }
        });
      });
    }

    var btnRefresh = byId("btn-refresh");
    if (btnRefresh) {
      btnRefresh.addEventListener("click", function () {
        runRefresh(false);
      });
    }

    var btnCancel = byId("btn-cancel");
    if (btnCancel) {
      btnCancel.addEventListener("click", function () {
        if (authLost || busyAction !== "" || !currentState || currentState.phase !== "pending") return;
        busyAction = "cancel";
        actionErrorMsg = "";
        renderPendingErrors();
        syncInteractionLocks();
        apiPost("/api/cancel", {}).then(function (st) {
          if (busyAction === "cancel") busyAction = "";
          renderState(st, true);
        }).catch(function (err) {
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

    var btnDeny = byId("btn-deny");
    if (btnDeny) {
      btnDeny.addEventListener("click", function () {
        if (authLost || busyAction !== "" || !currentState || currentState.phase !== "pending") return;
        busyAction = "deny";
        actionErrorMsg = "";
        renderPendingErrors();
        syncInteractionLocks();
        apiPost("/api/deny", {}).then(function (st) {
          if (busyAction === "deny") busyAction = "";
          renderState(st, true);
        }).catch(function (err) {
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

    var btnGrant = byId("btn-grant");
    if (btnGrant) {
      btnGrant.addEventListener("click", function () {
        if (authLost || busyAction !== "" || !currentState || currentState.phase !== "pending") return;
        var dev = selectedDevice(currentState);
        if (!dev) return;
        busyAction = "grant";
        actionErrorMsg = "";
        renderPendingErrors();
        syncInteractionLocks();
        apiPost("/api/grant", {
          serial: dev.serial,
          selection_token: dev.selection_token,
          rights: currentState.requested_rights,
          ttl_sec: currentState.effective_ttl_sec,
          keep_awake: Boolean(byId("keep-awake") && byId("keep-awake").checked)
        }).then(function (st) {
          if (busyAction === "grant") busyAction = "";
          renderState(st, true);
        }).catch(function (err) {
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
            apiGetState(0).then(function (st) {
              if (!authLost && busyAction === "") renderState(st);
            }).catch(function () {});
          }
        });
      });
    }

    function doStop() {
      if (authLost || busyAction !== "" || !currentState || (currentState.phase !== "active" && currentState.phase !== "granting")) return;
      busyAction = "stop";
      activeErrorState = { kind: "none", msg: "" };
      renderActiveErrors();
      syncInteractionLocks();
      apiPost("/api/stop", {}).then(function (st) {
        if (busyAction === "stop") busyAction = "";
        renderState(st, true);
      }).catch(function (err) {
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
        if (busyAction === "stop") busyAction = "";
        if (err && err.state) {
          if (err.state.phase !== "ended") {
            activeErrorState = { kind: "raw", msg: err.message };
            renderActiveErrors();
          }
          renderState(err.state, true);
        } else {
          activeErrorState = { kind: "raw", msg: err.message };
          renderActiveErrors();
          syncInteractionLocks();
        }
      });
    }

    var btnStop = byId("btn-stop");
    if (btnStop) btnStop.addEventListener("click", doStop);
    var btnStopGranting = byId("btn-stop-granting");
    if (btnStopGranting) btnStopGranting.addEventListener("click", doStop);
  }

  function boot() {
    applyStaticTranslations();
    wireActions();
    syncInteractionLocks();
    var bootTok = extractBootToken();
    var sessionPromise;
    if (bootTok) {
      sessionPromise = apiPost("/api/session", { boot: bootTok }).then(function (res) {
        if (!res || !res.token) {
          throw new Error("missing session token");
        }
        writeStoredSession(res.token);
        return res.token;
      });
    } else {
      var stored = readStoredSession();
      if (!stored) {
        enterAuthError();
        return;
      }
      sessionPromise = Promise.resolve(stored);
    }
    sessionPromise.then(function (tok) {
      sessionToken = tok;
      return apiGetState(0);
    }).then(function (st) {
      renderState(st);
      if (currentState && currentState.phase !== "ended") {
        startStatePollLoop();
      }
    }).catch(function () {
      enterAuthError();
    });
  }

  if (document.readyState === "loading") {
    document.addEventListener("DOMContentLoaded", boot);
  } else {
    boot();
  }
})();
