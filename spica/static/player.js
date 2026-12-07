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
  let level = 0;                   // smoothed 0..1 for the speaker holes
  let wantCodec = "";              // the listener's chosen stream, kept across stations

  function playerbar() {
    return document.querySelector("[data-player]");
  }

  function setPill(text, cls) {
    const bar = playerbar();
    const pill = bar?.querySelector(".pill");
    const btn = bar?.querySelector(".play");
    const dial = document.getElementById("dial");
    if (!pill) return;
    pill.textContent = text;
    pill.classList.toggle("tuning", cls === "tuning");
    pill.classList.toggle("live", cls === "live");
    if (dial) {
      dial.classList.toggle("tuning", cls === "tuning");
      dial.classList.toggle("live", cls === "live");
    }
    if (btn) {
      btn.classList.toggle("is-playing", cls === "live");
      btn.setAttribute("aria-label", cls === "live" ? "stop" : "listen");
    }
    if (cls !== "live") restArc();
  }

  /* ---- the level: the red backing glows through the punched leather ---- */

  function setArc(value) {
    const speaker = document.getElementById("speaker");
    if (!speaker) return;
    speaker.style.setProperty("--level", Math.max(0, Math.min(1, value)).toFixed(2));
  }

  function restArc() {
    level = 0;
    document.getElementById("speaker")?.style.setProperty("--level", "0");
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
    return true;
  }

  function draw() {
    if (!analyser) { raf = 0; return; }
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
    ctx.resume();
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
  let beatCleanup = null;

  function stopBeat() {
    if (beat) clearInterval(beat);
    beat = null;
    if (beatCleanup) {
      beatCleanup();
      beatCleanup = null;
    }
  }

  // The radio only talks when somebody can hear it, and a socket is not proof of
  // that. A closed tab stops beating, so the DJ stops within a minute.
  function startBeat(station) {
    stopBeat();
    let ticks = 0;
    let seen = 0;
    let stalled = 0;
    let primed = false;  // nothing has had a chance to advance yet
    // "timeupdate" only fires while audio is actually advancing, which is what
    // "somebody can hear this" means. A closed mount does not always raise
    // "error" — it just stops delivering bytes.
    const onTick = function () { ticks++; };
    stream.addEventListener("timeupdate", onTick);
    const ping = function () {
      if (primed && ticks === seen) {
        if (++stalled >= 2) {            // two beats with no audio moving
          stopBeat();
          stream.pause();
          setPill("off air");
          stopAnimation();
          return;
        }
      } else if (ticks !== seen) {
        stalled = 0;
        seen = ticks;
      }
      primed = true;
      fetch("/s/" + station + "/hear", { method: "POST", keepalive: true }).catch(function () {});
    };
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
    stream.pause();
    stream.src = src + (src.includes("?") ? "&" : "?") + "t=" + Date.now();
    stream.load();
    try {
      await stream.play();
      return true;
    } catch {
      return false;
    }
  }

  async function listen() {
    const bar = playerbar();
    if (!bar) return;
    const mine = ++attempt;
    wanted = true;
    const { start, state: stateUrl, station } = bar.dataset;
    // Through the relay, so the picker can tell a browser from a VLC. A station
    // with more than one stream plays the one picked in the format selector.
    const codec = chosenStream();
    const src = "/listen/" + station + (codec ? "/" + codec : "");
    current = station;

    if (await isLive(stateUrl + streamQuery())) {
      if (mine !== attempt) return;
      if (!(await join(src))) setPill("off air");
      else startBeat(station);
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
    setPill("off air");
  }

  function stop() {
    attempt++;
    playing = false;
    wanted = false;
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
    if (!bar || bar.dataset.wired === "1") return;
    bar.dataset.wired = "1";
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

  // The needle angle is printed by the server; this keeps it right if a morph ever
  // leaves the dial with a stale value.
  function setNeedle() {
    const dial = document.getElementById("dial");
    if (!dial) return;
    const keys = [...document.querySelectorAll(".presets .key")];
    const i = keys.findIndex((key) => key.classList.contains("is-on"));
    const n = Math.max(keys.length - 1, 1);
    const deg = keys.length <= 1 ? 0 : -55 + 110 * (Math.max(i, 0) / n);
    const value = deg.toFixed(1) + "deg";
    if (dial.style.getPropertyValue("--needle") !== value) {
      dial.style.setProperty("--needle", value);
    }
  }

  // The cover lives in the dial, outside the polled fragment, so it is copied over
  // from #live and crossfaded there: the node that htmx would transition is not the
  // node that changes.
  function syncCover() {
    const bull = document.querySelector("#dial .bullseye");
    if (!bull) return;
    const src = document.querySelector("#live [data-cover]")?.dataset.cover || "";
    if ((bull.dataset.cover || "") === src) return;
    bull.dataset.cover = src;
    const star = bull.querySelector(".star");
    const old = bull.querySelector("img.cover.live");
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
      bull.append(next);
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
    setNeedle();
    syncCover();
    if (!isPlaying()) restArc();
    bar.dataset.ready = "1";
    if (!current) {
      current = bar.dataset.station;
      // No autoplay. Landing only preloads the mount; the listener decides.
      setPill("press play");
      warm(current);
    } else {
      tuneStation();
    }
  }

  stream.addEventListener("playing", () => {
    playing = true;
    setPill("live", "live");
    animate();
  });
  stream.addEventListener("pause", () => { playing = false; setPill("off air"); stopAnimation(); });
  stream.addEventListener("ended", () => {
    playing = false;
    setPill("press play");
    stopAnimation();
    stopBeat();  // nothing is being heard any more, so stop claiming otherwise
  });
  stream.addEventListener("error", () => {
    if (!wanted) return;
    playing = false;
    setPill("off air");
    stopAnimation();
    // The mount closed underneath us. Without this the page keeps posting its
    // heartbeat every 20 s and the station keeps picking for an empty room.
    stopBeat();
  });

  // A backgrounded tab stops polling — browsers throttle timers to about once a
  // minute — so coming back to the page could show the previous track for a minute
  // before the next tick arrived. Ask for a fresh fragment the moment it is visible.
  document.addEventListener("visibilitychange", () => {
    if (document.visibilityState !== "visible" || !window.htmx) return;
    document.querySelectorAll("[data-refresh-visible]").forEach((el) => {
      htmx.trigger(el, "refresh");
    });
  });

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
