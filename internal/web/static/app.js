/* Dashboard helpers: JSON API calls, toast, tooltips, overflow menus, run polling, elapsed timers. */
(function () {
  // ---- toast / feedback
  let toastTimer = null;
  window.flash = function (message, ok) {
    let el = document.getElementById('toast');
    if (!el) { el = document.createElement('div'); el.id = 'toast'; document.body.appendChild(el); }
    el.className = 'toast' + (ok ? '' : ' error');
    el.textContent = message;
    el.hidden = false;
    clearTimeout(toastTimer);
    toastTimer = setTimeout(() => { el.hidden = true; }, ok ? 3500 : 8000);
  };
  // The sections a person unfolded stay unfolded when the page reloads (sections of the task card: section[id] > details).
  const folds = () => Array.from(document.querySelectorAll('section[id] > details.section'));
  window.reload = () => {
    try {
      sessionStorage.setItem('scroll:' + location.pathname, String(window.scrollY));
      sessionStorage.setItem('open:' + location.pathname, folds().filter((d) => d.open).map((d) => d.parentElement.id).join(' '));
    } catch (e) { /* ignore */ }
    window.location.reload();
  };
  try {
    const key = 'open:' + location.pathname;
    const open = (sessionStorage.getItem(key) || '').split(' ').filter(Boolean);
    sessionStorage.removeItem(key);
    folds().forEach((d) => { if (open.includes(d.parentElement.id)) d.open = true; });
  } catch (e) { /* ignore */ }
  window.go = (url) => { window.location.href = url; };

  // ---- "back" link of detail pages: points where the visitor came from (a same-origin list or object page,
  // filters and hash preserved) instead of the default list; Esc follows it when nothing else is focused.
  const backLabels = [['/mrs', 'Merge requests'], ['/issues', 'Задачи'], ['/runs', 'Сессии'], ['/history', 'История'], ['/ci', 'CI'], ['/workspaces', 'Workspaces'], ['/', 'Обзор'], ['/-/mr/', 'к MR'], ['/-/issue/', 'к задаче']];
  const backLink = document.querySelector('a[data-back]');
  window.backHref = (fallback) => (backLink && backLink.getAttribute('href')) || fallback;
  if (backLink) {
    try {
      const ref = document.referrer ? new URL(document.referrer) : null;
      if (ref && ref.origin === location.origin && ref.pathname !== location.pathname) {
        const known = backLabels.find(([path]) => path === ref.pathname || (path.endsWith('/') && path !== '/' && ref.pathname.startsWith(path)));
        if (known) {
          backLink.setAttribute('href', ref.pathname + ref.search + ref.hash);
          if (!known[0].startsWith('/-/')) backLink.textContent = '← ' + known[1];
        }
      }
    } catch (e) { /* ignore */ }
    document.addEventListener('keydown', (event) => {
      if (event.key !== 'Escape' || event.defaultPrevented) return;
      const t = event.target;
      if (t && (t.matches('input, textarea, select, [contenteditable]') || t.closest('dialog, .questions'))) return;
      if (document.querySelector('details.menu[open]')) return; // Escape closes the menu first
      window.location.href = backLink.getAttribute('href');
    });
  }
  try {
    const saved = sessionStorage.getItem('scroll:' + location.pathname);
    if (saved) { sessionStorage.removeItem('scroll:' + location.pathname); window.scrollTo(0, parseInt(saved, 10) || 0); }
  } catch (e) { /* ignore */ }

  // A press has to be visible before the server answers: starting a run first refreshes the object in GitLab,
  // which takes a second or two. The control goes busy at once, the overflow menu it sits in closes, and it
  // stays busy until the page reloads with the real state — otherwise it flicks back to its idle label in
  // between and looks as if the click never happened (and invites a second, duplicate one).
  function busy(button, on) {
    if (!button || !button.classList) return;
    if (!on && button.dataset.hold === '1') return;
    button.disabled = on;
    button.classList.toggle('busy', on);
    if (on) {
      const menu = button.closest('details.menu');
      if (menu) menu.removeAttribute('open');
    }
  }
  function hold(button) { if (button && button.dataset) { button.dataset.hold = '1'; busy(button, true); } }
  function release(button) { if (button && button.dataset) { delete button.dataset.hold; busy(button, false); } }

  async function call(method, url, body, button) {
    busy(button, true);
    let ok = false;
    try {
      const response = await fetch(url, {
        method,
        headers: { 'Content-Type': 'application/json' },
        body: body === undefined ? undefined : JSON.stringify(body),
      });
      const data = await response.json().catch(() => ({}));
      if (!response.ok || data.ok === false) throw new Error(data.error || response.statusText);
      ok = true;
      return data;
    } catch (error) {
      flash(error.message || String(error), false);
      return null;
    } finally {
      // Almost every successful action reloads the page or navigates away; the spinner covers that gap.
      // A failed one gives the control back at once, so the action can be repeated.
      if (ok) setTimeout(() => busy(button, false), 1500);
      else release(button);
    }
  }
  window.post = (url, body, button) => call('POST', url, body || {}, button);
  window.del = (url, button) => call('DELETE', url, undefined, button);
  // Release a run's branch to the main checkout: the worktree goes, the branch stays; the checkout command is copied.
  window.releaseBranch = function (runID, branch, button) {
    if (!confirm('Забрать ветку ' + branch + ' в основную копию? Workspace удалится, ветка и коммиты останутся.')) return;
    post('/api/runs/' + runID + '/release', {}, button).then(r => {
      if (!r) return;
      copyText(r.checkout);
      flash('Workspace удалён. В основной копии выполните: ' + r.checkout + ' (скопировано)', true);
      setTimeout(reload, 1500);
    });
  };

  // ---- agent usage: chips next to the agent picker with the spent share of the agent's 5-hour / weekly windows,
  // refreshed from /api/usage (the server polls the agents' own usage endpoints every USAGE_POLL_MIN minutes).
  (function agentUsage() {
    const box = document.querySelector('[data-usage]');
    if (!box) return;
    let data = null;
    const currentRunner = () => { const r = document.querySelector('input[name="runner"]:checked'); return r ? r.value : ''; };
    const currentModel = () => { const m = document.querySelector('input[name="model_' + currentRunner() + '"]:checked'); return m ? m.value.toLowerCase() : ''; };
    const esc = (t) => String(t).replace(/[&<>"']/g, (c) => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c]));
    const inWords = (ms) => {
      const m = Math.max(0, Math.round(ms / 60000));
      if (m < 60) return m + ' мин';
      const h = Math.floor(m / 60);
      if (h < 48) return h + ' ч' + (m % 60 ? ' ' + (m % 60) + ' мин' : '');
      return Math.floor(h / 24) + ' д ' + (h % 24) + ' ч';
    };
    const render = () => {
      const runner = currentRunner();
      const snap = data && data.agents ? data.agents[runner] : null;
      if (!snap) { box.hidden = true; box.innerHTML = ''; return; }
      const parts = [];
      const model = currentModel();
      (snap.limits || []).forEach((l) => {
        const isModel = l.kind === 'model';
        const current = isModel && model && l.model && l.model.toLowerCase() === model;
        const tipBits = [];
        if (l.kind === 'session') tipBits.push('5-часовое окно агента');
        else if (l.kind === 'weekly') tipBits.push('недельное окно агента, все модели');
        else if (isModel) tipBits.push('недельное окно модели ' + l.model + (current ? ' — выбранная сейчас' : ''));
        else if (l.kind === 'extra') tipBits.push('дополнительные кредиты сверх подписки');
        if (l.detail) tipBits.push(l.detail);
        if (l.resets_at && !l.resets_at.startsWith('0001')) { const left = new Date(l.resets_at) - Date.now(); if (left > 0) tipBits.push('сброс через ' + inWords(left)); }
        const pct = (l.kind !== 'extra' || l.percent > 0) ? Math.round(l.percent) + '%' : '';
        parts.push('<span class="uchip sev-' + esc(l.severity || 'normal') + (current ? ' current' : '') + ' tip" data-tip="' + esc(tipBits.join(' · ')) + '"><span class="k">' + esc(l.label) + '</span>' + esc(pct) + '</span>');
      });
      if (snap.error) parts.push('<span class="uchip sev-off tip" data-tip="' + esc(snap.error) + '">usage недоступен</span>');
      if (!parts.length) { box.hidden = true; box.innerHTML = ''; return; }
      const fetched = snap.fetched_at ? new Date(snap.fetched_at) : null;
      const meta = [snap.plan, fetched ? 'обновлено ' + inWords(Date.now() - fetched) + ' назад' : ''].filter(Boolean).join(' · ');
      box.innerHTML = parts.join('') + (meta ? '<span class="small muted tip" data-tip="Лимиты подписки агента по данным его собственного usage-эндпоинта; обновляются каждые ' + esc(data.poll_min || 5) + ' мин.">' + esc(meta) + '</span>' : '');
      box.hidden = false;
    };
    const load = async () => {
      try { const res = await fetch('/api/usage'); data = await res.json(); } catch (e) { data = null; }
      render();
    };
    document.addEventListener('change', (e) => { if (e.target && e.target.name && (e.target.name === 'runner' || e.target.name.startsWith('model_'))) render(); });
    load();
    setInterval(load, 5 * 60 * 1000);
  })();

  // ---- agent picker
  // Agent selector for the API: "claude", or "claude:opus" when a non-default model is picked for that agent.
  function selectedRunner() {
    const checked = document.querySelector('input[name="runner"]:checked');
    if (!checked) return '';
    const model = document.querySelector('input[name="model_' + checked.value + '"]:checked');
    return model && model.value && model.value !== 'default' ? checked.value + ':' + model.value : checked.value;
  }
  document.querySelectorAll('.segmented').forEach((group) => {
    group.addEventListener('change', () => {
      group.querySelectorAll('.seg').forEach((seg) => seg.classList.toggle('checked', seg.querySelector('input').checked));
    });
  });
  // The chosen agent and its model are remembered in this browser (localStorage) and restored on every page instead
  // of the first option. Only the model picker of the selected agent is shown.
  (function rememberRunner() {
    const radios = document.querySelectorAll('input[name="runner"]');
    if (!radios.length) return;
    const load = (key) => { try { return localStorage.getItem(key) || ''; } catch (e) { return ''; } };
    const save = (key, value) => { try { localStorage.setItem(key, value); } catch (e) { /* ignore */ } };
    const syncChecked = (inputs) => inputs.forEach((r) => r.closest('.seg') && r.closest('.seg').classList.toggle('checked', r.checked));
    const showModels = () => {
      const current = document.querySelector('input[name="runner"]:checked');
      document.querySelectorAll('.model-picker').forEach((p) => { p.hidden = !current || p.dataset.runner !== current.value; });
    };
    const savedRunner = load('runner');
    radios.forEach((r) => {
      if (savedRunner && r.value === savedRunner) r.checked = true;
      r.addEventListener('change', () => { save('runner', r.value); showModels(); });
    });
    syncChecked(radios);
    document.querySelectorAll('.model-picker').forEach((picker) => {
      const inputs = picker.querySelectorAll('input[type="radio"]');
      const saved = load('model:' + picker.dataset.runner);
      inputs.forEach((m) => {
        if (saved && m.value === saved) m.checked = true;
        m.addEventListener('change', () => save('model:' + picker.dataset.runner, m.value));
      });
      syncChecked(inputs);
    });
    showModels();
  })();

  // ---- overflow menus: close on outside click / Escape
  document.addEventListener('click', (event) => {
    document.querySelectorAll('details.menu[open]').forEach((menu) => {
      if (!menu.contains(event.target)) menu.removeAttribute('open');
    });
  });
  document.addEventListener('keydown', (event) => {
    if (event.key === 'Escape') document.querySelectorAll('details.menu[open]').forEach((m) => m.removeAttribute('open'));
  });

  // ---- actions
  window.addRef = async function (event, url) {
    event.preventDefault();
    const input = event.target.querySelector('input[name="ref"]');
    const data = await call('POST', url, { url: input.value }, event.submitter);
    if (data && data.redirect) go(data.redirect);
    return false;
  };

  const startedLabels = {
    quick: 'Быстрое ревью поставлено в очередь', full: 'Полное ревью поставлено в очередь', verify: 'Проверка изменений поставлена в очередь',
    fix: 'Исправление замечаний запущено, создаю workspace', plan: 'Исследование поставлено в очередь', implement: 'Решение задачи запущено, создаю workspace',
    verify_finding: 'Проверка замечания поставлена в очередь', thread_check: 'Исследование треда поставлено в очередь', stand: 'Проверка на стенде запущена, создаю workspace',
    ci_analyze: 'Разбор CI поставлен в очередь', ci_fix: 'Исправление CI запущено, создаю workspace',
    fix_findings: 'Исправление выбранных замечаний запущено, создаю workspace',
  };
  // Start a run and stay on the current page: the row/page shows the new state, several runs can be
  // started from a list one after another. The run page is one click away («Открыть прогресс»).
  // Context picker (MR / task pages): which agent session the run starts in. Empty = new chat.
  function selectedContext(kind) {
    const select = document.getElementById('context');
    if (!select || !select.value) return { ok: true, value: '' };
    const option = select.options[select.selectedIndex];
    const kinds = (option.dataset.kinds || '').split(/\s+/).filter(Boolean);
    if (kinds.length && !kinds.includes(kind)) {
      flash('Выбранная сессия относится к другому действию. Выберите «Новый чат» или сессию для этого действия.', false);
      return { ok: false };
    }
    return { ok: true, value: select.value };
  }
  // The state of a started run, shown before the server confirms it: the row (or the object's status block)
  // says «В очереди» from the moment of the click, the rest of the row's actions are locked so the same run
  // is not started twice, and everything goes back as it was if the server refuses the run.
  const queuedChip = '<span class="state state-info"><span class="dot-pulse"></span> В очереди</span>';
  function paintQueued(button) {
    const row = button.closest('tr');
    const box = row ? row.querySelector('[data-ai-state]') : document.querySelector('[data-ai-state]'); // in a list only this row's own state
    const locked = [];
    if (row) {
      row.classList.add('pending');
      row.querySelectorAll('button:not(:disabled)').forEach((other) => { if (other !== button) { other.disabled = true; locked.push(other); } });
    } else {
      // An object page (MR, task): every other start button waits too, so a second click does not start a duplicate.
      document.querySelectorAll('button[onclick*="startRun("]:not(:disabled)').forEach((other) => { if (other !== button) { other.disabled = true; locked.push(other); } });
    }
    const before = box ? box.innerHTML : '';
    const beforeState = row ? row.dataset.ai : '';
    if (box) box.innerHTML = queuedChip;
    if (row) row.dataset.ai = 'queued';
    return () => {
      if (box) box.innerHTML = before;
      if (row) { row.classList.remove('pending'); row.dataset.ai = beforeState; }
      locked.forEach((other) => { other.disabled = false; });
    };
  }
  window.startRun = async function (url, kind, button, extra) {
    const context = selectedContext(kind);
    if (!context.ok) return;
    const restore = paintQueued(button);
    hold(button);
    const body = Object.assign({ kind, runner: selectedRunner(), continue_run: context.value }, extra || {});
    const focus = document.getElementById('review-focus');
    if (focus && ['quick', 'full', 'verify'].includes(kind)) body.focus = focus.value;
    const data = await call('POST', url, body, button);
    if (data && data.redirect) { flash(startedLabels[kind] || 'Запуск поставлен в очередь', true); setTimeout(reload, 500); return; }
    restore();
    release(button);
  };

  // ---- Text saved as you type (debounced) and on leaving the field: «На что обратить внимание» of an MR and
  // «Указания агенту» of a task.
  function autosave(boxId, stateId, url, field) {
    const box = document.getElementById(boxId);
    if (!box) return;
    const state = document.getElementById(stateId);
    let timer = null;
    const save = async () => {
      clearTimeout(timer);
      if (box.value.trim() === (box.dataset.saved || '').trim()) return;
      if (state) state.textContent = 'сохраняю…';
      const data = await call('POST', url(box), { [field]: box.value });
      if (data) { box.dataset.saved = box.value.trim(); if (state) state.textContent = box.value.trim() ? 'сохранено' : 'очищено'; }
      else if (state) state.textContent = 'не сохранено';
    };
    box.addEventListener('input', () => { if (state) state.textContent = 'изменено'; clearTimeout(timer); timer = setTimeout(save, 1200); });
    box.addEventListener('blur', save);
  }
  autosave('review-focus', 'focus-state', (box) => `/api/mrs/${box.dataset.mr}/focus`, 'focus');
  autosave('notes', 'notes-state', (box) => `/api/issues/${box.dataset.issue}/notes`, 'notes');
  const dirty = (id) => { const box = document.getElementById(id); return !!box && box.dataset.saved !== undefined && box.value.trim() !== (box.dataset.saved || '').trim(); };
  const focusDirty = () => dirty('review-focus') || dirty('notes');
  // Something typed or picked in a form and not sent yet: a page that refreshes itself would throw it away.
  const unsent = () => Array.from(document.querySelectorAll('form textarea, form input[type=text], .questions input[type=radio]'))
    .some((el) => el.offsetParent && (el.type === 'radio' ? el.checked !== el.defaultChecked : el.value !== el.defaultValue));
  let refreshBanner = null;
  function showRefreshBanner(text) {
    if (refreshBanner) return;
    refreshBanner = document.createElement('button');
    refreshBanner.className = 'refresh-banner';
    refreshBanner.textContent = text;
    refreshBanner.addEventListener('click', () => reload());
    document.body.appendChild(refreshBanner);
  }
  // Reload by itself — unless there is unsent text: then a banner says that the page is out of date.
  window.reloadUnlessTyping = function () {
    if (!focusDirty() && !unsent()) { reload(); return true; }
    showRefreshBanner('Состояние изменилось. Обновить страницу? Набранный текст пропадёт');
    return false;
  };

  // ---- findings: «Отправить в GitLab» with the edited text
  window.postFinding = async function (id, button, draft) {
    const area = document.querySelector(`textarea[data-post-finding="${id}"]`);
    if (!area || !area.value.trim()) { flash('Пустой комментарий', false); return; }
    hold(button);
    const data = await call('POST', `/api/findings/${id}/gitlab`, { body: area.value, draft: !!draft }, button);
    if (!data) { release(button); return; }
    if (data.draft) flash(data.on_line ? 'Черновик добавлен на строку в diff MR — опубликуйте ревью в GitLab' : 'Черновик добавлен в MR (строка вне diff — общим) — опубликуйте ревью в GitLab', true);
    else flash(data.on_line ? 'Комментарий добавлен на строку в diff MR' : 'Комментарий добавлен в MR (строка вне diff — общим комментарием)', true);
    area.dataset.sent = '1';
    setTimeout(reload, 900);
  };

  // «Отправить все» and «Отправить» of the picked ones: the findings not in GitLab yet, one after another, each with the
  // text of its editor. Stops at the first failure and keeps the page (and the edits); a repeated click sends the rest.
  window.postAllFindings = (button, draft) => sendFindings(button.dataset.findings.split(','), draft);
  window.postSelected = function (draft) {
    const ids = picks().findings;
    if (!ids.length) { flash('Выберите замечания AI: треды уже в GitLab', false); return; }
    // A finding the agent already fixed waits for the re-check, as in «Отправить все».
    return sendFindings(ids.filter((id) => !document.querySelector(`input.pick[data-finding="${id}"][data-fixed]`)), draft, ids.length);
  };
  async function sendFindings(ids, draft, picked) {
    const areas = ids
      .map((id) => document.querySelector(`textarea[data-post-finding="${id}"]`))
      .filter((area) => area && !area.dataset.sent);
    if (!areas.length) { flash(picked ? 'Отправлять нечего: выбранные замечания уже в GitLab или исправлены агентом' : 'Все замечания уже отправлены', false); return; }
    const skipped = picked > areas.length ? `\nПропущу уже отправленные и исправленные агентом: ${picked - areas.length}.` : '';
    if (areas.some((area) => !area.value.trim())) { flash('У одного из замечаний пустой текст комментария', false); return; }
    if (!confirm((draft ? `Добавить черновиками в ваше ревью в GitLab замечаний: ${areas.length}?` : `Отправить в MR замечаний: ${areas.length}? Их увидят все участники.`) + skipped)) return;
    const buttons = Array.from(document.querySelectorAll('button[data-findings], #pick-bar button'));
    buttons.forEach(hold);
    let sent = 0;
    for (const area of areas) {
      flash(`Отправляю ${sent + 1} из ${areas.length}…`, true);
      const data = await call('POST', `/api/findings/${area.dataset.postFinding}/gitlab`, { body: area.value, draft: !!draft, only_open: true }, null);
      if (!data) {
        const reason = document.getElementById('toast').textContent;
        flash(`Отправлено ${sent} из ${areas.length}. Ошибка: ${reason}`, false);
        buttons.forEach(release);
        return;
      }
      area.dataset.sent = '1';
      sent++;
    }
    flash(draft ? `Черновиков добавлено: ${sent}. Опубликуйте ревью в GitLab` : `Отправлено замечаний: ${sent}`, true);
    if (picked) clearPicks();
    setTimeout(reload, 900);
  }

  // Threads: «Исследовать» with the developer's note; the suggested reply goes into the reply editor (not sent).
  window.investigateThread = function (mrID, threadID, button) {
    const area = document.querySelector(`textarea[data-investigate-thread="${threadID}"]`);
    return startRun(`/api/mrs/${mrID}/runs`, 'thread_check', button, { thread: String(threadID), notes: area ? area.value : '' });
  };
  window.useThreadReply = function (threadID, button) {
    const area = document.querySelector(`textarea[data-reply-thread="${threadID}"]`);
    if (!area) return;
    area.value = button.dataset.replyText || '';
    const box = area.closest('details');
    if (box) box.open = true;
    area.focus();
  };

  // Local tasks: create one and open it; edit its title and description.
  window.newTask = async function (event) {
    event.preventDefault();
    const f = event.target;
    const start = event.submitter && event.submitter.value === '1';
    const data = await call('POST', '/api/issues/local', { project: f.project ? f.project.value : '', text: f.text.value, start: start ? '1' : '', skip_test: f.stand && !f.stand.checked ? '1' : '', important: f.important.checked ? '1' : '', runner: selectedRunner() }, event.submitter);
    if (data) { if (data.warning) flash(data.warning, false); go(data.redirect); }
    return false;
  };

  // The process of a task (docs/WORKFLOW.md): start it with the choices of the task page, act on it, send it text.
  window.startProcess = async function (id, button, extra) {
    const value = (el) => { const e = document.getElementById(el); return e ? e.value : ''; };
    const stand = document.getElementById('with-stand');
    const body = Object.assign({ action: 'start', runner: selectedRunner(), notes: value('notes'), branch: value('branch'), skip_test: stand && !stand.checked ? '1' : '' }, extra || {});
    const data = await call('POST', `/api/issues/${id}/workflow`, body, button);
    if (data) { flash('Процесс запущен: этапы пойдут сами', true); if (location.pathname.endsWith('/issue/' + id)) setTimeout(reload, 400); else go(data.redirect); }
  };
  window.processAction = async function (id, action, button, extra, question) {
    if (question && !confirm(question)) return;
    const data = await call('POST', `/api/issues/${id}/workflow`, Object.assign({ action }, extra || {}), button);
    if (data) setTimeout(reload, 400);
  };
  window.processForm = async function (event, id, action) {
    event.preventDefault();
    const f = event.target;
    const data = await call('POST', `/api/issues/${id}/workflow`, { action, text: f.text.value, from: f.from ? f.from.value : '' }, event.submitter);
    if (data) { f.reset(); reload(); }
    return false;
  };
  window.editTask = async function (event, id) {
    event.preventDefault();
    const f = event.target;
    const data = await call('POST', `/api/issues/${id}/edit`, { title: f.title.value, description: f.description.value }, f.querySelector('button[type=submit]'));
    if (data) reload();
    return false;
  };

  // Approve: the confirmation says what exactly is being approved and what is still open.
  window.approveMR = async function (button) {
    const d = button.dataset;
    const lines = [`Одобрить !${d.iid} в GitLab на коммите ${d.sha.slice(0, 8)}?`];
    if (Number(d.unresolved) > 0) lines.push(`• нерешённых обсуждений: ${d.unresolved}`);
    if (d.ai === 'never') lines.push('• AI-ревью не запускалось');
    else if (d.ai === 'stale') lines.push('• после AI-ревью появились новые коммиты');
    if (Number(d.major) > 0) lines.push(`• открытых серьёзных замечаний AI: ${d.major}`);
    if (!confirm(lines.join('\n'))) return;
    const data = await call('POST', `/api/mrs/${d.mr}/approve`, { sha: d.sha }, button);
    if (data) { flash('MR одобрен', true); setTimeout(reload, 600); }
  };

  // Threads: reply (optionally resolving), resolve / reopen, preview of the reply as it will read.
  window.replyThread = async function (id, button, resolve) {
    const area = document.querySelector(`textarea[data-reply-thread="${id}"]`);
    if (!area || !area.value.trim()) { flash('Пустой ответ', false); return; }
    hold(button);
    const data = await call('POST', `/api/threads/${id}/reply`, { body: area.value, resolve: resolve ? '1' : '0' }, button);
    if (!data) { release(button); setTimeout(reload, 2500); return; } // a reply may have gone out even when the resolve failed
    flash(resolve ? 'Ответ отправлен, тред закрыт' : 'Ответ отправлен', true);
    area.defaultValue = area.value;
    area.blur();
    const box = area.closest('details'); if (box) box.removeAttribute('open');
    setTimeout(reload, 700);
  };
  window.resolveThread = async function (id, button, resolved) {
    const data = await call('POST', `/api/threads/${id}/resolve`, { resolved: resolved ? '1' : '0' }, button);
    if (data) { flash(resolved ? 'Тред закрыт' : 'Тред открыт снова', true); setTimeout(reload, 700); }
  };
  window.previewReply = async function (button) {
    const body = button.closest('.gl-post-body');
    const area = body.querySelector('textarea');
    const view = body.querySelector('.reply-preview');
    if (!view.hidden) { view.hidden = true; area.hidden = false; button.textContent = 'Превью'; area.focus(); return; }
    const data = await call('POST', '/api/markdown', { text: area.value }, null);
    if (!data) return;
    view.innerHTML = data.html || '<span class="muted">пусто</span>';
    view.hidden = false; area.hidden = true; button.textContent = 'Редактировать';
  };

  // «Отмена»: closes the editor and puts the original text back (an edit is dropped, like closing a dialog).
  window.cancelPost = function (button) {
    const box = button.closest('details.gl-post');
    if (!box) return;
    const area = box.querySelector('textarea');
    if (area && area.value !== area.defaultValue && !confirm('Отменить отправку? Правки текста пропадут.')) return;
    if (area) { area.value = area.defaultValue; area.hidden = false; }
    const view = box.querySelector('.reply-preview'); if (view) view.hidden = true;
    box.removeAttribute('open');
  };
  // Opening the editor puts the cursor into the text.
  document.querySelectorAll('details.gl-post').forEach((box) => box.addEventListener('toggle', () => {
    if (box.open) { const area = box.querySelector('textarea'); if (area) area.focus({ preventScroll: true }); }
  }));

  // ---- findings: the code around each finding (lines the MR changed are marked), loaded after the page
  const loadCode = (function () {
    const esc = (t) => String(t).replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;');
    const render = (box, code) => {
      if (!code || !code.Lines || !code.Lines.length) return;
      const rows = code.Lines.map((l) => `<div class="cl${l.Added ? ' add' : ''}${l.Target ? ' target' : ''}"><span class="ln">${l.N}</span><span class="mk">${l.Added ? '+' : ' '}</span><span class="tx">${esc(l.Text) || ' '}</span></div>`).join('');
      const head = `<div class="snippet-head small muted"><span class="mono">${esc(code.File)}${code.Line ? ':' + code.Line : ''}</span> · коммит <span class="mono">${esc((code.SHA || '').slice(0, 8))}</span>` +
        (code.InDiff ? ' · строка в изменениях MR' : (code.Line && !code.Note ? ' · строка вне изменений MR' : '')) + (code.Note ? ' · ' + esc(code.Note) : '') + '</div>';
      box.innerHTML = head + `<div class="snippet mono">${rows}</div>`;
      box.hidden = false;
      const target = box.querySelector('.cl.target');
      const scroller = box.querySelector('.snippet');
      if (target && scroller) scroller.scrollTop = Math.max(0, target.offsetTop - scroller.clientHeight / 2);
    };
    // Loads the excerpts of the given boxes, three at a time. A box is loaded once.
    return function (boxes) {
      boxes = boxes.filter((box) => !box.dataset.loaded);
      boxes.forEach((box) => { box.dataset.loaded = '1'; });
      let next = 0;
      const worker = async () => {
        while (next < boxes.length) {
          const box = boxes[next++];
          const url = box.dataset.findingCode ? `/api/findings/${box.dataset.findingCode}/code` : `/api/threads/${box.dataset.threadCode}/code`;
          try {
            const res = await fetch(url);
            const data = await res.json();
            if (res.ok && data.ok !== false) render(box, data.code);
            else { box.innerHTML = `<div class="small muted">код недоступен: ${esc(data.error || res.statusText)}</div>`; box.hidden = false; }
          } catch (e) { /* server restarting */ }
        }
      };
      for (let i = 0; i < 3; i++) worker();
    };
  })();
  loadCode(Array.from(document.querySelectorAll('[data-finding-code]')));

  // ---- MR page tabs: «Ревью и действия» / «Обсуждения». The tab lives in the hash, so a reload keeps it and links
  // like #discussions or #thread-12 open the right one. Opening «Обсуждения» reads the threads from GitLab.
  window.syncThreads = async function (mrId, button, byHand) {
    let data = null;
    if (byHand) {
      data = await call('POST', `/api/mrs/${mrId}/threads/sync`, {}, button);
    } else {
      // Opening the tab: GitLab being away is not news worth a red message, the stored threads stay on screen.
      try { const res = await fetch(`/api/mrs/${mrId}/threads/sync`, { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: '{}' }); if (res.ok) data = await res.json(); } catch (e) { /* offline */ }
    }
    if (!data || data.ok === false) return;
    if (data.changed) { reload(); return; }
    const label = document.getElementById('threads-sync');
    if (label) label.textContent = 'прочитаны только что';
    if (byHand) flash('Обсуждения актуальны', true);
  };
  (function pageTabs() {
    const nav = document.querySelector('[data-page-tabs]');
    if (!nav) return;
    const panes = Array.from(document.querySelectorAll('[data-pane]'));
    let synced = false;
    // A long comment (a bot's review, a pasted log) is folded so that the thread list stays a list.
    const foldLong = (root) => root.querySelectorAll('.note-body:not([data-measured])').forEach((body) => {
      if (!body.offsetParent) return; // not on screen yet: measured when its tab or group opens
      body.dataset.measured = '1';
      if (body.scrollHeight < 320) return;
      body.classList.add('long');
      const more = document.createElement('button');
      more.className = 'btn btn-sm btn-link note-more';
      more.textContent = 'Показать полностью';
      more.addEventListener('click', () => {
        const folded = body.classList.toggle('long');
        more.textContent = folded ? 'Показать полностью' : 'Свернуть';
      });
      body.after(more);
    });
    const paneOf = (hash) => (hash === '#discussions' || hash.startsWith('#thread-')) ? 'discussions'
      : (hash === '#changes' || hash.startsWith('#file-')) ? 'changes' : 'review';
    // «Изменения»: the file list of the chosen mode is loaded when the tab opens, each file's diff when the file
    // comes into view or is unfolded.
    const diffRoot = document.getElementById('diff-root');
    let diffMode = null;
    const loadFile = async (file) => {
      if (file.dataset.loaded || !file.open) return;
      file.dataset.loaded = '1';
      const box = file.querySelector('[data-diff-body]');
      try {
        const res = await fetch(`/api/mrs/${diffRoot.dataset.mr}/diff/${file.dataset.diffFile}?mode=${diffMode}`);
        box.innerHTML = await res.text();
      } catch (e) { delete file.dataset.loaded; box.innerHTML = '<p class="muted">не удалось загрузить — откройте файл ещё раз</p>'; }
    };
    const watcher = ('IntersectionObserver' in window) ? new IntersectionObserver((entries) => entries.forEach((en) => { if (en.isIntersecting) loadFile(en.target); }), { rootMargin: '600px 0px' }) : null;
    const loadDiff = async (mode, then) => {
      diffMode = mode;
      try { sessionStorage.setItem('diff-mode-' + diffRoot.dataset.mr, mode); } catch (e) { /* private mode */ }
      diffRoot.classList.add('loading');
      try {
        const res = await fetch(`/api/mrs/${diffRoot.dataset.mr}/diff?mode=${mode}`);
        diffRoot.innerHTML = await res.text();
      } catch (e) { diffRoot.innerHTML = '<p class="muted">не удалось загрузить изменения</p>'; }
      diffRoot.classList.remove('loading');
      diffRoot.querySelectorAll('[data-diff-mode]').forEach((b) => b.addEventListener('click', () => { if (b.getAttribute('aria-disabled') !== 'true' && b.dataset.diffMode !== diffMode) loadDiff(b.dataset.diffMode); }));
      diffRoot.querySelectorAll('details.diff-file').forEach((f) => {
        // A <details> inserted already open gets a «toggle» event too: only a file the developer unfolds by hand
        // is loaded from it, the open ones load as they come near the screen.
        f.dataset.wasOpen = f.open ? '1' : '0';
        f.addEventListener('toggle', () => {
          if (f.open && f.dataset.wasOpen === '0') loadFile(f);
          f.dataset.wasOpen = f.open ? '1' : '0';
        });
        if (watcher) watcher.observe(f); else loadFile(f);
      });
      if (then) then();
    };
    const openChanges = (hash) => {
      const jump = () => {
        if (!hash.startsWith('#file-')) return;
        const f = document.getElementById(hash.slice(1));
        if (f) { f.open = true; loadFile(f); f.scrollIntoView({ block: 'start' }); }
      };
      if (diffMode) { jump(); return; }
      let saved = 'all';
      try { saved = sessionStorage.getItem('diff-mode-' + diffRoot.dataset.mr) || 'all'; } catch (e) { /* private mode */ }
      loadDiff(saved, jump);
    };
    const show = (hash, scroll) => {
      const name = paneOf(hash);
      panes.forEach((p) => { p.hidden = p.dataset.pane !== name; });
      nav.querySelectorAll('a').forEach((a) => a.classList.toggle('active', a.dataset.tab === name));
      if (name === 'discussions') {
        loadCode(Array.from(document.querySelectorAll('[data-thread-code]')).filter((box) => !box.closest('details:not([open])')));
        foldLong(document);
        if (!synced) { synced = true; syncThreads(nav.querySelector('[data-tab="discussions"]').dataset.mr, null, false); }
      }
      if (name === 'changes' && diffRoot) { openChanges(hash); return; }
      if (scroll && hash.length > 1 && hash !== '#discussions') {
        const target = document.getElementById(hash.slice(1));
        if (target && target.tagName !== 'NAV') {
          const group = target.closest('details');
          if (group) group.open = true;
          target.scrollIntoView({ block: 'start' });
        }
      }
    };
    nav.querySelectorAll('a').forEach((a) => a.addEventListener('click', (e) => {
      e.preventDefault();
      history.replaceState(null, '', a.dataset.tab === 'review' ? location.pathname + location.search : '#' + a.dataset.tab);
      show(a.dataset.tab === 'review' ? '' : '#' + a.dataset.tab, false);
    }));
    window.addEventListener('hashchange', () => show(location.hash, true));
    document.querySelectorAll('details.threads-group').forEach((g) => g.addEventListener('toggle', () => {
      if (g.open) { loadCode(Array.from(g.querySelectorAll('[data-thread-code]'))); foldLong(g); }
    }));
    show(location.hash, true);
  })();

  // ---- live refresh: the server syncs GitLab in the background; a page reloads itself once what it shows changed,
  // but never under the developer's hands (typing, an open menu or editor, selected text, picked rows).
  (function liveRefresh() {
    const body = document.body;
    if (!body.dataset.autorefresh) return;
    const initial = body.dataset.version;
    const query = body.dataset.scope ? `?scope=${body.dataset.scope}&id=${body.dataset.scopeId}` : '';
    const busyNow = () => {
      const el = document.activeElement;
      if (el && (el.tagName === 'TEXTAREA' || el.tagName === 'SELECT' || (el.tagName === 'INPUT' && el.type !== 'checkbox'))) return true;
      if (document.querySelector('details.menu[open], details.gl-post[open], .pick:checked, button.busy')) return true;
      if (focusDirty() || unsent()) return true;
      const sel = window.getSelection && window.getSelection();
      return !!(sel && String(sel).trim());
    };
    const showBanner = () => showRefreshBanner('Данные обновились — обновить страницу');
    let changed = false;
    const tick = async () => {
      if (!changed && !document.hidden) {
        try {
          const data = await (await fetch('/api/version' + query)).json();
          drawSyncChip(data);
          if (data.version && data.version !== initial) changed = true;
        } catch (e) { /* server restarting */ }
      }
      if (changed) {
        if (!busyNow() && !document.hidden) { reload(); return; }
        showBanner();
      }
      setTimeout(tick, changed ? 3000 : 15000);
    };
    setTimeout(tick, 15000);
  })();

  // ---- list filters: text input (input[data-filter="#table"]) plus facet chips (.filters[data-filter-target="#table"]).
  // Rows carry data-<facet> attributes (space separated values); a chip's data-value may list several values.
  // A group's data-default applies until the developer picks something in it (an empty choice is a choice: «все»).
  // Facets persist per page in localStorage (survive restarts); the text query lives in sessionStorage (per tab).
  document.querySelectorAll('table.list[id]').forEach((table) => {
    const selector = '#' + table.id;
    const input = document.querySelector(`input[data-filter="${selector}"]`);
    const box = document.querySelector(`.filters[data-filter-target="${selector}"]`);
    if (!input && !box) return;
    const key = 'filters:' + location.pathname;
    let state = {};
    try { state = JSON.parse(localStorage.getItem(key) || '{}') || {}; } catch (e) { state = {}; }
    const rows = () => Array.from(table.querySelectorAll('tbody tr'));
    const emptyNote = table.parentElement.querySelector('.filter-empty');
    const defaults = {};
    if (box) box.querySelectorAll('.fgroup[data-default]').forEach((group) => { defaults[group.dataset.facet] = [group.dataset.default]; });
    const selectedIn = (facet) => (Array.isArray(state[facet]) ? state[facet] : defaults[facet] || []);
    const facets = () => Object.keys(Object.assign({}, defaults, state));
    const facetsActive = () => facets().some((facet) => selectedIn(facet).length);
    const facetsChanged = () => facets().some((facet) => selectedIn(facet).join() !== (defaults[facet] || []).join());
    const matches = (row) => facets().every((facet) => {
      const want = selectedIn(facet);
      if (!want.length) return true;
      const have = (row.dataset[facet] || '').split(/\s+/).filter(Boolean);
      return want.some((value) => String(value).split(/\s+/).some((v) => have.includes(v)));
    });
    const apply = () => {
      const q = input ? input.value.trim().toLowerCase() : '';
      let shown = 0;
      rows().forEach((row) => {
        const hit = matches(row) && (!q || row.textContent.toLowerCase().includes(q));
        row.hidden = !hit;
        if (hit) shown++;
      });
      if (box) {
        const counter = box.querySelector('[data-filter-count]');
        if (counter) counter.textContent = (q || facetsActive()) ? `${shown} из ${rows().length}` : '';
        const reset = box.querySelector('[data-reset]');
        if (reset) reset.hidden = !facetsChanged();
        box.querySelectorAll('.fgroup').forEach((group) => {
          const selected = selectedIn(group.dataset.facet);
          group.querySelectorAll('.fchip').forEach((chip) => chip.classList.toggle('on', selected.includes(chip.dataset.value)));
        });
      }
      if (emptyNote) emptyNote.hidden = shown > 0 || !rows().length;
    };
    const save = () => { try { localStorage.setItem(key, JSON.stringify(state)); } catch (e) { /* ignore */ } };
    const reset = () => { state = {}; save(); apply(); };
    const showAll = () => { state = {}; Object.keys(defaults).forEach((facet) => { state[facet] = []; }); save(); apply(); };
    if (box) {
      box.querySelectorAll('.fgroup').forEach((group) => {
        const facet = group.dataset.facet;
        const multi = group.dataset.multi === '1';
        group.querySelectorAll('.fchip').forEach((chip) => chip.addEventListener('click', () => {
          const value = chip.dataset.value;
          const selected = selectedIn(facet);
          if (selected.includes(value)) state[facet] = selected.filter((v) => v !== value);
          else state[facet] = multi ? selected.concat([value]) : [value];
          save();
          apply();
        }));
      });
      const resetButton = box.querySelector('[data-reset]');
      if (resetButton) resetButton.addEventListener('click', reset);
    }
    if (emptyNote) emptyNote.querySelectorAll('[data-reset-link]').forEach((a) => a.addEventListener('click', (event) => { event.preventDefault(); if (input) { input.value = ''; try { sessionStorage.removeItem('filter:' + location.pathname); } catch (e) { /* ignore */ } } showAll(); }));
    if (input) {
      try { const saved = sessionStorage.getItem('filter:' + location.pathname); if (saved) input.value = saved; } catch (e) { /* ignore */ }
      input.addEventListener('input', () => { try { sessionStorage.setItem('filter:' + location.pathname, input.value); } catch (e) { /* ignore */ } apply(); });
    }
    apply();
  });

  // ---- technical log: light syntax colouring by line prefix
  const logClasses = [
    [/^\[tool\]/, 'l-tool'], [/^\[permission\?\]/, 'l-ask'], [/^\[permission\]/, 'l-perm'], [/^\[denied\]/, 'l-denied'],
    [/^\[init\]/, 'l-init'], [/^\[\d{4}-\d\d-\d\dT/, 'l-time'], [/^\$ /, 'l-cmd'], [/^--- /, 'l-sep'],
  ];
  function formatLog(text) {
    return text.split('\n').map((line) => {
      const safe = line.replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;');
      const cls = (logClasses.find(([re]) => re.test(line)) || [])[1];
      return cls ? `<span class="${cls}">${safe}</span>` : safe;
    }).join('\n');
  }
  document.querySelectorAll('pre.log[data-format="log"]').forEach((pre) => { pre.innerHTML = formatLog(pre.textContent); pre.scrollTop = pre.scrollHeight; });

  window.ask = async function (event, runId) {
    event.preventDefault();
    const area = document.getElementById('question');
    const chat = document.getElementById('chat');
    const question = area.value.trim();
    if (!question) return false;
    const pending = document.createElement('div');
    pending.className = 'msg msg-user';
    pending.innerHTML = '<div class="msg-role">вы</div><div class="prewrap"></div>';
    pending.querySelector('.prewrap').textContent = question;
    chat.appendChild(pending);
    const waiting = document.createElement('div');
    waiting.className = 'msg msg-assistant';
    waiting.innerHTML = '<div class="msg-role"><span class="spinner"></span> агент отвечает в той же сессии…</div>';
    chat.appendChild(waiting);
    area.value = '';
    // The question runs as a queued run of its own; the page follows it and shows the answer when it is done.
    const data = await call('POST', `/api/runs/${runId}/ask`, { question }, event.submitter);
    if (data) { setTimeout(reload, 300); } else { waiting.remove(); pending.remove(); area.value = question; }
    return false;
  };

  // Selection of findings/discussions on the MR page → «Исправить выбранные».
  function picks() {
    const findings = Array.from(document.querySelectorAll('input.pick[data-finding]:checked')).map((el) => el.dataset.finding);
    const discussions = Array.from(document.querySelectorAll('input.pick[data-discussion]:checked')).map((el) => el.dataset.discussion);
    const threads = Array.from(document.querySelectorAll('input.pick[data-thread]:checked')).map((el) => el.dataset.thread);
    return { findings, discussions, threads };
  }
  function refreshPickBar() {
    const bar = document.getElementById('pick-bar');
    if (!bar) return;
    const p = picks();
    const n = p.findings.length + p.discussions.length + p.threads.length;
    bar.hidden = n === 0;
    const count = document.getElementById('pick-count');
    if (count) count.textContent = String(n);
  }
  document.querySelectorAll('input.pick').forEach((el) => el.addEventListener('change', refreshPickBar));
  document.querySelectorAll('input.pick-all').forEach((all) => all.addEventListener('change', () => {
    const attr = all.dataset.kind === 'finding' ? 'data-finding' : 'data-discussion';
    document.querySelectorAll(`input.pick[${attr}]`).forEach((el) => { el.checked = all.checked; });
    refreshPickBar();
  }));
  window.clearPicks = function () {
    document.querySelectorAll('input.pick, input.pick-all').forEach((el) => { el.checked = false; });
    refreshPickBar();
  };
  // Bulk triage: one decision for every picked finding (threads are not findings and stay as they are).
  window.bulkFindings = async function (mrId, status, button) {
    const p = picks();
    if (!p.findings.length) { flash('Выберите замечания AI: к тредам это решение не относится', false); return; }
    const data = await call('POST', `/api/mrs/${mrId}/findings/status`, { ids: p.findings.join(','), status }, button);
    if (data) { flash(`Отмечено замечаний: ${p.findings.length}`, true); clearPicks(); setTimeout(reload, 500); }
  };
  window.fixSelected = function (mrId, button) {
    const p = picks();
    // A finding the agent already fixed waits for the re-check: it can be triaged, not fixed again.
    p.findings = p.findings.filter((id) => !document.querySelector(`input.pick[data-finding="${id}"][data-fixed]`));
    if (!p.findings.length && !p.threads.length && !p.discussions.length) { flash('Выбранные замечания агент уже исправил: их подтвердит перепроверка', false); return; }
    const notes = (document.getElementById('pick-notes') || {}).value || '';
    return startRun(`/api/mrs/${mrId}/runs`, 'fix_findings', button, { findings: p.findings.join(','), discussions: p.discussions.join(','), threads: p.threads.join(','), notes });
  };

  // «Довести до MR»: create the merge request from the prefilled form on the run page.
  window.createMRForm = async function (event, runId) {
    event.preventDefault();
    const form = event.target;
    if (!confirm('Создать MR в GitLab из ветки workspace?')) return false;
    const data = await call('POST', `/api/runs/${runId}/mr`, { title: form.title.value, description: form.description.value }, event.submitter);
    if (data && data.url) { flash('MR создан: ' + data.url, true); window.open(data.url, '_blank'); }
    return false;
  };

  // «Push и draft MR»: one confirmation that says what goes out, then push + the draft MR.
  window.shipForm = async function (event, runId) {
    event.preventDefault();
    const form = event.target;
    const d = form.dataset;
    const what = d.existing ? `Запушить ${d.count} коммит(ов) ветки ${d.branch} в origin — они появятся в MR !${d.existing}?`
      : `Запушить ${d.count} коммит(ов) ветки ${d.branch} в origin и создать draft MR «${form.title.value}»?`;
    if (!confirm(what)) return false;
    const data = await call('POST', `/api/runs/${runId}/ship`, { title: form.title ? form.title.value : '', description: form.description ? form.description.value : '' }, event.submitter);
    if (data && data.url) { flash((d.existing ? 'Ветка отправлена: ' : 'Draft MR создан: ') + data.url, true); window.open(data.url, '_blank'); setTimeout(reload, 800); }
    return false;
  };

  window.createMR = async function (runId, button) {
    const title = prompt('Заголовок MR (пусто = по задаче):', '');
    if (title === null) return;
    const description = prompt('Описание MR (пусто = ссылка на задачу):', '');
    if (description === null) return;
    const data = await call('POST', `/api/runs/${runId}/mr`, { title, description }, button);
    if (data && data.url) { flash('MR создан: ' + data.url, true); window.open(data.url, '_blank'); }
  };

  // Answer a permission prompt of a waiting run (allow | allow_always | deny).
  window.decide = async function (approvalId, decision, button) {
    const noteEl = document.getElementById('deny-note-' + approvalId);
    const note = decision === 'deny' && noteEl ? noteEl.value : '';
    const data = await call('POST', `/api/approvals/${approvalId}`, { decision, note }, button);
    if (data) {
      flash(decision === 'deny' ? 'Отклонено, агент продолжает' : 'Разрешено, агент продолжает', true);
      setTimeout(reload, 600);
    }
  };

  // Selected investigation mode on the task page ("" = task plan, "bug" = bug analysis).
  window.planMode = function () {
    const checked = document.querySelector('input[name="plan_mode"]:checked');
    return checked ? checked.value : '';
  };

  // Save the skill override of one action (doctor page): project skill name and/or custom instructions.
  window.saveSkill = async function (event, kind) {
    event.preventDefault();
    const form = event.target;
    const body = { name: form.name.value, custom: form.custom.checked ? '1' : '', text: form.text.value };
    const data = await call('POST', `/api/skills/${kind}`, body, event.submitter);
    if (data) { flash('Настройка сохранена и уже действует', true); setTimeout(reload, 400); }
    return false;
  };

  // Send the developer's answers to the agent's questions; the run continues in the same session.
  window.answerQuestions = async function (event, runId) {
    event.preventDefault();
    const form = event.target;
    const body = {};
    let missing = false;
    form.querySelectorAll('fieldset.question').forEach((box) => {
      const id = box.dataset.question;
      const picked = box.querySelector(`input[name="opt_${id}"]:checked`);
      const free = box.querySelector(`textarea[name="free_${id}"]`).value.trim();
      let answer = picked && picked.value ? picked.value : '';
      if (free) answer = answer ? `${answer} — ${free}` : free;
      if (!answer) { missing = true; box.classList.add('missing'); } else { box.classList.remove('missing'); }
      body[`answer_${id}`] = answer;
    });
    if (missing) { flash('Ответьте на каждый вопрос: вариант или свой текст', false); return false; }
    const data = await call('POST', `/api/runs/${runId}/answers`, body, event.submitter);
    if (data) { flash('Ответы отправлены, агент продолжает', true); setTimeout(reload, 600); }
    return false;
  };

  // Open a terminal window on the dashboard machine for a run (resume = continue the agent session there).
  window.openTerminal = async function (runId, resume, button) {
    const data = await call('POST', `/api/runs/${runId}/terminal`, { resume: resume ? '1' : '' }, button);
    if (data) flash('Терминал открыт: ' + data.command, true);
  };

  window.copyText = async function (text) {
    let ok = false;
    try { await navigator.clipboard.writeText(text); ok = true; } catch (e) {
      // No Clipboard API on plain http from another device (phone, LAN): the old way still works there.
      const area = document.createElement('textarea');
      area.value = text; area.style.position = 'fixed'; area.style.opacity = '0';
      document.body.appendChild(area); area.select();
      try { ok = document.execCommand('copy'); } catch (e2) { /* ignore */ }
      area.remove();
    }
    flash(ok ? 'Скопировано' : 'Не удалось скопировать', ok);
  };

  // ---- tooltips (also for disabled controls wrapped in .disabled-wrap)
  const tooltip = document.getElementById('tooltip');
  if (tooltip) {
    let current = null;
    document.addEventListener('mouseover', (event) => {
      const target = event.target.closest('[data-tip]');
      if (!target || target === current) return;
      current = target;
      tooltip.textContent = target.dataset.tip;
      tooltip.hidden = false;
      const rect = target.getBoundingClientRect();
      tooltip.style.maxWidth = Math.min(360, window.innerWidth - 24) + 'px';
      let left = rect.left;
      if (left + tooltip.offsetWidth > window.innerWidth - 12) left = window.innerWidth - tooltip.offsetWidth - 12;
      let top = rect.bottom + 8;
      if (top + tooltip.offsetHeight > window.innerHeight - 8) top = rect.top - tooltip.offsetHeight - 8;
      tooltip.style.left = Math.max(8, left) + 'px';
      tooltip.style.top = Math.max(8, top) + 'px';
    });
    document.addEventListener('mouseout', (event) => {
      if (current && !current.contains(event.relatedTarget)) { tooltip.hidden = true; current = null; }
    });
  }

  // ---- elapsed timers
  function tickElapsed() {
    document.querySelectorAll('[data-started]').forEach((box) => {
      const el = box.querySelector('.elapsed');
      const started = Date.parse(box.dataset.started);
      if (!el || isNaN(started)) return;
      const sec = Math.max(0, Math.floor((Date.now() - started) / 1000));
      el.textContent = `${Math.floor(sec / 60)}:${String(sec % 60).padStart(2, '0')}`;
    });
  }
  tickElapsed();
  setInterval(tickElapsed, 1000);

  // Render the structural progress (phases) of a run into #timeline from the /api/runs/{id} payload.
  function renderTimeline(phases) {
    const box = document.getElementById('timeline');
    if (!box) return;
    const esc = (s) => String(s).replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;').replace(/"/g, '&quot;');
    box.innerHTML = phases.map((p, i) => (i ? '<span class="tl-arrow">→</span>' : '') +
      `<span class="tl-phase${p.Current ? ' current' : ''}"><span class="glyph">${p.Current ? '●' : '✓'}</span> ${esc(p.Label)} <span class="tl-count">${p.Count}</span>` +
      (p.Current && p.LastDetail ? `<span class="tl-detail mono">${esc(p.LastDetail)}</span>` : '') + '</span>').join('');
  }

  // Live context fill of the run in the facts line: percent when the window is known, else the token count.
  const renderContext = (data) => {
    const el = document.querySelector('[data-context] .ctx-value');
    if (!el || !data.context_tokens) return;
    el.textContent = data.context_pct ? data.context_pct + '%' : formatTokens(data.context_tokens);
  };
  const formatTokens = (n) => n >= 1000000 ? (n / 1000000).toFixed(1).replace(/\.0$/, '') + 'M' : n >= 1000 ? (n / 1000).toFixed(1).replace(/\.0$/, '') + 'k' : String(n);

  // ---- poll active runs; reload when a status changes (finished, or the agent asks for a permission)
  // Between two stages of a process there is no run to follow: look again shortly, the next one is about to start.
  if (document.querySelector('[data-between-stages]')) {
    const again = () => { if (document.hidden || !reloadUnlessTyping()) setTimeout(again, 4000); };
    setTimeout(again, 3000);
  }
  const active = Array.from(document.querySelectorAll('[data-run-status]')).filter((el) => /queued|running|waiting/.test(el.dataset.status));
  if (active.length) {
    const ids = Array.from(new Set(active.map((el) => el.dataset.runStatus)));
    const initial = {};
    active.forEach((el) => { initial[el.dataset.runStatus] = el.dataset.status; });
    const logTail = document.getElementById('log-tail');
    const progressNow = document.getElementById('progress-now');
    const tick = async () => {
      let changed = false;
      for (const id of ids) {
        try {
          const response = await fetch(`/api/runs/${id}`);
          if (!response.ok) continue;
          const data = await response.json();
          if (data.status !== initial[id]) changed = true;
          if (progressNow && ids.length === 1) {
            progressNow.hidden = !data.progress || data.status === 'waiting';
            if (data.progress) progressNow.textContent = 'сейчас: ' + data.progress;
          }
          if (ids.length === 1) renderContext(data);
          if (ids.length === 1 && Array.isArray(data.timeline)) renderTimeline(data.timeline);
        } catch (error) { /* server restarting */ }
      }
      if (changed) {
        if (!reloadUnlessTyping()) setTimeout(tick, 4000); // goes on once the text is sent or cleared
        return;
      }
      if (logTail && ids.length === 1) {
        try {
          const text = await (await fetch(`/run/${ids[0]}/log`)).text();
          logTail.innerHTML = formatLog(text.slice(-12000));
          logTail.scrollTop = logTail.scrollHeight;
        } catch (error) { /* ignore */ }
      }
      setTimeout(tick, 4000);
    };
    setTimeout(tick, 4000);
  }
})();

// A link to a collapsed card (#stand) opens it: the card is a <details> folded by default.
(function openLinkedDetails() {
  const open = () => {
    const el = location.hash && document.getElementById(decodeURIComponent(location.hash.slice(1)));
    if (el && el.tagName === 'DETAILS') { el.open = true; el.scrollIntoView({ block: 'start' }); }
  };
  window.addEventListener('hashchange', open);
  document.addEventListener('click', (event) => {
    const link = event.target.closest && event.target.closest('a[href^="#"]');
    if (link && link.getAttribute('href') === location.hash) setTimeout(open, 0); // same hash: no hashchange event
  });
  open();
})();

// Header project switcher: remembered in a cookie for a year; «Настроить проекты…» opens the settings page.
window.switchProject = function (select) {
  if (select.value === 'settings') { location.href = '/projects'; return; }
  document.cookie = 'project=' + encodeURIComponent(select.value) + '; path=/; max-age=31536000; SameSite=Lax';
  location.reload();
};

// Projects page: save the fields of one project card.
window.saveProject = async function (id, button) {
  const card = document.getElementById('project-' + id);
  const body = {};
  card.querySelectorAll('[data-field]').forEach((input) => { body[input.dataset.field] = input.value; });
  const data = await call('POST', '/api/projects/' + id, body, button);
  if (data) flash('Сохранено', true);
};

// The header's sync chip follows the server: a sync error that is over must not stay on a page that did not reload.
function drawSyncChip(data) {
  const box = document.getElementById('sync-chip');
  if (!box || typeof data.sync_chip !== 'string' || box.dataset.drawn === data.sync_chip) return;
  if (box.matches(':hover')) return; // the tooltip is open: next tick
  box.dataset.drawn = data.sync_chip;
  box.innerHTML = data.sync_chip;
}

// Tab title «(N) …»: how many runs wait for you, kept current even in a background tab.
(function waitingInTitle() {
  const base = document.title.replace(/^\(\d+\) /, '');
  const tick = async () => {
    try {
      const data = await (await fetch('/api/version')).json();
      drawSyncChip(data);
      document.title = (data.waiting ? `(${data.waiting}) ` : '') + base;
    } catch (e) { /* server restarting */ }
    setTimeout(tick, 30000);
  };
  setTimeout(tick, 30000);
})();
