// Play on TV: a menu of the TVs on the network for any element with
// data-tv-play="<video id>", and a now-playing bar with the TV's controls.
// The server (or a relay) finds the TVs and sends them the commands.
(() => {
  'use strict';
  let menu = null, sessions = [], pollTimer = null, toastTimer = null, pending = {};

  function element(tag, className, text) {
    const node = document.createElement(tag);
    if (className) node.className = className;
    if (text !== undefined) node.textContent = text;
    return node;
  }
  function clock(value) {
    const time = Math.max(0, Math.floor(value || 0));
    const minutes = String(Math.floor(time / 60) % 60), seconds = String(time % 60).padStart(2, '0');
    return time >= 3600 ? `${Math.floor(time / 3600)}:${minutes.padStart(2, '0')}:${seconds}` : `${minutes}:${seconds}`;
  }
  // wait says how long until a buffering video starts.
  function wait(value) {
    const minutes = Math.ceil(Math.max(0, value || 0) / 60);
    if (minutes <= 1) return 'about a minute';
    return minutes >= 60 ? `${Math.floor(minutes / 60)} h ${minutes % 60} min` : `${minutes} min`;
  }
  function toast(message, hint) {
    let node = document.getElementById('tv-toast');
    if (!node) { node = element('div', 'tv-toast'); node.id = 'tv-toast'; node.setAttribute('role', 'alert'); document.body.appendChild(node); }
    node.replaceChildren(element('strong', '', message));
    if (hint) node.appendChild(element('p', '', hint));
    node.classList.add('show');
    clearTimeout(toastTimer);
    toastTimer = setTimeout(() => node.classList.remove('show'), hint ? 15000 : 5000);
    node.onclick = () => node.classList.remove('show');
  }
  async function request(path, body) {
    const response = await fetch(path, body === undefined ? {} : {
      method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body)
    });
    const data = await response.json().catch(() => ({}));
    if (!response.ok) {
      const error = new Error(data.error || `The server answered ${response.status}.`);
      error.hint = data.hint;
      throw error;
    }
    return data;
  }

  function closeMenu() {
    if (menu) { menu.remove(); menu = null; }
  }
  async function openMenu(button, id, title) {
    closeMenu();
    menu = element('div', 'tv-menu');
    menu.setAttribute('role', 'menu');
    const rect = button.getBoundingClientRect();
    menu.style.top = `${window.scrollY + rect.bottom + 6}px`;
    menu.style.left = `${Math.max(8, Math.min(window.scrollX + rect.left, window.scrollX + document.documentElement.clientWidth - 280))}px`;
    document.body.appendChild(menu);
    const own = menu;
    const fill = (data, refreshing) => {
      if (menu !== own) return;
      own.replaceChildren(element('p', 'tv-menu-title', `Play ${title ? `“${title}”` : 'this video'} on`));
      for (const tv of data.tvs) {
        const choice = element('button', 'tv-choice');
        choice.type = 'button';
        choice.setAttribute('role', 'menuitem');
        choice.append(element('span', '', `▶ ${tv.name}`), element('small', '', tv.model || ''));
        choice.addEventListener('click', () => { closeMenu(); play(tv, id); });
        own.appendChild(choice);
      }
      if (!data.tvs.length) own.appendChild(element('p', 'tv-empty', refreshing || data.searching ? 'Looking for TVs…' : 'No TVs found. Check that the TV is on and on this network.'));
      const here = element('a', 'tv-choice', 'This device (browser)');
      here.href = `/ui/watch?id=${encodeURIComponent(id)}`;
      here.setAttribute('role', 'menuitem');
      const again = element('button', 'tv-again', 'Search again');
      again.type = 'button';
      again.addEventListener('click', () => load(true));
      own.append(here, again);
      const first = own.querySelector('.tv-choice');
      if (first && !refreshing) first.focus();
    };
    const load = async refresh => {
      fill({ tvs: [], searching: true }, true);
      try {
        let data = await request(`/ui/tv${refresh ? '?refresh=1' : ''}`);
        // The first search runs in the background; show its result.
        for (let tries = 0; data.searching && !data.tvs.length && tries < 6 && menu === own; tries++) {
          await new Promise(resolve => setTimeout(resolve, 500));
          data = await request('/ui/tv');
        }
        fill(data, false);
      } catch (error) {
        if (menu === own) own.replaceChildren(element('p', 'tv-empty', error.message));
      }
    };
    load(false);
  }
  async function play(tv, id) {
    toast(`Sending to ${tv.name}…`, tv.samsung ? 'If the TV asks whether to allow this device, choose Allow.' : '');
    try {
      const data = await request('/ui/tv/play', { tv: tv.id, id, next: true });
      if (data.startsIn) {
        toast(`“${data.title}” starts on ${tv.name} in ${wait(data.startsIn)}`,
          'The connection home is slower than this video, so StreamBox downloads ahead first: then it plays to the end at full quality without pausing. The bar below can start it now, or at a lower quality.');
      } else toast(`Playing “${data.title}” on ${tv.name}`, data.note);
      poll();
    } catch (error) { toast(error.message, error.hint); }
  }
  async function control(session, action, value) {
    pending[session.tv] = Date.now();
    try {
      const data = await request('/ui/tv/control', { tv: session.tv, action, value });
      if (data.note) toast(`Playing “${data.title}” on ${session.tvName}`, data.note);
    } catch (error) { toast(error.message, error.hint); }
    poll();
  }

  function stateLabel(session) {
    switch (session.state) {
      case 'PLAYING': return 'Playing';
      case 'PAUSED_PLAYBACK': return 'Paused';
      case 'TRANSITIONING': return 'Starting…';
      case 'BUFFERING': return 'Buffering';
      case 'STOPPED': case 'NO_MEDIA_PRESENT': return 'Stopped';
      default: return session.state || 'Starting…';
    }
  }
  function button(label, title, onClick) {
    const node = element('button', '', label);
    node.type = 'button';
    node.title = title;
    node.setAttribute('aria-label', title);
    node.addEventListener('click', onClick);
    return node;
  }
  function renderBar() {
    let bar = document.getElementById('tv-bar');
    if (!sessions.length) {
      if (bar) bar.remove();
      document.body.classList.remove('tv-bar-open');
      return;
    }
    if (!bar) { bar = element('div', 'tv-bar'); bar.id = 'tv-bar'; bar.setAttribute('aria-label', 'Playing on TV'); document.body.appendChild(bar); }
    document.body.classList.add('tv-bar-open');
    bar.replaceChildren();
    for (const session of sessions) {
      const row = element('div', 'tv-session');
      const progress = element('div', 'tv-progress');
      const fill = element('span');
      fill.style.width = session.duration ? `${Math.min(100, (100 * session.position) / session.duration)}%` : '0';
      progress.appendChild(fill);
      const info = element('div', 'tv-info');
      const buffering = session.state === 'BUFFERING';
      info.append(element('strong', '', session.title || 'Video'),
        element('span', '', buffering
          ? `Buffering for ${session.tvName} · starts in ${wait(session.startsIn)}`
          : `${stateLabel(session)} on ${session.tvName} · ${clock(session.position)}${session.duration ? ` / ${clock(session.duration)}` : ''}`));
      if (session.message) info.appendChild(element('span', 'tv-message', session.message));
      const paused = session.state === 'PAUSED_PLAYBACK';
      const controls = element('div', 'tv-controls');
      if (buffering) {
        controls.append(
          button('Play now', 'Start the original now: it may pause to buffer', () => control(session, 'start')),
          button('Lower quality now', 'Start now at a quality the connection carries', () => control(session, 'lower')),
          button('■', 'Stop waiting', () => control(session, 'stop')));
        row.append(progress, info, controls);
        bar.appendChild(row);
        continue;
      }
      controls.append(
        button('↶10', 'Back 10 seconds', () => control(session, 'seek', Math.max(0, session.position - 10))),
        button(paused ? '▶' : '❚❚', paused ? 'Resume' : 'Pause', () => control(session, paused ? 'resume' : 'pause')),
        button('10↷', 'Forward 10 seconds', () => control(session, 'seek', session.position + 10)));
      if (session.volume >= 0) {
        controls.append(button('−', 'Volume down', () => control(session, 'volume', session.volume - 5)),
          element('span', 'tv-volume', String(session.volume)),
          button('+', 'Volume up', () => control(session, 'volume', session.volume + 5)));
      }
      const next = element('label', 'tv-next');
      const box = element('input');
      box.type = 'checkbox';
      box.checked = session.next;
      box.addEventListener('change', () => control(session, 'next', box.checked ? 1 : 0));
      next.append(box, document.createTextNode(' Next episode'));
      controls.append(next, button('■', 'Stop on TV', () => control(session, 'stop')));
      row.append(progress, info, controls);
      bar.appendChild(row);
    }
  }
  async function poll() {
    clearTimeout(pollTimer);
    try {
      const data = await request('/ui/tv/status');
      sessions = data.sessions || [];
      renderBar();
    } catch (error) { console.debug('TV status', error); }
    pollTimer = setTimeout(poll, sessions.length && !document.hidden ? 1000 : 5000);
  }

  document.addEventListener('click', event => {
    const trigger = event.target.closest('[data-tv-play]');
    if (trigger) {
      event.preventDefault();
      event.stopPropagation();
      if (menu && menu.dataset.for === trigger.dataset.tvPlay) { closeMenu(); return; }
      openMenu(trigger, trigger.dataset.tvPlay, trigger.dataset.title);
      if (menu) menu.dataset.for = trigger.dataset.tvPlay;
    } else if (menu && !menu.contains(event.target)) closeMenu();
  });
  document.addEventListener('keydown', event => { if (event.key === 'Escape') closeMenu(); });
  document.addEventListener('visibilitychange', () => { if (!document.hidden) poll(); });
  poll();
})();
