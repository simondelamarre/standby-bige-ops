// Asks for the wake, polls the public status and reloads the page once the app is back.
//
// A page template (page.template) designs everything else. It may mark its own
// elements with data-standby="progress" (a <progress> or any element, whose
// width follows), "status", "eta" and "wake"; it may also listen to the
// "standby:update" and "standby:progress" events on document, or style
// html[data-standby-phase] and var(--standby-progress), from 0 to 1.
(function () {
  "use strict";
  var root = document.getElementById("standby");
  var cfgEl = document.getElementById("standby-config");
  var d = null;
  if (cfgEl) {
    try {
      d = JSON.parse(cfgEl.textContent);
    } catch (e) {
      d = null;
    }
  }
  if (!d && root) d = root.dataset;
  if (!d) return;
  function el(role, id) {
    return document.querySelector('[data-standby="' + role + '"]') || document.getElementById(id);
  }
  var bar = el("progress", "bar");
  var statusEl = el("status", "status");
  var etaEl = el("eta", "eta");
  var btn = el("wake", "wake-btn");
  var html = document.documentElement;
  var lastProgress = -1;
  var lastEta = null;

  function setText(node, text) {
    if (node) node.textContent = text;
  }

  // One value from 0 to 100 for every way a template shows progress.
  function setProgress(value) {
    if (bar) {
      if (bar.tagName === "PROGRESS") bar.value = value;
      else bar.style.width = value + "%";
    }
    html.style.setProperty("--standby-progress", String(value / 100));
    var rounded = Math.round(value * 10) / 10;
    var eta = etaEl ? etaEl.textContent : "";
    if (rounded === lastProgress && eta === lastEta) return;
    lastProgress = rounded;
    lastEta = eta;
    emit("standby:progress", { progress: rounded, eta: eta });
  }

  function emit(name, detail) {
    try {
      document.dispatchEvent(new CustomEvent(name, { detail: detail }));
    } catch (e) {
      /* very old browser: the built-in elements still update */
    }
  }

  function publish(st, text) {
    html.setAttribute("data-standby-phase", st.phase);
    emit("standby:update", {
      phase: st.phase, step: st.step, steps: st.steps, canWake: st.can_wake,
      etaSeconds: st.eta_seconds || 0, label: text, sleepInSeconds: st.sleep_in_seconds,
    });
  }
  var loadedAt = Date.now();
  var DEFAULT_STEP_S = 40;
  var MIN_STEP_S = 20;
  var SOON_S = 5; // the status never estimates less: below it, stop counting
  var current = null; // the step being waited for
  var shown = 0;
  var etaEnd = 0;
  var HANDOVER_MS = 15000; // the load balancer needs two health checks, 5 s apart
  var APP_ANSWERS = 5; // in a row, one per second: the guardian has left the rotation
  var awakeAt = 0;
  var appAnswers = 0;

  function duration(s) {
    if (s < 60) return s + " s";
    var rest = s % 60;
    return Math.floor(s / 60) + " min" + (rest ? " " + rest + " s" : "");
  }

  function label(st) {
    if (st.phase === "updating") return d.tUpdating || d.tStarting;
    if (st.phase === "failed") return d.tError;
    if (st.phase === "sleeping") return d.tSleep;
    if (st.phase === "asleep" && st.can_wake) return d.tAsleep;
    if (!st.can_wake && st.phase !== "waking") return d.tCap;
    if (st.phase === "waking" && st.steps > 0) {
      if (Date.now() - loadedAt > 10 * 60 * 1000) return d.tSlow;
      return st.step >= st.steps - 1 ? d.tApp : d.tMachines;
    }
    return d.tStarting;
  }

  // A new step gets its share of the time still expected.
  function follow(st) {
    var now = Date.now();
    if (!current || current.step !== st.step || current.steps !== st.steps) {
      var share = st.eta_seconds / Math.max(st.steps - st.step, 1);
      current = { step: st.step, steps: st.steps, since: now, seconds: st.eta_seconds ? Math.max(share, MIN_STEP_S) : DEFAULT_STEP_S };
    }
    if (st.eta_seconds) {
      var end = now + st.eta_seconds * 1000;
      etaEnd = etaEnd ? Math.min(etaEnd, end) : end;
    }
  }

  function stopFollowing() {
    current = null;
    shown = 0;
    etaEnd = 0;
    setText(etaEl, "");
    setProgress(0);
  }

  // The bar fills the finished steps and creeps inside the current one: it keeps
  // moving through a long step and never announces a step that has not ended.
  function paint() {
    if (!current) return;
    var now = Date.now();
    var used = (now - current.since) / 1000 / current.seconds;
    var inside = used <= 1 ? 0.85 * used : 0.85 + 0.13 * (1 - 1 / used);
    var target = (100 * Math.min(current.step + inside, current.steps)) / current.steps;
    shown += Math.max(target - shown, 0) * 0.2;
    if (d.showEta === "true" && etaEnd) {
      var left = Math.ceil((etaEnd - now) / 1000);
      setText(etaEl, left > SOON_S ? d.tEta.replace("{s}", duration(left)) : d.tSoon);
    }
    setProgress(shown);
  }

  // Only a page someone is looking at asks for a wake.
  function present() {
    return d.visit === "true" && document.visibilityState === "visible";
  }

  function wake() {
    return fetch("/_standby/visit", {
      method: "POST",
      headers: { "Content-Type": "application/x-www-form-urlencoded" },
      body: "token=" + encodeURIComponent(d.token),
      cache: "no-store",
      credentials: "omit",
    })
      .then(function (r) {
        // The token expires, and does not outlive a restart of the guardian.
        if (r.status === 403) window.location.reload();
      })
      .catch(function () {}); // the next poll asks again
  }

  // The load balancer runs the app and the guardian side by side for a few
  // seconds. A reload in that window would fetch part of the app's files from
  // the guardian and end on the app's error page.
  function appAnswered() {
    awakeAt = awakeAt || Date.now();
    appAnswers += 1;
    if (appAnswers >= APP_ANSWERS && Date.now() - awakeAt >= HANDOVER_MS) {
      window.location.reload();
      return;
    }
    setText(statusEl, d.tReady);
    html.setAttribute("data-standby-phase", "ready");
    setTimeout(poll, 1000);
  }

  function poll() {
    fetch("/_standby/status", { cache: "no-store", credentials: "omit" })
      .then(function (r) {
        var type = r.headers.get("Content-Type") || "";
        // No backend is ready yet: reloading would replace this page by the bare error.
        if (r.status >= 500) throw new Error("no backend");
        // Anything but our JSON means the load balancer already sends us to the app.
        if (!r.ok || type.indexOf("application/json") !== 0) throw new Error("app");
        return r.json();
      })
      .then(function (st) {
        if (!st.phase) throw new Error("app");
        appAnswers = 0;
        if (st.phase === "awake") {
          current = null;
          setText(etaEl, "");
          setProgress(100);
          setText(statusEl, d.tReady);
          publish(st, d.tReady);
          // Still our status: the load balancer has not moved visitors to the app yet.
          // Reload in the end anyway, this connection may be the only one left on us.
          awakeAt = awakeAt || Date.now();
          if (Date.now() - awakeAt >= 2 * HANDOVER_MS) {
            window.location.reload();
            return;
          }
          setTimeout(poll, 1000);
          return;
        }
        // A sleep just finished, or the tab came back: someone is here, wake the stack.
        if (st.phase === "asleep" && st.can_wake && present()) {
          wake().then(function () {
            setTimeout(poll, 1000);
          });
          return;
        }
        if (btn) btn.disabled = !st.can_wake || (st.phase !== "asleep" && st.phase !== "failed");
        if (st.phase === "waking" && st.steps > 0) follow(st);
        else stopFollowing();
        var text = label(st);
        setText(statusEl, text);
        publish(st, text);
        setTimeout(poll, 3000);
      })
      .catch(function (err) {
        if (err && err.message === "app") {
          appAnswered();
          return;
        }
        setTimeout(poll, 2000);
      });
  }

  setInterval(paint, 200);
  if (present()) wake().then(poll);
  else poll();
})();
