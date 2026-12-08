"use strict";

(function () {
  var sessionToken = "";
  var currentState = null;
  var selectedSerial = "";
  var selectedToken = "";
  var everSawReady = false;
  var keepAwakeTouched = false;
  var lastDevicesKey = "";
  var pendingRefreshTimer = null;
  var countdownTimer = null;
  var pollAbort = null;
  var focusedInitial = false;

  function byId(id) {
    return document.getElementById(id);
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
    var ids = ["view-loading", "view-auth-error", "view-pending", "view-granting", "view-active", "view-ended"];
    for (var i = 0; i < ids.length; i++) {
      byId(ids[i]).hidden = ids[i] !== viewId;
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

  function updateConsentAndGrantButton(st) {
    var dev = selectedDevice(st);
    var model = dev ? dev.display_name : "";
    var deadlineUnix = (st.now_unix || Math.floor(Date.now() / 1000)) + (st.effective_ttl_sec || 0);
    var hhmm = formatLocalHHMM(deadlineUnix);

    var consentText = byId("consent-text");
    var grantBtn = byId("btn-grant");
    if (st.requested_rights === "debug") {
      consentText.textContent = "Anyone using the caller's computer account can install, run, and read app data on this phone until " + hhmm + ". Apps installed or changes made remain after the lend ends.";
      grantBtn.textContent = model ? ("Grant full ADB debugging on " + model) : "Grant full ADB debugging (select a ready phone)";
    } else {
      consentText.textContent = "Anyone using the caller's computer account can read device state and fixed model/SDK properties on this phone until " + hhmm + " (read-only).";
      grantBtn.textContent = model ? ("Grant read-only device info on " + model) : "Grant read-only device info (select a ready phone)";
    }
    grantBtn.disabled = !dev;
    byId("keep-awake-desc").textContent = "Holds caffeinate -i until " + hhmm + " (display and lid sleep are not held; never re-armed).";
  }

  function renderDevices(st) {
    var devices = st.devices || [];
    var discErrEl = byId("discovery-error");
    if (st.discovery_error) {
      discErrEl.textContent = "ADB discovery error: " + st.discovery_error;
      discErrEl.hidden = false;
    } else {
      discErrEl.textContent = "";
      discErrEl.hidden = true;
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
        byId("picker-status").textContent = "Selected phone changed; please review the updated phone and select again.";
      } else if (readyDevices.length === 1 && !everSawReady) {
        selectedSerial = readyDevices[0].serial;
        selectedToken = readyDevices[0].selection_token || "";
      }
    }
    if (readyDevices.length > 0) {
      everSawReady = true;
    }

    var key = JSON.stringify({ d: devices, e: st.discovery_error || "", s: selectedSerial, t: selectedToken });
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
      emptyEl.hidden = Boolean(st.discovery_error);
      updateConsentAndGrantButton(st);
      return selectionCleared;
    }
    emptyEl.hidden = true;

    for (var k = 0; k < devices.length; k++) {
      var d = devices[k];
      var label = document.createElement("label");
      label.className = "device-option" + (d.ready ? "" : " is-disabled");

      var radio = document.createElement("input");
      radio.type = "radio";
      radio.name = "serial";
      radio.value = d.serial;
      radio.disabled = !d.ready;
      radio.checked = d.ready && d.serial === selectedSerial && d.selection_token === selectedToken;
      radio.addEventListener("change", (function (serial, tok) {
        return function () {
          selectedSerial = serial;
          selectedToken = tok || "";
          byId("picker-status").textContent = "";
          if (currentState) updateConsentAndGrantButton(currentState);
        };
      })(d.serial, d.selection_token));

      var info = document.createElement("span");
      var title = document.createElement("span");
      title.className = "device-name";
      title.textContent = d.display_name + " (" + d.serial + ")";

      var detail = document.createElement("span");
      detail.className = "device-detail";
      if (d.busy) {
        detail.textContent = "busy — " + (d.busy_reason || "currently leased");
      } else if (d.state === "device") {
        detail.className += " device-ready";
        detail.textContent = "ready";
      } else if (d.state === "unauthorized") {
        detail.className += " device-warn";
        detail.textContent = "unauthorized — accept the USB debugging prompt on the phone, then click Check Again";
      } else if (d.state === "offline") {
        detail.className += " device-warn";
        detail.textContent = "offline — check USB cable or reconnect the phone";
      } else {
        detail.textContent = d.state || "unavailable";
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
    byId("active-countdown").textContent = formatDuration(rem);
    byId("active-until").textContent = "Until " + formatLocalHHMMSS(st.active.expires_unix) + " local (non-renewable)";
  }

  function renderState(st) {
    currentState = st;
    byId("caller-badge").textContent = st.caller_label || "[UNVERIFIED REMOTE CALLER]";

    if (st.phase === "pending") {
      showOnly("view-pending");
      byId("meta-caller").textContent = st.caller_label || "[UNVERIFIED REMOTE CALLER]";
      byId("meta-fp").textContent = st.caller_fingerprint || "";
      byId("meta-broker").textContent = st.broker || "";
      byId("meta-rights").textContent = st.requested_rights === "debug"
        ? "debug (full ADB shell/install/logcat; no forward, reverse, or DevTools)"
        : "info (read-only device state and fixed model/SDK properties)";
      var deadlineUnix = (st.now_unix || Math.floor(Date.now() / 1000)) + (st.effective_ttl_sec || 0);
      var durText = formatDuration(st.effective_ttl_sec || 0) + " — until " + formatLocalHHMM(deadlineUnix) + " local (non-renewable)";
      if (st.requested_ttl_sec && st.effective_ttl_sec && st.effective_ttl_sec < st.requested_ttl_sec) {
        durText += " (clamped to owner max)";
      }
      byId("meta-deadline").textContent = durText;

      var advBlock = byId("advisory-block");
      if (st.advisory_command) {
        byId("meta-advisory").textContent = st.advisory_command;
        advBlock.hidden = false;
      } else {
        byId("meta-advisory").textContent = "";
        advBlock.hidden = true;
      }

      if (!keepAwakeTouched) {
        byId("keep-awake").checked = Boolean(st.keep_awake_default);
      }
      var selectionCleared = renderDevices(st);

      if (!focusedInitial) {
        focusedInitial = true;
        byId("btn-cancel").focus();
      }
      if (pendingRefreshTimer === null) {
        pendingRefreshTimer = setInterval(function () {
          if (!currentState || currentState.phase !== "pending") return;
          apiPost("/api/refresh", {}).then(function (next) {
            renderState(next);
          }).catch(function () {});
        }, 2500);
      }
      return selectionCleared;
    }

    if (st.phase === "granting") {
      stopTimers();
      showOnly("view-granting");
      return;
    }

    if (st.phase === "active") {
      if (pendingRefreshTimer !== null) {
        clearInterval(pendingRefreshTimer);
        pendingRefreshTimer = null;
      }
      showOnly("view-active");
      var act = st.active || {};
      byId("active-device").textContent = (act.model ? (act.model + " (" + act.serial + ")") : act.serial) || "";
      byId("active-fp").textContent = st.caller_fingerprint || "";
      byId("active-rights").textContent = act.rights || st.requested_rights || "";
      byId("active-lease").textContent = (act.lease_id || "") + " (fence " + String(act.fence || 0) + ")";
      var kaText = "Off";
      if (st.keep_awake_active) {
        kaText = "Active (caffeinate -i until " + formatLocalHHMM(act.expires_unix) + ")";
      } else if (st.keep_awake_status === "starting") {
        kaText = "Starting (requesting caffeinate -i…)";
      } else if (st.keep_awake_status === "ended") {
        kaText = "Ended (keep-awake assertion stopped; not re-armed)";
      } else if (st.keep_awake_status === "unavailable") {
        kaText = "Unavailable (caffeinate could not start; not re-armed)";
      }
      byId("active-keep-awake").textContent = kaText;
      updateCountdown(st);
      if (countdownTimer === null) {
        countdownTimer = setInterval(function () {
          if (currentState && currentState.phase === "active") {
            updateCountdown(currentState);
          }
        }, 1000);
      }
      return;
    }

    // Ended phase
    stopTimers();
    showOnly("view-ended");
    var heading = byId("ended-heading");
    var summary = byId("ended-summary");
    var devText = "";
    if (st.active && st.active.serial) {
      devText = st.active.model ? (st.active.model + " (" + st.active.serial + ")") : st.active.serial;
    }
    switch (st.terminal_cause) {
      case "caller_released":
        heading.textContent = "Caller released";
        summary.textContent = devText
          ? ("The caller finished and released " + devText + ".")
          : "The caller finished and released the phone.";
        break;
      case "owner_revoked":
        heading.textContent = "Stopped by owner";
        summary.textContent = devText
          ? ("You stopped lending " + devText + ". Device access has been revoked.")
          : "You stopped lending. Device access has been revoked.";
        break;
      case "expired":
        heading.textContent = "Lend expired";
        summary.textContent = devText
          ? ("The deadline passed and lending " + devText + " ended automatically.")
          : "The lend deadline passed.";
        break;
      case "disconnected":
        heading.textContent = "Disconnected";
        summary.textContent = "The relay connection closed and the lend ended.";
        break;
      case "denied":
        heading.textContent = "Request denied";
        summary.textContent = "You denied the request. The caller was notified.";
        break;
      case "cancelled":
        heading.textContent = "Cancelled";
        summary.textContent = "No phone was lent. The link was not consumed and can still be used until its offer expires.";
        break;
      case "offer_expired":
        heading.textContent = "Invitation expired";
        summary.textContent = "The invitation expired before a phone was granted.";
        break;
      default:
        heading.textContent = "Lend ended";
        summary.textContent = st.terminal_detail || "The lend session ended.";
        break;
    }
    if (devText || st.terminal_cause) {
      byId("ended-device").textContent = devText || "(none)";
      byId("ended-cause").textContent = st.terminal_cause || "ended";
      byId("ended-at").textContent = st.ended_at || "";
      byId("ended-meta").hidden = false;
    }
  }

  function startStatePollLoop() {
    if (!sessionToken) return;
    if (pollAbort) {
      pollAbort.abort();
    }
    var ctrl = new AbortController();
    pollAbort = ctrl;

    var retryDelayMs = 500;
    function tick() {
      if (ctrl.signal.aborted) return;
      var ver = currentState ? currentState.version : 0;
      apiGetState(ver, ctrl.signal).then(function (st) {
        retryDelayMs = 500;
        byId("active-error").hidden = true;
        renderState(st);
        if (st.phase !== "ended" && !ctrl.signal.aborted) {
          setTimeout(tick, 50);
        }
      }).catch(function (err) {
        if (ctrl.signal.aborted) return;
        if (err && (err.status === 401 || err.status === 403)) {
          stopTimers();
          showOnly("view-auth-error");
          return;
        }
        // Keep the last confirmed view and Stop control visible on transient
        // poll failures; only a server terminal snapshot confirms the lend ended (S3).
        if (currentState && currentState.phase === "ended") return;
        if (currentState && currentState.phase === "active") {
          var errEl = byId("active-error");
          errEl.textContent = "Connection to local lend worker interrupted — retrying… Stop remains available if the worker is still running (check `device-slot lend status` if this persists).";
          errEl.hidden = false;
        }
        var wait = retryDelayMs;
        retryDelayMs = Math.min(retryDelayMs * 2, 5000);
        setTimeout(tick, wait);
      });
    }
    tick();
  }

  function wireActions() {
    byId("keep-awake").addEventListener("change", function () {
      keepAwakeTouched = true;
    });

    byId("btn-refresh").addEventListener("click", function () {
      var statusEl = byId("picker-status");
      statusEl.textContent = "Checking attached phones…";
      apiPost("/api/refresh", {}).then(function (st) {
        var cleared = renderState(st);
        if (!cleared) {
          var count = (st.devices || []).length;
          statusEl.textContent = "Checked phones: " + count + " physical Android phone(s) found.";
        }
      }).catch(function (err) {
        statusEl.textContent = "Refresh failed: " + err.message;
      });
    });

    byId("btn-cancel").addEventListener("click", function () {
      byId("action-error").hidden = true;
      apiPost("/api/cancel", {}).then(renderState).catch(function (err) {
        byId("action-error").textContent = err.message;
        byId("action-error").hidden = false;
      });
    });

    byId("btn-deny").addEventListener("click", function () {
      byId("action-error").hidden = true;
      apiPost("/api/deny", {}).then(renderState).catch(function (err) {
        byId("action-error").textContent = err.message;
        byId("action-error").hidden = false;
      });
    });

    byId("btn-grant").addEventListener("click", function () {
      if (!currentState) return;
      var dev = selectedDevice(currentState);
      if (!dev) return;
      byId("action-error").hidden = true;
      byId("btn-grant").disabled = true;
      apiPost("/api/grant", {
        serial: dev.serial,
        selection_token: dev.selection_token,
        rights: currentState.requested_rights,
        ttl_sec: currentState.effective_ttl_sec,
        keep_awake: byId("keep-awake").checked
      }).then(renderState).catch(function (err) {
        byId("action-error").textContent = err.message;
        byId("action-error").hidden = false;
        if (err && err.state) {
          renderState(err.state);
        } else {
          apiGetState(0).then(renderState).catch(function () {});
        }
        byId("btn-grant").disabled = !selectedDevice(currentState);
      });
    });

    function doStop() {
      byId("active-error").hidden = true;
      byId("btn-stop").disabled = true;
      byId("btn-stop-granting").disabled = true;
      apiPost("/api/stop", {}).then(renderState).catch(function (err) {
        byId("active-error").textContent = err.message;
        byId("active-error").hidden = false;
        byId("btn-stop").disabled = false;
        byId("btn-stop-granting").disabled = false;
      });
    }

    byId("btn-stop").addEventListener("click", doStop);
    byId("btn-stop-granting").addEventListener("click", doStop);
  }

  function boot() {
    wireActions();
    var bootTok = extractBootToken();
    if (!bootTok) {
      showOnly("view-auth-error");
      return;
    }
    apiPost("/api/session", { boot: bootTok }).then(function (res) {
      if (!res || !res.token) {
        throw new Error("missing session token");
      }
      sessionToken = res.token;
      return apiGetState(0);
    }).then(function (st) {
      renderState(st);
      if (st.phase !== "ended") {
        startStatePollLoop();
      }
    }).catch(function () {
      showOnly("view-auth-error");
    });
  }

  if (document.readyState === "loading") {
    document.addEventListener("DOMContentLoaded", boot);
  } else {
    boot();
  }
})();
