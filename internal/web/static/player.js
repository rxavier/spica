/* One player for the whole site: the station panel is redrawn on every change, the
   audio element is not. A live stream cannot be paused or seeked, so the control is
   listen / stop; the arc under the card is the level, fed by the stream itself. */
(() => {
  const stream = document.getElementById("stream");

  // htmx 4 swaps 4xx/5xx bodies into the target by default. The console answers a
  // refusal with a redirect or a flash, not a fragment, so keep the 2.x behavior.
  if (window.htmx) htmx.config.noSwap = [204, 304, "4xx", "5xx"];

  let ctx = null, analyser = null, wave = null, raf = 0, wanted = false;
  let current = null;              // the station currently loaded
  let playing = false;             // on air and wanted — kept here, not in the DOM
  let attempt = 0;                 // a newer listen() cancels an older one
  let level = 0;                   // smoothed 0..1 for the level meter
  let wantCodec = "";              // the listener's chosen stream, kept across stations
  let swapping = false;            // join() is replacing the source; ignore its events
  let reconnecting = false;
  let reconnectTimer = 0;
  let failures = 0;
  let resumeAt = 0;

  function playerbar() {
    return document.querySelector("[data-player]");
  }

  // htmx morphing reuses the bar element but drops its data attributes, so the
  // "already wired" marker lives off the DOM; otherwise every swap adds another
  // click listener and one stop click stops and then restarts the stream.
  const wiredBars = new WeakSet();

  function setPill(text, cls) {
    const bar = playerbar();
    const pill = bar?.querySelector(".pill");
    const btn = bar?.querySelector(".play");
    if (!pill) return;
    pill.textContent = text;
    pill.classList.toggle("tuning", cls === "tuning");
    pill.classList.toggle("live", cls === "live");
    if (btn) {
      btn.classList.toggle("is-playing", cls === "live");
      btn.setAttribute("aria-label", cls === "live" ? "stop" : "listen");
    }
    if (cls !== "live") restArc();
  }

  /* ---- the level: one red bar under the transport ---- */

  function setArc(value) {
    const meter = document.getElementById("meter");
    if (!meter) return;
    meter.style.setProperty("--level", Math.max(0, Math.min(1, value)).toFixed(2));
  }

  function restArc() {
    level = 0;
    document.getElementById("meter")?.style.setProperty("--level", "0");
  }

  function wire() {
    if (ctx) return true;
    const Ctx = window.AudioContext || window.webkitAudioContext;
    if (!Ctx) return false;
    ctx = new Ctx();
    const src = ctx.createMediaElementSource(stream);
    analyser = ctx.createAnalyser();
    analyser.fftSize = 1024;
    analyser.smoothingTimeConstant = 0.55;
    wave = new Uint8Array(analyser.fftSize);
    src.connect(analyser);
    analyser.connect(ctx.destination);
    ctx.onstatechange = ensureContext;
    return true;
  }

  // Chrome can suspend an AudioContext after the tab loses focus or the output
  // device changes; the media element keeps advancing while the graph goes mute.
  // Kick it awake on the next media event, animation frame or user gesture.
  function ensureContext() {
    if (!ctx || ctx.state === "running") return;
    const now = performance.now();
    if (now - resumeAt < 1000) return;
    resumeAt = now;
    ctx.resume().catch(() => {});
  }

  function draw() {
    if (!analyser) { raf = 0; return; }
    ensureContext();
    analyser.getByteTimeDomainData(wave);
    let sum = 0;
    for (let i = 0; i < wave.length; i++) {
      const v = (wave[i] - 128) / 128;
      sum += v * v;
    }
    const rms = Math.sqrt(sum / wave.length);
    const target = Math.min(1, Math.pow(rms * 3.4, 0.7));
    level += (target - level) * 0.3;          // it breathes rather than flickers
    setArc(level);
    raf = requestAnimationFrame(draw);
  }

  function animate() {
    if (!wire()) return;
    ensureContext();
    if (!raf) raf = requestAnimationFrame(draw);
  }

  function stopAnimation() {
    cancelAnimationFrame(raf);
    raf = 0;
    restArc();
  }

  /* ---- presence ---- */

  async function isLive(url) {
    try {
      const res = await fetch(url, { cache: "no-store" });
      const body = await res.json();
      // A station is on air if any of its streams is; a specific stream only if
      // that one is.
      return Boolean("stream_live" in body ? body.stream_live : body.live);
    } catch {
      return false;
    }
  }

  /* ---- which stream ---- */

  function chosenStream() {
    return playerbar()?.querySelector('input[name="fmt"]:checked')?.value || "";
  }

  function streamQuery() {
    const codec = chosenStream();
    return codec ? "?stream=" + encodeURIComponent(codec) : "";
  }

  let beat = null;
  let watch = null;
  let beatCleanup = null;

  function stopBeat() {
    if (beat) clearInterval(beat);
    if (watch) clearInterval(watch);
    beat = null;
    watch = null;
    if (beatCleanup) {
      beatCleanup();
      beatCleanup = null;
    }
  }

  function clearReconnect() {
    if (reconnectTimer) clearTimeout(reconnectTimer);
    reconnectTimer = 0;
  }

  function detachStream() {
    playing = false;
    stopBeat();
    stream.pause();
    stream.removeAttribute("src");
    stream.load();
    stopAnimation();
  }

  // The radio only talks when somebody can hear it, and a socket is not proof of
  // that. A closed tab stops beating, so the picker stops within a minute.
  function startBeat(station) {
    stopBeat();
    let ticks = 0;
    let seen = 0;
    let stalled = 0;
    let primed = false;  // nothing has had a chance to advance yet
    let lastTick = performance.now();
    // "timeupdate" only fires while audio is actually advancing, which is what
    // "somebody can hear this" means. A closed mount does not always raise
    // "error" — it just stops delivering bytes, so a silent stall gets a fresh
    // stream instead of leaving the page pretending to play.
    const onTick = function () { ticks++; lastTick = performance.now(); };
    stream.addEventListener("timeupdate", onTick);
    const ping = function () {
      ensureContext();
      if (primed && ticks === seen) {
        if (++stalled >= 2) {            // two beats with no audio moving
          reconnect("stalled");
          return;
        }
      } else if (ticks !== seen) {
        stalled = 0;
        seen = ticks;
      }
      primed = true;
      fetch("/s/" + station + "/hear", { method: "POST", keepalive: true }).catch(function () {});
    };
    watch = setInterval(function () {
      if (!wanted || !playing) return;
      if (performance.now() - lastTick > 15000) reconnect("stalled");
    }, 5000);
    beatCleanup = function () { stream.removeEventListener("timeupdate", onTick); };
    ping();
    beat = setInterval(ping, 20000);
  }

  // Playback is the audio element's own state, kept in a variable: the play button
  // is part of the panel, and the panel is replaced whenever htmx redraws it, so a
  // class on that button said "not playing" the moment a station was switched.
  function isPlaying() {
    return playing;
  }

  async function join(src) {
    // The same URL twice is not a reload: a first attempt made while the mount was
    // still closed would leave the element stuck on that failure forever.
    swapping = true;
    stream.pause();
    stream.src = src + (src.includes("?") ? "&" : "?") + "t=" + Date.now();
    stream.load();
    try {
      await stream.play();
      return true;
    } catch {
      return false;
    } finally {
      swapping = false;
    }
  }

  function reconnect(reason) {
    if (!wanted || reconnecting || swapping) return;
    reconnecting = true;
    stopBeat();
    clearReconnect();
    setPill("tuning", "tuning");
    stopAnimation();
    const station = current;
    const delay = Math.min(5000, 300 * Math.pow(2, Math.min(failures, 4)));
    reconnectTimer = setTimeout(async function () {
      reconnectTimer = 0;
      if (!wanted || current !== station) {
        reconnecting = false;
        return;
      }
      const codec = chosenStream();
      const src = "/listen/" + station + (codec ? "/" + codec : "");
      const ok = await join(src);
      if (!wanted || current !== station) {
        reconnecting = false;
        return;
      }
      if (ok) {
        failures = 0;
        reconnecting = false;
        setPill("live", "live");
        startBeat(station);
      } else {
        failures++;
        reconnecting = false;
        setPill("tuning", "tuning");
        reconnect("retry");
      }
    }, delay);
  }

  async function listen() {
    const bar = playerbar();
    if (!bar) return;
    const mine = ++attempt;
    wanted = true;
    clearReconnect();
    reconnecting = false;
    failures = 0;
    stopBeat();
    if (playing || stream.getAttribute("src")) detachStream();
    const { start, state: stateUrl, station } = bar.dataset;
    // Through the relay, so the picker can tell a browser from a VLC. A station
    // with more than one stream plays the one picked in the format selector.
    const codec = chosenStream();
    const src = "/listen/" + station + (codec ? "/" + codec : "");
    current = station;

    if (await isLive(stateUrl + streamQuery())) {
      if (mine !== attempt) return;
      if (!(await join(src))) {
        detachStream();
        setPill("off air");
      } else {
        startBeat(station);
      }
      return;
    }

    setPill("tuning", "tuning");
    fetch(start + streamQuery(), { method: "POST" }).catch(() => {});

    const deadline = Date.now() + 10000;
    while (Date.now() < deadline) {
      await new Promise((r) => setTimeout(r, 350));
      if (mine !== attempt) return;
      if (await isLive(stateUrl + streamQuery())) {
        if (mine !== attempt) return;
        if (await join(src)) { startBeat(station); return; }
        break;
      }
    }
    if (mine !== attempt) return;
    detachStream();
    setPill("off air");
  }

  function stop() {
    if (current) {
      fetch("/s/" + current + "/stop", { method: "POST", keepalive: true }).catch(() => {});
    }
    attempt++;
    playing = false;
    wanted = false;
    clearReconnect();
    reconnecting = false;
    failures = 0;
    stopBeat();
    stream.pause();
    stream.removeAttribute("src");
    stream.load();
    setPill("off air");
    stopAnimation();
  }

  /* ---- the ledger speaks in the listener's own clock ---- */

  function localiseTimes() {
    document.querySelectorAll("time[data-t]").forEach((el) => {
      const raw = el.dataset.t;
      if (!raw) return;
      const when = new Date(raw.includes("T") ? raw : raw.replace(" ", "T"));
      if (Number.isNaN(when.getTime())) return;
      const pad = (value) => String(value).padStart(2, "0");
      const clock = pad(when.getHours()) + ":" + pad(when.getMinutes());
      el.textContent =
        el.dataset.tFormat === "time"
          ? clock
          : `${when.getFullYear()}-${pad(when.getMonth() + 1)}-${pad(when.getDate())} ${clock}`;
      el.title = when.toLocaleString();
    });
  }

  /* ---- wiring, re-run whenever the panel is swapped in ---- */

  // Delegated, so a morph that replaces a child node never leaves a dead control
  // behind: the listener survives on the bar itself.
  function wireBar() {
    const bar = playerbar();
    if (!bar || wiredBars.has(bar)) return;
    wiredBars.add(bar);
    bar.addEventListener("click", (event) => {
      if (!event.target.closest(".play")) return;
      if (isPlaying()) stop(); else listen();
    });
    bar.addEventListener("change", (event) => {
      const fmt = event.target.closest('input[name="fmt"]');
      if (!fmt) return;
      // Changing format mid-song reconnects to the other mount; the station keeps
      // playing, the listener just joins a different encoder.
      wantCodec = chosenStream();
      if (isPlaying()) {
        stop();
        listen();
      }
    });
    bar.addEventListener("input", (event) => {
      const vol = event.target.closest(".volume input");
      if (!vol) return;
      const v = Number(vol.value) / 100;
      stream.volume = v;
      stream.muted = v === 0;
      paintVolume(vol);
    });
  }

  function paintVolume(vol) {
    const pct = Number(vol.value);
    vol.style.setProperty(
      "--track",
      `linear-gradient(to right, var(--brass) 0 ${pct}%, var(--ivory-3) ${pct}% 100%)`
    );
  }

  // The station body is morphed, so the browser's own checked/value properties can
  // be reset by the incoming markup. Give the listener their format and volume back
  // after every swap (the htmx 4 skip attribute keeps the whole old node, which is
  // wrong for a station whose codecs differ).
  function restoreSettings() {
    const bar = playerbar();
    if (!bar) return;
    const fmt = [...bar.querySelectorAll('input[name="fmt"]')];
    if (fmt.length) {
      // A station may not publish the codec this listener picked; fall back to the
      // first one so the group always has exactly one checked radio.
      const pick = fmt.some((input) => input.value === wantCodec) ? wantCodec : fmt[0].value;
      fmt.forEach((input) => { input.checked = input.value === pick; });
      wantCodec = pick;
    }
    const vol = bar.querySelector(".volume input");
    if (vol) {
      const v = Math.round(stream.volume * 100);
      if (Number(vol.value) !== v) vol.value = String(v);
      paintVolume(vol);
    }
  }

  // The sleeve is outside the polled fragment, so the cover is copied over from
  // #live and crossfaded there: the node htmx would transition is not the node that
  // changes.
  function syncCover() {
    const sleeve = document.getElementById("sleeve");
    if (!sleeve) return;
    const src = document.querySelector("#live [data-cover]")?.dataset.cover || "";
    if ((sleeve.dataset.cover || "") === src) return;
    sleeve.dataset.cover = src;
    const star = sleeve.querySelector(".star");
    const old = sleeve.querySelector("img.cover.live");
    if (!src) {
      old?.remove();
      if (star) star.hidden = false;
      return;
    }
    const next = new Image();
    next.className = "cover";
    next.alt = "";
    next.addEventListener("load", () => {
      if (star) star.hidden = true;
      sleeve.append(next);
      void next.offsetWidth;          // paint at opacity 0 before fading in
      next.classList.add("shown");
      setTimeout(() => old?.remove(), 320);
    });
    next.src = src;
  }

  /* Arriving on a station opens its mount so the first track is already being
     encoded when play is pressed — but a mount with no listener closes itself
     after IDLE_STOP_S, so a page nobody touches costs ninety seconds of encoding
     and nothing else. No audio element is touched, so nothing plays. */
  let warmed = "";

  function warm(station) {
    if (!station || warmed === station || isPlaying()) return;
    warmed = station;
    setTimeout(() => {
      if (isPlaying() || warmed !== station) return;
      fetch("/s/" + station + "/start", { method: "POST" }).catch(() => {});
    }, 1200);
  }

  function tuneStation() {
    const bar = playerbar();
    if (!bar) return;
    const station = bar.dataset.station;
    if (station === current) return;
    const wasPlaying = isPlaying();
    current = station;
    // Switching while listening follows the listener to the new station; a
    // station change on a silent page stays silent.
    if (wasPlaying) listen();
    else warm(station);
  }

  function init() {
    localiseTimes();
    const bar = playerbar();
    if (!bar) return;
    if (bar.dataset.name) document.title = bar.dataset.name + " · Spica";
    wireBar();
    restoreSettings();
    syncCover();
    if (!isPlaying()) restArc();
    window.spicaPlayerReady = true;
    if (!current) {
      current = bar.dataset.station;
      // No autoplay. Landing only preloads the mount; the listener decides.
      setPill("press play");
      warm(current);
    } else {
      tuneStation();
    }
  }

  stream.addEventListener("timeupdate", ensureContext);
  stream.addEventListener("playing", () => {
    playing = true;
    reconnecting = false;
    setPill("live", "live");
    animate();
  });
  stream.addEventListener("pause", () => {
    if (swapping || reconnecting) return;
    // A pause not initiated by stop() (Chrome's media controls or a media key)
    // is still the listener stopping: without wanted=false the heartbeat timer
    // would reconnect behind them a few seconds later.
    if (playing && wanted) {
      stop();
      return;
    }
    playing = false;
    setPill("off air");
    stopAnimation();
  });
  stream.addEventListener("ended", () => {
    if (swapping) return;
    playing = false;
    stopAnimation();
    stopBeat();
    if (wanted) {
      reconnect("ended");
      return;
    }
    setPill("press play");
  });
  stream.addEventListener("error", () => {
    if (!wanted || swapping) return;
    playing = false;
    stopAnimation();
    // The mount closed underneath us or the browser stalled; rejoin rather than
    // leaving the page posting heartbeats for a stream nobody can hear.
    reconnect("error");
  });

  // A backgrounded tab stops polling — browsers throttle timers to about once a
  // minute — so coming back to the page could show the previous track for a minute
  // before the next tick arrived. Ask for a fresh fragment the moment it is visible.
  document.addEventListener("visibilitychange", () => {
    ensureContext();
    if (document.visibilityState !== "visible" || !window.htmx) return;
    document.querySelectorAll("[data-refresh-visible]").forEach((el) => {
      htmx.trigger(el, "refresh");
    });
  });
  document.addEventListener("pointerdown", ensureContext, { passive: true });

  // A boosted admin navigation swaps the shell in place, so the browser keeps the
  // old scroll position. A new page starts at the top.
  document.addEventListener("click", (event) => {
    if (event.target.closest(".sitenav a")) window.scrollTo(0, 0);
  });

  window.initPlayer = init;
  document.body.addEventListener("htmx:after:settle", init);

  /* The ledger changes only when the track changes, and the 5 s live swap is the
     signal. The 60 s poll is a safety net, not the primary path. */
  let lastTrack = null;
  let lastStation = "";

  function noteTrack() {
    const el = document.querySelector("#live [data-track]");
    const track = el ? el.dataset.track || "" : "";
    if (lastTrack === null) {
      lastTrack = track;
      return;
    }
    if (track === lastTrack) return;
    lastTrack = track;
    if (window.htmx) htmx.trigger("#hist", "refresh");
  }

  // Every swap is worth a look: the live poll and the history poll share this
  // listener, and noteTrack() is a no-op while the track is the same.
  document.body.addEventListener("htmx:after:swap", () => {
    const station = playerbar()?.dataset.station || "";
    if (station !== lastStation) {
      lastStation = station;
      lastTrack = null;
    }
    noteTrack();
  });

  init();
  noteTrack();
})();
