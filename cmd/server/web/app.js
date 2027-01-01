(() => {
  'use strict';

  const state = {
    range: '24h',
    tab: 'devices',
    overview: null,
    demoClientId: 'ui-' + Math.random().toString(36).slice(2, 10),
    probeLimit: 10,
    probeWindowSec: 15,
    searchTimer: null,
    feedCount: 0,
    eventSource: null,
  };

  const $ = (id) => document.getElementById(id);

  function fmtNum(n) {
    return Number(n || 0).toLocaleString('en-US');
  }

  function escapeHTML(str) {
    return String(str ?? '')
      .replace(/&/g, '&amp;')
      .replace(/</g, '&lt;')
      .replace(/>/g, '&gt;')
      .replace(/"/g, '&quot;')
      .replace(/'/g, '&#39;');
  }

  function fmtUptime(sec) {
    const s = Number(sec || 0);
    if (s < 60) return `${s}s`;
    if (s < 3600) return `${Math.floor(s / 60)}m ${s % 60}s`;
    const h = Math.floor(s / 3600);
    const m = Math.floor((s % 3600) / 60);
    return `${h}h ${m}m`;
  }

  function fmtBucketLabel(iso, range) {
    const d = new Date(iso);
    if (range === '7d') {
      return d.toLocaleDateString(undefined, { month: 'short', day: 'numeric' });
    }
    return d.toLocaleTimeString(undefined, { hour: '2-digit', minute: '2-digit' });
  }

  function fmtRelative(iso) {
    const diff = Math.max(0, Math.floor((Date.now() - new Date(iso).getTime()) / 1000));
    if (diff < 5) return 'just now';
    if (diff < 60) return `${diff}s ago`;
    if (diff < 3600) return `${Math.floor(diff / 60)}m ago`;
    return `${Math.floor(diff / 3600)}h ago`;
  }

  let toastTimer = null;
  function showToast(msg) {
    const el = $('toast');
    el.textContent = msg;
    el.classList.remove('hidden');
    clearTimeout(toastTimer);
    toastTimer = setTimeout(() => el.classList.add('hidden'), 2400);
  }

  async function copyText(text) {
    try {
      await navigator.clipboard.writeText(text);
      showToast('Copied to clipboard');
    } catch {
      const ta = document.createElement('textarea');
      ta.value = text;
      document.body.appendChild(ta);
      ta.select();
      document.execCommand('copy');
      ta.remove();
      showToast('Copied to clipboard');
    }
  }

  // ---- Overview & Charts ----
  async function loadOverview() {
    try {
      const res = await fetch(`/api/v1/overview?range=${encodeURIComponent(state.range)}`);
      if (!res.ok) throw new Error('overview fetch failed');
      const data = await res.json();
      state.overview = data;

      if (data.rate_policies && data.rate_policies.burst_probe) {
        state.probeLimit = data.rate_policies.burst_probe.limit;
        state.probeWindowSec = data.rate_policies.burst_probe.window_seconds;
        $('rlQuotaSpec').textContent = `${state.probeLimit} req / ${state.probeWindowSec}s`;
      }

      renderKPIs(data);
      renderSeriesChart($('mainChart'), data.series || [], state.range, true);
      renderBreakdown();
      $('uptimeText').textContent = `Uptime ${fmtUptime(data.uptime_seconds)}`;

      // Seed feed once if empty
      if (state.feedCount === 0 && Array.isArray(data.recent_clicks) && data.recent_clicks.length > 0) {
        const list = $('liveFeedList');
        list.innerHTML = '';
        data.recent_clicks.slice(0, 14).forEach((ev) => appendFeedItem(ev, false));
      }
    } catch (err) {
      console.error(err);
    }
  }

  function renderKPIs(data) {
    const rt = data.runtime || {};
    $('kpiClicks').textContent = fmtNum(data.total_clicks);
    $('kpiUnique').textContent = `${fmtNum(data.unique_visitors)} unique visitors (${data.range})`;
    $('kpiLinks').textContent = fmtNum(data.total_links);

    const hits = Number(rt.cache_hits || 0) + Number(rt.cache_negative_hits || 0);
    const misses = Number(rt.cache_misses || 0);
    if (hits + misses > 0) {
      $('kpiCacheHit').textContent = `${Number(rt.cache_hit_ratio || 0).toFixed(1)}%`;
      $('kpiCacheFoot').textContent = `${fmtNum(hits)} hits · ${fmtNum(misses)} misses`;
    } else {
      // Fallback to historical click cache ratio if app just restarted
      const clicks = data.recent_clicks || [];
      const h = clicks.filter((c) => c.cache_hit).length;
      const pct = clicks.length > 0 ? (h / clicks.length) * 100 : 0;
      $('kpiCacheHit').textContent = `${pct.toFixed(1)}%`;
      $('kpiCacheFoot').textContent = clicks.length > 0 ? 'From recent clicks · live counter ready' : '0 hits · 0 misses';
    }

    $('kpiBlocked').textContent = fmtNum(rt.rate_limit_blocked || 0);
    $('kpiLatencyFoot').textContent = `Avg latency ${Number(rt.avg_latency_ms || 0).toFixed(2)} ms`;
  }

  function renderSeriesChart(svg, series, range, interactive) {
    const W = interactive ? 720 : 420;
    const H = interactive ? 240 : 140;
    const padL = interactive ? 36 : 26;
    const padR = interactive ? 38 : 30;
    const padT = 16;
    const padB = interactive ? 30 : 22;
    const plotW = W - padL - padR;
    const plotH = H - padT - padB;

    if (!series.length) {
      svg.innerHTML = `<text x="${W / 2}" y="${H / 2}" text-anchor="middle" fill="#64748b" font-size="13">No click events in this range</text>`;
      return;
    }

    const maxVal = Math.max(4, ...series.map((s) => Number(s.clicks || 0)));
    const yTicks = interactive ? 4 : 2;
    const stepX = series.length > 1 ? plotW / (series.length - 1) : plotW;

    let grid = '';
    for (let i = 0; i <= yTicks; i++) {
      const val = Math.round((maxVal * i) / yTicks);
      const y = padT + plotH - (plotH * i) / yTicks;
      grid += `<line x1="${padL}" y1="${y}" x2="${W - padR}" y2="${y}" stroke="#eef2f7" stroke-width="1"/>`;
      grid += `<text x="${padL - 8}" y="${y + 4}" text-anchor="end" fill="#64748b" font-size="11" font-family="JetBrains Mono, monospace">${val}</text>`;
    }

    const pts = series.map((s, idx) => {
      const x = padL + idx * stepX;
      const y = padT + plotH - (Number(s.clicks || 0) / maxVal) * plotH;
      return { x, y, raw: s };
    });

    const linePath = pts.map((p, i) => `${i === 0 ? 'M' : 'L'}${p.x.toFixed(1)},${p.y.toFixed(1)}`).join(' ');
    const areaPath = `${linePath} L${pts[pts.length - 1].x.toFixed(1)},${padT + plotH} L${pts[0].x.toFixed(1)},${padT + plotH} Z`;

    const labelStep = Math.max(1, Math.ceil(series.length / (interactive ? 7 : 4)));
    let xLabels = '';
    pts.forEach((p, idx) => {
      if (idx % labelStep === 0 || idx === pts.length - 1) {
        xLabels += `<text x="${p.x.toFixed(1)}" y="${H - 8}" text-anchor="middle" fill="#64748b" font-size="10.5" font-family="JetBrains Mono, monospace">${escapeHTML(fmtBucketLabel(p.raw.bucket, range))}</text>`;
      }
    });

    const gradId = interactive ? 'areaGradMain' : 'areaGradDrawer';
    const dots = pts.map((p, idx) =>
      `<circle class="chart-dot" data-idx="${idx}" cx="${p.x.toFixed(1)}" cy="${p.y.toFixed(1)}" r="${interactive ? 4 : 3}" fill="#0f766e" stroke="#fff" stroke-width="1.5" opacity="${p.raw.clicks > 0 ? 1 : 0.35}" style="cursor:pointer"/>`
    ).join('');

    svg.innerHTML = `
      <defs>
        <linearGradient id="${gradId}" x1="0" y1="0" x2="0" y2="1">
          <stop offset="0%" stop-color="#0d9488" stop-opacity="0.24"/>
          <stop offset="100%" stop-color="#0d9488" stop-opacity="0.01"/>
        </linearGradient>
      </defs>
      ${grid}
      <path d="${areaPath}" fill="url(#${gradId})"/>
      <path d="${linePath}" fill="none" stroke="#0f766e" stroke-width="2.2" stroke-linejoin="round" stroke-linecap="round"/>
      ${xLabels}
      ${dots}
    `;

    if (interactive) {
      const tip = $('chartTooltip');
      const wrap = $('mainChartWrap');
      svg.querySelectorAll('.chart-dot').forEach((dot) => {
        dot.addEventListener('mouseenter', () => {
          const p = pts[Number(dot.dataset.idx)];
          const rect = wrap.getBoundingClientRect();
          const left = (p.x / W) * rect.width;
          const top = (p.y / H) * rect.height;
          tip.style.left = `${Math.max(48, Math.min(rect.width - 48, left))}px`;
          tip.style.top = `${Math.max(24, top)}px`;
          tip.textContent = `${fmtBucketLabel(p.raw.bucket, range)} · ${fmtNum(p.raw.clicks)} clicks`;
          tip.classList.remove('hidden');
          dot.setAttribute('r', '6');
        });
        dot.addEventListener('mouseleave', () => {
          tip.classList.add('hidden');
          dot.setAttribute('r', '4');
        });
      });
    }
  }

  function renderBreakdown() {
    const items = (state.overview && state.overview[state.tab]) || [];
    renderBarList($('breakdownList'), items);
  }

  function renderBarList(el, items) {
    if (!items || items.length === 0) {
      el.innerHTML = `<li class="feed-empty">No data yet</li>`;
      return;
    }
    const max = Math.max(1, ...items.map((i) => Number(i.count || 0)));
    el.innerHTML = items.map((item) => {
      const pct = Math.max(4, Math.round((Number(item.count || 0) / max) * 100));
      return `
        <li>
          <div class="bar-item-head">
            <span class="bar-label" title="${escapeHTML(item.label)}">${escapeHTML(item.label)}</span>
            <span class="bar-count">${fmtNum(item.count)}</span>
          </div>
          <div class="bar-track"><div class="bar-fill" style="width:${pct}%"></div></div>
        </li>
      `;
    }).join('');
  }

  // ---- Links Table ----
  async function loadLinks(query = '') {
    try {
      const res = await fetch(`/api/v1/links?limit=25&q=${encodeURIComponent(query)}`);
      if (!res.ok) throw new Error('links fetch failed');
      const data = await res.json();
      const items = data.items || [];
      $('linksCountSub').textContent = `${fmtNum(data.total)} link${data.total === 1 ? '' : 's'} registered`;

      const tbody = $('linksTableBody');
      if (items.length === 0) {
        tbody.innerHTML = `<tr><td colspan="5" class="empty-cell">No matching links found.</td></tr>`;
        return;
      }

      tbody.innerHTML = items.map((l) => {
        const badge = l.expired
          ? `<span class="tag tag-danger">Expired</span>`
          : l.is_custom
            ? `<span class="tag tag-slate">Custom</span>`
            : `<span class="tag tag-teal">Base62</span>`;
        return `
          <tr>
            <td>
              <a href="${escapeHTML(l.short_url)}" target="_blank" rel="noopener" class="code-link" data-visit="${escapeHTML(l.short_code)}">/${escapeHTML(l.short_code)}</a>
            </td>
            <td class="dest-cell" title="${escapeHTML(l.original_url)}">${escapeHTML(l.original_url)}</td>
            <td>${badge}</td>
            <td class="num">${fmtNum(l.click_count)}</td>
            <td>
              <div class="row-actions">
                <button type="button" class="btn btn-ghost btn-sm" data-action="copy" data-url="${escapeHTML(l.short_url)}">Copy</button>
                <button type="button" class="btn btn-ghost btn-sm" data-action="stats" data-code="${escapeHTML(l.short_code)}" data-url="${escapeHTML(l.original_url)}">Stats</button>
                <button type="button" class="btn btn-ghost btn-sm btn-danger-ghost" data-action="delete" data-code="${escapeHTML(l.short_code)}">Delete</button>
              </div>
            </td>
          </tr>
        `;
      }).join('');

      tbody.querySelectorAll('button[data-action]').forEach((btn) => {
        btn.addEventListener('click', async () => {
          const { action, code, url } = btn.dataset;
          if (action === 'copy') return copyText(url);
          if (action === 'stats') return openDrawer(code, url);
          if (action === 'delete') return deleteLink(code);
        });
      });
    } catch (err) {
      console.error(err);
    }
  }

  async function deleteLink(code) {
    const res = await fetch(`/api/v1/links/${encodeURIComponent(code)}`, { method: 'DELETE' });
    if (res.status === 204) {
      showToast(`Deleted /${code}`);
      loadLinks($('searchInput').value);
      loadOverview();
    } else {
      showToast('Failed to delete link');
    }
  }

  // ---- Per-link Drawer ----
  async function openDrawer(code, destURL) {
    $('drawerTitle').textContent = `/${code}`;
    $('drawerURL').textContent = destURL;
    $('drawerClicks').textContent = '…';
    $('drawerUnique').textContent = '…';
    $('drawerCache').textContent = '…';
    $('drawerBackdrop').classList.remove('hidden');
    $('analyticsDrawer').classList.remove('hidden');

    try {
      const res = await fetch(`/api/v1/links/${encodeURIComponent(code)}/analytics?range=24h`);
      if (!res.ok) throw new Error('drawer fetch failed');
      const data = await res.json();
      $('drawerClicks').textContent = fmtNum(data.total_clicks);
      $('drawerUnique').textContent = fmtNum(data.unique_visitors);
      $('drawerCache').textContent = `${Number(data.cache_hit_pct || 0).toFixed(0)}%`;
      renderSeriesChart($('drawerChart'), data.series || [], '24h', false);
      renderBarList($('drawerReferrers'), data.referrers || []);
      renderBarList($('drawerDevices'), data.devices || []);
    } catch {
      showToast('Could not load link analytics');
    }
  }

  function closeDrawer() {
    $('drawerBackdrop').classList.add('hidden');
    $('analyticsDrawer').classList.add('hidden');
  }

  // ---- Shorten Form ----
  $('shortenForm').addEventListener('submit', async (e) => {
    e.preventDefault();
    const errEl = $('formError');
    const resBar = $('resultBar');
    errEl.classList.add('hidden');

    const url = $('urlInput').value.trim();
    const customAlias = $('aliasInput').value.trim();
    const expiresIn = $('expirySelect').value;

    const btn = $('shortenBtn');
    btn.disabled = true;
    try {
      const payload = { url, expires_in: expiresIn };
      if (customAlias) payload.custom_alias = customAlias;

      const res = await fetch('/api/v1/links', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(payload),
      });
      const data = await res.json();

      if (!res.ok) {
        if (res.status === 429) {
          errEl.textContent = `HTTP 429 Rate Limited — Retry in ${data.retry_after_seconds || 1}s (${data.limit} req / ${data.window_seconds}s)`;
        } else {
          errEl.textContent = data.error || 'Could not shorten URL';
        }
        errEl.classList.remove('hidden');
        resBar.classList.add('hidden');
        loadOverview();
        return;
      }

      $('resultType').textContent = data.is_custom ? 'Custom' : 'Base62';
      $('resultShortURL').textContent = data.short_url;
      $('resultShortURL').href = data.short_url;
      $('resultTarget').textContent = data.original_url;
      const rem = res.headers.get('X-RateLimit-Remaining');
      const lim = res.headers.get('X-RateLimit-Limit');
      $('resultQuota').textContent = rem !== null ? `Quota ${rem}/${lim}` : '';
      resBar.classList.remove('hidden');

      $('urlInput').value = '';
      $('aliasInput').value = '';
      showToast('Short link created & cached in Redis');
      loadLinks($('searchInput').value);
      loadOverview();
    } catch {
      errEl.textContent = 'Network error while creating short link';
      errEl.classList.remove('hidden');
    } finally {
      btn.disabled = false;
    }
  });

  $('copyResultBtn').addEventListener('click', () => {
    const url = $('resultShortURL').textContent;
    if (url) copyText(url);
  });

  $('visitResultBtn').addEventListener('click', () => {
    const url = $('resultShortURL').href;
    if (url) window.open(url, '_blank', 'noopener');
  });

  // ---- Rate Limiter Lab ----
  async function refreshRLStatus() {
    try {
      const res = await fetch('/api/v1/ratelimit/status', {
        headers: { 'X-Demo-Client': state.demoClientId },
      });
      if (!res.ok) return;
      const data = await res.json();
      const probe = data.burst_probe;
      if (probe && probe.limit) {
        state.probeLimit = probe.limit;
        const used = Math.min(probe.limit, probe.current || 0);
        const pct = Math.min(100, Math.round((used / probe.limit) * 100));
        const fill = $('rlMeterFill');
        fill.style.width = `${pct}%`;
        fill.classList.toggle('full', used >= probe.limit);
        $('rlMeterText').textContent = `${used} / ${probe.limit} used`;
      }
    } catch {
      // ignore transient errors
    }
  }

  async function sendProbe() {
    const t0 = performance.now();
    const res = await fetch('/api/v1/ratelimit/probe', {
      method: 'POST',
      headers: { 'X-Demo-Client': state.demoClientId },
    });
    const ms = Math.round(performance.now() - t0);
    let body = {};
    try { body = await res.json(); } catch {}
    return {
      status: res.status,
      ms,
      remaining: res.headers.get('X-RateLimit-Remaining'),
      retryAfter: res.headers.get('Retry-After') || body.retry_after_seconds,
    };
  }

  function appendRLCell(result) {
    const wrap = $('rlCells');
    if (wrap.querySelector('.rl-empty')) wrap.innerHTML = '';
    const cell = document.createElement('div');
    const ok = result.status === 200;
    cell.className = `rl-cell ${ok ? 'ok' : 'blocked'}`;
    cell.title = ok
      ? `HTTP 200 · Remaining: ${result.remaining} · ${result.ms}ms`
      : `HTTP 429 Throttled · Retry-After: ${result.retryAfter || 1}s · ${result.ms}ms`;
    cell.innerHTML = `<span>${result.status}</span><small>${ok ? result.ms + 'ms' : 'retry ' + (result.retryAfter || 1) + 's'}</small>`;
    wrap.appendChild(cell);
    while (wrap.children.length > 30) wrap.removeChild(wrap.firstChild);
  }

  $('rlSingleBtn').addEventListener('click', async () => {
    const r = await sendProbe();
    appendRLCell(r);
    await refreshRLStatus();
    loadOverview();
  });

  $('rlBurstBtn').addEventListener('click', async () => {
    const btn = $('rlBurstBtn');
    btn.disabled = true;
    $('rlCells').innerHTML = '';
    let allowed = 0;
    let blocked = 0;
    let maxRetry = 0;

    // Sequential rapid burst shows deterministic sliding-window cutoff cleanly
    for (let i = 0; i < 15; i++) {
      const r = await sendProbe();
      appendRLCell(r);
      if (r.status === 200) allowed++;
      if (r.status === 429) {
        blocked++;
        maxRetry = Math.max(maxRetry, Number(r.retryAfter || 1));
      }
    }

    const sum = $('rlSummary');
    sum.innerHTML = `Burst complete: <strong>${allowed} allowed (200)</strong>, <strong style="color:var(--danger)">${blocked} throttled (429)</strong>${blocked ? ` · <code>Retry-After: ${maxRetry}s</code>` : ''}.`;
    sum.classList.remove('hidden');
    await refreshRLStatus();
    loadOverview();
    btn.disabled = false;
  });

  $('rlResetBtn').addEventListener('click', async () => {
    await fetch('/api/v1/ratelimit/reset', {
      method: 'POST',
      headers: { 'X-Demo-Client': state.demoClientId },
    });
    $('rlCells').innerHTML = `<span class="rl-empty">Window cleared. Run another burst to test Redis sliding-window throttling.</span>`;
    $('rlSummary').classList.add('hidden');
    refreshRLStatus();
    showToast('Rate-limit window reset');
  });

  // ---- Live SSE Feed ----
  function appendFeedItem(ev, prepend = true) {
    const list = $('liveFeedList');
    if (list.querySelector('.feed-empty')) list.innerHTML = '';
    const li = document.createElement('li');
    li.className = 'feed-item';
    const cacheTag = ev.cache_hit
      ? `<span class="tag tag-ok">Cache HIT</span>`
      : `<span class="tag tag-warn">Cache MISS</span>`;
    li.innerHTML = `
      <div class="feed-top">
        <span class="feed-code">/${escapeHTML(ev.short_code)}</span>
        ${cacheTag}
      </div>
      <div class="feed-meta">
        <span>${escapeHTML(ev.device_type)} · ${escapeHTML(ev.browser)} · ${escapeHTML(ev.referrer)}</span>
        <span>${fmtRelative(ev.clicked_at)}</span>
      </div>
    `;
    if (prepend) {
      list.prepend(li);
    } else {
      list.appendChild(li);
    }
    state.feedCount++;
    while (list.children.length > 25) list.removeChild(list.lastChild);
  }

  function connectSSE() {
    if (state.eventSource) state.eventSource.close();
    const es = new EventSource('/api/v1/events');
    state.eventSource = es;

    const markLive = () => {
      $('sseDot').className = 'status-dot live';
      $('sseLabel').textContent = 'Live';
    };

    es.onopen = markLive;
    es.addEventListener('ready', markLive);

    es.addEventListener('click', (e) => {
      try {
        const ev = JSON.parse(e.data);
        appendFeedItem(ev, true);
        // Refresh counters briefly after click flush
        setTimeout(() => {
          loadOverview();
          loadLinks($('searchInput').value);
        }, 700);
      } catch {}
    });

    es.onerror = () => {
      $('sseDot').className = 'status-dot error';
      $('sseLabel').textContent = 'Reconnecting';
    };
  }

  $('clearFeedBtn').addEventListener('click', () => {
    $('liveFeedList').innerHTML = `<li class="feed-empty">Feed cleared. Waiting for live clicks…</li>`;
    state.feedCount = 0;
  });

  // ---- Controls ----
  document.querySelectorAll('.seg-btn').forEach((btn) => {
    btn.addEventListener('click', () => {
      document.querySelectorAll('.seg-btn').forEach((b) => b.classList.remove('active'));
      btn.classList.add('active');
      state.range = btn.dataset.range;
      loadOverview();
    });
  });

  document.querySelectorAll('.tab-btn').forEach((btn) => {
    btn.addEventListener('click', () => {
      document.querySelectorAll('.tab-btn').forEach((b) => {
        b.classList.remove('active');
        b.setAttribute('aria-selected', 'false');
      });
      btn.classList.add('active');
      btn.setAttribute('aria-selected', 'true');
      state.tab = btn.dataset.tab;
      renderBreakdown();
    });
  });

  $('searchInput').addEventListener('input', (e) => {
    clearTimeout(state.searchTimer);
    state.searchTimer = setTimeout(() => loadLinks(e.target.value), 180);
  });

  $('closeDrawerBtn').addEventListener('click', closeDrawer);
  $('drawerBackdrop').addEventListener('click', closeDrawer);
  document.addEventListener('keydown', (e) => {
    if (e.key === 'Escape') closeDrawer();
  });

  // Initial boot
  loadOverview();
  loadLinks();
  refreshRLStatus();
  connectSSE();
  setInterval(loadOverview, 15000);
  setInterval(refreshRLStatus, 10000);
})();
