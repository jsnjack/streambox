(() => {
  'use strict';
  const $ = id => document.getElementById(id);
  const video = $('video'), player = $('player'), timeline = $('timeline'), qualityMenu = $('quality');
  const id = document.body.dataset.id;
  const storageKey = `streambox-position-${id}`;
  // TV browsers have small media buffer quotas; desktops and tablets can
  // hold minutes of video.
  const isTV = /SMART-TV|SmartTV|Tizen|Web0S|webOS|NetCast|BRAVIA|HbbTV|CrKey|AFT/i.test(navigator.userAgent);
  const heartbeatMs = 15000;
  // Give up only after a minute without progress; until then retry with
  // backoff while the buffer lasts.
  const giveUpMs = 60000;
  // Quality changes only when the person picks one. A stall once playback
  // has run playedBeforeStall seconds since a start or seek pauses it until
  // rebufferFirst seconds are buffered, doubling with each stall up to
  // rebufferMax: a slow or unsteady connection gets longer runs at full
  // quality instead of stutter. After repeated stalls the overlay offers a
  // lower quality.
  const playedBeforeStall = 2, rebufferFirst = 20, rebufferMax = 240, offerLowerAfter = 2;
  // Report the video as watched to the end once it has played for 60
  // seconds, or half the last tenth of a short video, within its last tenth.
  // Seeks do not count. The server then shows a watched badge on it.
  const finishSeconds = 60;

  let info, direct = false, offset = 0, position = 0, token = null, hls = null;
  let loading = false, playing = false, stale = false, force = false, scrubbing = false;
  let generation = 0, request = null, recovery = 0, awakeTimer, hlsScript, noticeTimer;
  let releasing = Promise.resolve();
  let preroll = 0, level = 'original', quality = 'original';
  let buffer = { kept: 0, encoded: 0, complete: false }, heartbeatTimer = null;
  let lastProgress = 0, lastCurrent = -1, retries = 0, retryTimer = null, mediaRecoveries = 0;
  // runFrom is where playback last began after a start or seek, -1 until
  // it has.
  let runFrom = -1, stalls = 0, rebuffering = false, rebufferTimer = null;
  let tailPlayed = 0, lastTick = null, finished = false;

  function readStorage(key) {
    try { return localStorage.getItem(key); } catch (error) { console.debug('Read player preference', error); return null; }
  }
  function writeStorage(key, value) {
    try { localStorage.setItem(key, value); } catch (error) { console.debug('Save player preference', error); }
  }
  function seconds(value) {
    const time = Math.max(0, Math.floor(value || 0));
    return time >= 3600 ? `${Math.floor(time / 3600)}:${String(Math.floor(time / 60) % 60).padStart(2, '0')}:${String(time % 60).padStart(2, '0')}` : `${Math.floor(time / 60)}:${String(time % 60).padStart(2, '0')}`;
  }
  function currentPosition() {
    if (playing && !loading && video.readyState > 0) return offset + video.currentTime;
    if (!playing && !stale && video.readyState > 0 && (token || direct)) return offset + video.currentTime;
    return position;
  }
  function savePosition() {
    position = currentPosition();
    writeStorage(storageKey, video.ended || (info && position >= info.duration - 1) ? '0' : String(position));
  }
  // bufferedAhead returns the seconds of video the browser holds ahead of
  // the playhead.
  function bufferedAhead() {
    const at = video.currentTime;
    for (let i = 0; i < video.buffered.length; i++) {
      if (video.buffered.start(i) <= at + 0.5 && at <= video.buffered.end(i)) return video.buffered.end(i) - at;
    }
    return 0;
  }
  // encodedEnd returns the end of what the current session has encoded, on
  // the session's timeline.
  function encodedEnd() {
    let end = buffer.encoded;
    const details = hls && (hls.latestLevelDetails || ((hls.levels || [])[Math.max(0, hls.currentLevel)] || {}).details);
    if (details && details.totalduration) end = Math.max(end, details.totalduration);
    if (video.seekable.length) end = Math.max(end, video.seekable.end(video.seekable.length - 1));
    return Number.isFinite(end) ? end : buffer.encoded;
  }
  function render() {
    const duration = info ? info.duration : 0;
    const at = scrubbing ? Number(timeline.value) : currentPosition();
    if (!scrubbing) timeline.value = Math.min(duration, at);
    timeline.max = duration;
    timeline.disabled = !duration;
    timeline.setAttribute('aria-valuetext', `${seconds(at)} of ${seconds(duration)}`);
    $('time').textContent = `${seconds(at)} / ${seconds(duration)}`;
    $('toggle').textContent = playing ? 'Ⅱ' : '▶';
    $('toggle').setAttribute('aria-label', playing ? 'Pause' : 'Play');
    player.classList.toggle('playing', playing && !loading);
    $('mute').textContent = video.muted || video.volume === 0 ? '×♪' : '♪';
    $('mute').setAttribute('aria-label', video.muted ? 'Unmute' : 'Mute');
    // The lighter band shows how far ahead playback is safe.
    const band = $('buffered');
    if (duration && video.readyState > 0 && !stale) {
      const from = offset + video.currentTime, to = Math.min(duration, from + bufferedAhead());
      band.style.left = `${(100 * from) / duration}%`;
      band.style.width = `${(100 * Math.max(0, to - from)) / duration}%`;
    } else band.style.width = '0';
  }
  function trackFinish() {
    if (finished || !info || !info.duration || !playing || loading) { lastTick = null; return; }
    const at = currentPosition(), tail = info.duration / 10;
    const step = lastTick === null ? 0 : at - lastTick;
    lastTick = at;
    if (at < info.duration - tail || step <= 0 || step > 2) return;
    tailPlayed += step;
    if (tailPlayed < Math.min(finishSeconds, tail / 2)) return;
    finished = true;
    fetch(`/ui/playback/finished?id=${encodeURIComponent(id)}`, { method: 'POST' })
      .catch(error => console.debug('Report finished video', error));
  }
  function showStatus(message, busy = false, error = false) {
    $('overlay').hidden = false;
    $('status').textContent = message;
    $('start').disabled = busy;
    $('start').textContent = busy ? '◌' : '▶';
    $('retry').hidden = !error;
    render();
  }
  function hideStatus() {
    $('overlay').hidden = true;
    $('retry').hidden = true;
  }
  function notice(message) {
    const element = $('notice');
    element.textContent = message;
    element.hidden = false;
    clearTimeout(noticeTimer);
    noticeTimer = setTimeout(() => { element.hidden = true; }, 5000);
  }
  function awake() {
    player.classList.add('awake');
    clearTimeout(awakeTimer);
    awakeTimer = setTimeout(() => player.classList.remove('awake'), 2500);
  }

  // The heartbeat keeps the session alive while the page is open, paused
  // or not, tells the server where the player is, and learns which part of
  // the session's timeline is on disk.
  async function heartbeat() {
    const current = token;
    if (!current) return;
    try {
      const at = video.readyState > 0 ? video.currentTime : 0;
      const response = await fetch(`/ui/playback/heartbeat?token=${encodeURIComponent(current)}&at=${at.toFixed(2)}&paused=${playing ? 0 : 1}`, { method: 'POST' });
      if (current !== token) return;
      if (response.status === 410) {
        position = currentPosition();
        token = null;
        if (playing) startPlayback(position, level);
        else stale = true;
        return;
      }
      if (response.ok) buffer = await response.json();
    } catch (error) { console.debug('Playback heartbeat', error); }
  }
  function startHeartbeat() {
    clearInterval(heartbeatTimer);
    heartbeatTimer = setInterval(heartbeat, heartbeatMs);
    heartbeat();
  }

  async function releaseToken(value) {
    if (!value) return;
    const response = await fetch(`/ui/playback/stop?token=${encodeURIComponent(value)}`, { method: 'POST', keepalive: true });
    if (!response.ok) throw new Error('Could not stop the previous playback session.');
  }
  async function releaseStream() {
    const oldToken = token;
    token = null;
    clearInterval(heartbeatTimer);
    buffer = { kept: 0, encoded: 0, complete: false };
    if (hls) hls.stopLoad();
    releasing = releasing.catch(error => console.warn('Stop previous playback', error)).then(() => releaseToken(oldToken));
    await releasing;
  }
  function resetMedia() {
    if (hls) { hls.destroy(); hls = null; }
    video.pause();
    video.removeAttribute('src');
    video.load();
  }
  function loadHLS() {
    if (window.Hls) return Promise.resolve();
    if (!hlsScript) hlsScript = new Promise((resolve, reject) => {
      const script = document.createElement('script');
      script.src = '/ui/assets/hls.light.min.js';
      script.onload = resolve;
      script.onerror = () => { hlsScript = null; script.remove(); reject(new Error('Could not load the video player. Please retry.')); };
      document.head.appendChild(script);
    });
    return hlsScript;
  }
  async function playMedia() {
    try { await video.play(); }
    catch (error) {
      if (error.name === 'AbortError') return;
      if (error.name === 'NotAllowedError') { playing = false; showStatus('Ready. Press play to begin.'); }
      else fail(error.message);
    }
  }
  function fail(message) {
    savePosition();
    playing = false;
    loading = false;
    stale = !direct;
    clearTimeout(retryTimer);
    video.pause();
    releaseStream().catch(error => console.warn('Stop playback', error));
    showStatus(message, false, true);
  }

  function canDirect() {
    return !!info.directType && !!video.canPlayType(info.directType);
  }
  // lowerLevel returns the best level with a lower bitrate than the one
  // playing, or undefined: a small original has none.
  function lowerLevel() {
    const current = direct ? 'original' : level;
    const playing = current === 'original' ? info.bitrate : (info.levels.find(candidate => candidate.name === current) || {}).bits;
    const found = info.levels.find(candidate => candidate.name !== current && candidate.bits < (playing || Infinity));
    return found && found.name;
  }
  // rebuffer pauses a stalled video until a longer buffer has built up.
  function rebuffer() {
    rebuffering = true;
    stalls++;
    const goal = Math.min(rebufferMax, rebufferFirst * 2 ** (stalls - 1));
    let most = 0, grewAt = Date.now();
    video.pause();
    clearInterval(rebufferTimer);
    rebufferTimer = setInterval(() => {
      if (!rebuffering || !playing) { endRebuffer(); return; }
      const ahead = bufferedAhead();
      if (ahead > most + 0.5) { most = ahead; grewAt = lastProgress = Date.now(); }
      const end = offset + video.currentTime + ahead >= info.duration - 1;
      // Go on at the goal, at the end of the video, or when the browser
      // takes no more (its buffer is full).
      if (ahead >= goal || end || (ahead >= 5 && Date.now() - grewAt > 8000)) {
        endRebuffer();
        hideStatus();
        playMedia();
        return;
      }
      showStatus(`Buffering ${Math.floor(ahead)} of ${goal} seconds, so it plays on without pausing…`, true);
      $('lower').hidden = !(stalls >= offerLowerAfter && info.canConvert && lowerLevel());
    }, 500);
  }
  function endRebuffer() {
    rebuffering = false;
    clearInterval(rebufferTimer);
    $('lower').hidden = true;
  }

  async function startPlayback(at = position, levelName = quality) {
    if (!info) return;
    const version = ++generation;
    if (request) request.abort();
    request = new AbortController();
    const signal = request.signal;
    clearTimeout(retryTimer);
    position = Math.max(0, Math.min(at, Math.max(0, info.duration - 0.05)));
    loading = true;
    playing = true;
    stale = false;
    lastProgress = Date.now();
    showStatus('Preparing your video…', true);
    try {
      await releaseStream();
      if (version !== generation) return;
      resetMedia();
      direct = levelName === 'original' && !force && canDirect();
      level = levelName;
      runFrom = -1;
      if (direct) {
        offset = 0;
        video.src = info.directURL;
        // Browsers ignore seeking before loadedmetadata.
        return;
      }
      if (!info.canConvert) throw new Error('This video needs conversion. Install FFmpeg and ffprobe on the server, then retry.');
      await loadHLS();
      if (version !== generation) return;
      const mediaSource = window.Hls.isSupported();
      const nativeHLS = !mediaSource && !!video.canPlayType('application/vnd.apple.mpegurl');
      if (!mediaSource && !nativeHLS) throw new Error('This browser cannot play the streaming format. Try a current version of Firefox, Chrome, or Safari.');
      const response = await fetch('/ui/playback/start', {
        method: 'POST', headers: { 'Content-Type': 'application/json' }, signal,
        body: JSON.stringify({ id, start: position, force, level: levelName === 'original' ? '' : levelName })
      });
      if (!response.ok) throw new Error((await response.text()).trim());
      const session = await response.json();
      if (version !== generation) { await releaseToken(session.token); return; }
      token = session.token;
      offset = session.start;
      level = session.level || levelName;
      preroll = Math.max(0, position - offset);
      startHeartbeat();
      if (nativeHLS) {
        video.src = session.url;
      } else {
        const Hls = window.Hls;
        const retry = { maxNumRetry: 8, retryDelayMs: 500, maxRetryDelayMs: 8000 };
        hls = new Hls({
          startPosition: preroll, liveDurationInfinity: true, enableWorker: true,
          // As far ahead as the browser's memory allows: buffer, not a lower
          // quality, absorbs an unsteady connection.
          maxBufferLength: isTV ? 120 : 600, maxMaxBufferLength: 600, maxBufferSize: isTV ? 60e6 : 300e6,
          backBufferLength: 90, startFragPrefetch: true,
          fragLoadPolicy: { default: { maxTimeToFirstByteMs: 15000, maxLoadTimeMs: 60000, timeoutRetry: retry, errorRetry: retry } },
          playlistLoadPolicy: { default: { maxTimeToFirstByteMs: 10000, maxLoadTimeMs: 20000, timeoutRetry: retry, errorRetry: retry } }
        });
        hls.on(Hls.Events.MANIFEST_PARSED, () => {
          if (version !== generation) return;
          loading = false;
          playMedia();
        });
        hls.on(Hls.Events.ERROR, (_, data) => {
          if (!data.fatal || version !== generation || !playing) return;
          if (data.type === Hls.ErrorTypes.MEDIA_ERROR && mediaRecoveries++ < 2) { hls.recoverMediaError(); return; }
          if (data.type === Hls.ErrorTypes.MEDIA_ERROR && !force && recovery++ < 1) {
            force = true;
            startPlayback(currentPosition(), level);
            return;
          }
          retryLater();
        });
        hls.attachMedia(video);
        hls.loadSource(session.url);
      }
    } catch (error) {
      if (version !== generation || error.name === 'AbortError') return;
      if (Date.now() - lastProgress < giveUpMs && /fetch|network/i.test(error.message)) { retryLater(); return; }
      fail(error.message || 'Could not start playback. Please retry.');
    }
  }
  // retryLater restarts the session at the playhead with backoff, and gives
  // up after a minute without progress.
  function retryLater() {
    if (Date.now() - lastProgress > giveUpMs) { fail('Playback was interrupted. Retry, or download the original video.'); return; }
    const at = currentPosition(), delay = Math.min(8000, 500 * 2 ** retries++);
    showStatus('Reconnecting…', true);
    clearTimeout(retryTimer);
    retryTimer = setTimeout(() => { if (playing) startPlayback(at, level); }, delay);
  }
  function pause() {
    savePosition();
    endRebuffer();
    if (loading) {
      // Cancel a session that is still starting.
      generation++;
      if (request) request.abort();
      loading = false;
      stale = !direct;
      releaseStream().catch(error => console.warn('Stop starting playback', error));
    }
    playing = false;
    clearTimeout(retryTimer);
    video.pause();
    // The session stays, so resuming and short seeks are instant.
    heartbeat();
    showStatus('Paused');
  }
  function resume() {
    if (!info) return;
    if (playing && !video.paused) return;
    if (!stale && video.readyState > 0 && (direct ? video.getAttribute('src') : token)) {
      playing = true;
      lastProgress = Date.now();
      heartbeat();
      playMedia();
    } else startPlayback(position);
  }
  function toggle() {
    if (!info) return;
    if (loading || rebuffering || (playing && !video.paused)) pause();
    else resume();
  }
  function seek(at) {
    if (!info || !info.duration) return;
    position = Math.max(0, Math.min(at, info.duration - 0.05));
    writeStorage(storageKey, String(position));
    runFrom = -1;
    if (rebuffering) { endRebuffer(); if (playing) playMedia(); }
    if (direct && video.readyState > 0 && !stale) {
      video.currentTime = position;
    } else if (token && !stale && video.readyState > 0) {
      // Seek inside the session when the target is encoded and still on disk.
      const target = position - offset, end = encodedEnd();
      if (target >= Math.max(0, buffer.kept) && (target <= end - 1 || (buffer.complete && target <= end))) {
        video.currentTime = target;
        heartbeat();
      } else if (playing) startPlayback(position, level);
      else { stale = true; releaseStream().catch(error => console.warn('Stop playback after seek', error)); }
    } else if (playing) startPlayback(position);
    else stale = true;
    render();
  }
  async function fullscreen() {
    try {
      if (document.fullscreenElement) await document.exitFullscreen();
      else if (player.requestFullscreen) await player.requestFullscreen();
      else if (video.webkitEnterFullscreen) video.webkitEnterFullscreen();
    } catch (error) { console.debug('Fullscreen unavailable', error); }
  }

  $('start').addEventListener('click', toggle);
  $('toggle').addEventListener('click', toggle);
  video.addEventListener('click', toggle);
  video.addEventListener('dblclick', fullscreen);
  $('fullscreen').addEventListener('click', fullscreen);
  $('rewind').addEventListener('click', () => seek(currentPosition() - 10));
  $('forward').addEventListener('click', () => seek(currentPosition() + 10));
  $('lower').addEventListener('click', () => {
    const next = lowerLevel();
    if (!next) return;
    endRebuffer();
    // For this video only: the menu's choice is the one that is remembered.
    quality = next;
    qualityMenu.value = next;
    stalls = 0;
    startPlayback(currentPosition(), next);
  });
  $('retry').addEventListener('click', () => { recovery = 0; retries = 0; mediaRecoveries = 0; if (info) startPlayback(position); else init(); });
  timeline.addEventListener('input', () => { scrubbing = true; render(); });
  timeline.addEventListener('change', () => { scrubbing = false; seek(Number(timeline.value)); });
  qualityMenu.addEventListener('change', () => {
    quality = qualityMenu.value;
    writeStorage('streambox-quality', quality);
    const wanted = quality;
    stalls = 0;
    if ((token || direct) && !stale && wanted !== (direct ? 'original' : level)) {
      if (playing) startPlayback(currentPosition(), wanted);
      else { position = currentPosition(); stale = true; releaseStream().catch(error => console.warn('Stop playback for quality change', error)); }
    }
    render();
  });
  $('volume').addEventListener('input', () => {
    video.volume = Number($('volume').value);
    video.muted = false;
    writeStorage('streambox-volume', String(video.volume));
    render();
  });
  $('mute').addEventListener('click', () => { video.muted = !video.muted; render(); });
  video.addEventListener('loadedmetadata', () => {
    if (!playing) return;
    if (direct) {
      if (Number.isFinite(video.duration)) info.duration = video.duration;
      video.currentTime = position;
    } else if (!hls) video.currentTime = preroll;
    loading = false;
    playMedia();
    render();
  });
  video.addEventListener('playing', () => {
    playing = true;
    loading = false;
    retries = 0;
    lastProgress = Date.now();
    if (runFrom < 0) runFrom = video.currentTime;
    endRebuffer();
    hideStatus();
    awake(); render();
  });
  video.addEventListener('waiting', () => {
    if (!playing || loading || rebuffering) return;
    showStatus('Buffering…', true);
    // A stall once playback has run means the connection is slower than
    // the video: build up a longer buffer before going on.
    if (runFrom >= 0 && video.currentTime - runFrom >= playedBeforeStall) rebuffer();
  });
  video.addEventListener('timeupdate', () => {
    if (video.currentTime !== lastCurrent) { lastCurrent = video.currentTime; lastProgress = Date.now(); }
    render(); trackFinish();
  });
  video.addEventListener('progress', render);
  video.addEventListener('ended', () => {
    savePosition();
    position = 0;
    playing = false;
    stale = true;
    releaseStream().catch(error => console.warn('Stop finished playback', error));
    showStatus('Finished. Play again?');
  });
  video.addEventListener('error', () => {
    if (!playing || hls || !video.getAttribute('src')) return;
    if (direct && info.canConvert) {
      position = currentPosition();
      direct = false;
      startPlayback(position, info.levels.length ? info.levels[0].name : 'original');
    } else if (recovery++ < 1 && info.canConvert) {
      force = true;
      startPlayback(currentPosition(), level);
    } else fail('This video could not be played. Retry, or download the original.');
  });
  player.addEventListener('pointermove', awake);
  player.addEventListener('pointerdown', awake);
  // TV remotes send media keys; webOS and Tizen browsers report some of
  // them only by key code.
  const remoteKeys = { 415: 'MediaPlay', 19: 'MediaPause', 10252: 'MediaPlayPause', 417: 'MediaFastForward', 412: 'MediaRewind', 413: 'MediaStop' };
  document.addEventListener('keydown', event => {
    const media = event.key && event.key.startsWith('Media') ? event.key : remoteKeys[event.keyCode];
    if (media) {
      event.preventDefault();
      switch (media) {
        case 'MediaPlayPause': toggle(); break;
        case 'MediaPlay': resume(); break;
        case 'MediaPause': case 'MediaStop': if (playing || loading) pause(); break;
        case 'MediaFastForward': case 'MediaTrackNext': seek(currentPosition() + 10); break;
        case 'MediaRewind': case 'MediaTrackPrevious': seek(currentPosition() - 10); break;
      }
      awake();
      return;
    }
    if (event.ctrlKey || event.altKey || event.metaKey || event.target.isContentEditable || /^(INPUT|SELECT|TEXTAREA)$/.test(event.target.tagName)) return;
    if ((event.key === ' ' || event.key === 'Enter') && /^(BUTTON|A)$/.test(event.target.tagName)) return;
    switch (event.key.toLowerCase()) {
      case ' ': case 'k': event.preventDefault(); toggle(); break;
      case 'arrowleft': event.preventDefault(); seek(currentPosition() - 10); break;
      case 'arrowright': event.preventDefault(); seek(currentPosition() + 10); break;
      case 'f': fullscreen(); break;
      case 'm': video.muted = !video.muted; render(); break;
    }
    awake();
  });
  window.addEventListener('pagehide', () => {
    savePosition();
    generation++;
    if (request) request.abort();
    if (token) {
      const url = `/ui/playback/stop?token=${encodeURIComponent(token)}`;
      if (!navigator.sendBeacon(url, '')) fetch(url, { method: 'POST', keepalive: true }).catch(error => console.debug('Stop abandoned playback', error));
    }
  });
  setInterval(() => { if (playing && !loading) savePosition(); }, 5000);

  async function init() {
    showStatus('Preparing your video…', true);
    try {
      const response = await fetch(`/ui/playback?id=${encodeURIComponent(id)}`);
      if (!response.ok) throw new Error('Could not find this video. Return to the library and refresh.');
      info = await response.json();
      info.levels = info.levels || [];
      const savedQuality = readStorage('streambox-quality');
      if ([...qualityMenu.options].some(option => option.value === savedQuality)) quality = savedQuality;
      qualityMenu.value = quality;
      const saved = Number(readStorage(storageKey));
      position = Number.isFinite(saved) && saved > 0 && saved < info.duration - 5 ? saved : 0;
      const volume = readStorage('streambox-volume');
      if (volume !== null && Number.isFinite(Number(volume))) video.volume = Math.max(0, Math.min(1, Number(volume)));
      $('volume').value = video.volume;
      showStatus(position > 0 ? `Resume from ${seconds(position)}` : 'Ready when you are.');
    } catch (error) { showStatus(error.message, false, true); }
  }
  init();
})();
