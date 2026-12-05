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
  // A level needs this many times its average bitrate to play smoothly.
  const levelMargin = 1.75, originalMargin = 1.4;
  // Auto quality: step down when less than lowBuffer seconds are buffered
  // and falling, or after a stall; step up after the buffer has stayed above
  // highBuffer seconds for stableMs with speed to spare.
  const lowBuffer = 15, highBuffer = 60, stableMs = 60000, upMargin = 1.5, settleMs = 10000;
  // Report the video as watched to the end once it has played for 60
  // seconds, or half the last tenth of a short video, within its last tenth.
  // Seeks do not count. The server then shows a watched badge on it.
  const finishSeconds = 60;

  let info, direct = false, offset = 0, position = 0, token = null, hls = null;
  let loading = false, playing = false, stale = false, force = false, scrubbing = false;
  let generation = 0, request = null, recovery = 0, awakeTimer, hlsScript, noticeTimer;
  let releasing = Promise.resolve();
  let preroll = 0, level = 'original', quality = 'auto';
  let buffer = { kept: 0, encoded: 0, complete: false }, heartbeatTimer = null;
  let lastProgress = 0, lastCurrent = -1, retries = 0, retryTimer = null, mediaRecoveries = 0;
  let sessionStarted = 0, seekedAt = 0, steppedDownAt = 0, highSince = 0, aheadSamples = [];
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
  function levelLabel(name) {
    return name === 'original' ? 'Original' : name;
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
    qualityMenu.options[0].textContent = quality === 'auto' && (token || direct) ? `Auto (${levelLabel(direct ? 'original' : level)})` : 'Auto';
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

  // Quality. speed() is the best known speed of the link to the server in
  // bits per second: what hls.js measured, else what a relay reported.
  function speed() {
    const measured = hls && hls.bandwidthEstimate > 0 && sessionStarted && Date.now() - sessionStarted > 5000 ? hls.bandwidthEstimate : 0;
    return measured || (info && info.speed) || 0;
  }
  function canDirect() {
    return !!info.directType && !!video.canPlayType(info.directType);
  }
  // chooseLevel returns the level to start at: the one the menu names, or
  // for Auto the highest that fits the known speed. Without a measurement
  // Auto starts with the original and steps down if it must.
  function chooseLevel() {
    if (quality !== 'auto') return quality;
    const known = speed();
    if (!known || (info.bitrate && known >= originalMargin * info.bitrate)) return 'original';
    for (const candidate of info.levels) {
      if (known >= levelMargin * candidate.bits && (!info.bitrate || candidate.bits < info.bitrate)) return candidate.name;
    }
    return info.levels.length ? info.levels[info.levels.length - 1].name : 'original';
  }
  function levelBits(name) {
    if (name === 'original') return info.bitrate || 0;
    const found = info.levels.find(candidate => candidate.name === name);
    return found ? found.bits : 0;
  }
  function stepDown(reason) {
    if (quality !== 'auto' || !info.canConvert || loading) return;
    const current = direct ? 'original' : level;
    const names = ['original', ...info.levels.map(candidate => candidate.name)];
    let next = names[names.indexOf(current) + 1];
    const known = speed();
    // Skip levels the measured speed cannot carry either.
    while (next && known && names.indexOf(next) < names.length - 1 && known < levelMargin * levelBits(next)) next = names[names.indexOf(next) + 1];
    if (!next) return;
    steppedDownAt = Date.now();
    highSince = 0;
    aheadSamples = [];
    notice(current === 'original' ? `Converting to ${next} for smoother playback` : `Switching to ${next}: ${reason}`);
    startPlayback(currentPosition(), next);
  }
  function stepUp() {
    const names = ['original', ...info.levels.map(candidate => candidate.name)];
    const index = names.indexOf(level);
    if (index <= 0) return;
    const next = names[index - 1];
    if (next === 'original' && !info.bitrate) return;
    if (speed() < upMargin * levelBits(next)) return;
    highSince = 0;
    notice(`Switching to ${levelLabel(next)}: the connection has room`);
    startPlayback(currentPosition(), next);
  }
  // watchQuality runs every two seconds during playback.
  function watchQuality() {
    if (!info || !playing || loading || quality !== 'auto' || Date.now() - sessionStarted < settleMs || Date.now() - seekedAt < settleMs) return;
    const ahead = bufferedAhead();
    const complete = buffer.complete || (direct && video.buffered.length && video.buffered.end(video.buffered.length - 1) >= video.duration - 1);
    aheadSamples.push(ahead);
    if (aheadSamples.length > 3) aheadSamples.shift();
    const falling = aheadSamples.length === 3 && aheadSamples[0] > aheadSamples[1] && aheadSamples[1] > aheadSamples[2];
    if (!complete && ahead < lowBuffer && falling) { stepDown('the connection is slower than the video'); return; }
    if (ahead > highBuffer && !direct && Date.now() - steppedDownAt > 2 * stableMs) {
      if (!highSince) highSince = Date.now();
      else if (Date.now() - highSince > stableMs) stepUp();
    } else highSince = 0;
  }

  async function startPlayback(at = position, levelName = chooseLevel()) {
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
      sessionStarted = Date.now();
      aheadSamples = [];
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
          maxBufferLength: 120, maxMaxBufferLength: 600, maxBufferSize: isTV ? 60e6 : 300e6,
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
    if (loading || (playing && !video.paused)) pause();
    else resume();
  }
  function seek(at) {
    if (!info || !info.duration) return;
    position = Math.max(0, Math.min(at, info.duration - 0.05));
    writeStorage(storageKey, String(position));
    seekedAt = Date.now();
    aheadSamples = [];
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
  $('retry').addEventListener('click', () => { recovery = 0; retries = 0; mediaRecoveries = 0; if (info) startPlayback(position); else init(); });
  timeline.addEventListener('input', () => { scrubbing = true; render(); });
  timeline.addEventListener('change', () => { scrubbing = false; seek(Number(timeline.value)); });
  qualityMenu.addEventListener('change', () => {
    quality = qualityMenu.value;
    writeStorage('streambox-quality', quality);
    const wanted = chooseLevel();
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
    hideStatus();
    awake(); render();
  });
  video.addEventListener('waiting', () => {
    if (!playing || loading) return;
    showStatus('Buffering…', true);
    // A stall long after a start or seek means the link cannot keep up.
    if (Date.now() - sessionStarted > settleMs && Date.now() - seekedAt > settleMs) {
      setTimeout(() => { if (playing && video.readyState < 3) stepDown('playback stalled'); }, 3000);
    }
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
  setInterval(watchQuality, 2000);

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
