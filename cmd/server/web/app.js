(() => {
  'use strict';

  const CLEARED_KEY = 'snipscale_feed_cleared_at';

  const state = {
    range: '24h',
    tab: 'devices',
    overview: null,
    demoClientId: 'ui-' + Math.random().toString(36).slice(2, 10),
    probeLimit: 10,
    probeWindowSec: 15,
    searchTimer: null,
    feedCount: 0,
    feedClearedAt: Number(sessionStorage.getItem(CLEARED_KEY) || 0),
    eventSource: null,
    rlEpoch: 0,
    rlBusy: false,
    rlResetTimer: null,
    activeDrawerCode: null,
    pendingDelete: null,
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
    toastTimer = setTimeout(() => el.classList.add('hidden'), 2600);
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

  // ---- Runtime Mode & Honest Labels ----
  function applyRuntimeLabels(data) {
    const db = data.storage_backend === 'firestore' ? 'Firestore Enterprise' : 'PostgreSQL 16';
    const isMem = data.cache_backend === 'memory';
    const cacheName = isMem ? 'In-Memory' : 'Redis 7';
    const rlName = isMem ? 'In-memory sliding-window log' : 'Atomic Redis Lua sliding-window';

    $('backendModeBadge').textContent = `Live mode: ${db} · ${cacheName} (${isMem ? 'single-instance' : 'distributed'})`;
    $('demoSeedBadge').classList.toggle('hidden', !data.demo_seed_active);
    $('kpiCacheLabel').textContent = isMem ? 'In-Memory Cache Hit Rate' : 'Redis Cache Hit Rate';
    $('chartSubLabel').innerHTML = data.demo_seed_active
      ? `Aggregated from ${db} <code>click_events</code> · includes seeded demo baseline`
      : `Aggregated from ${db} <code>click_events</code>`;
    $('footerStack').textContent = data.author_name
      ? `SnipScale by ${data.author_name} · Go 1.24 · ${db} · ${cacheName}`
      : `SnipScale · Go 1.24 · ${db} · ${cacheName}`;

    $('rlSubDesc').innerHTML = `${rlName} limiter. Demo quota: <strong id="rlQuotaSpec">${state.probeLimit} req / ${state.probeWindowSec}s</strong>.`;

    $('archRuntimeCallout').innerHTML = isMem
      ? `<strong>Active Deployment:</strong> Running on zero-billing Cloud Run Starter Tier using <strong>${db}</strong> for durable storage and <strong>In-Memory</strong> cache-aside + sliding-window rate limiting (single instance). Full <strong>PostgreSQL 16 + Redis 7 Lua</strong> mode runs via <code>docker compose up --build -d</code>.`
      : `<strong>Active Deployment:</strong> Running full multi-replica architecture with <strong>${db}</strong> persistence and <strong>Redis 7 Lua</strong> atomic sliding-window rate limiting.`;

    // Show optional GitHub link only when configured (never emit a dead link).
    if (data.github_url && /^https?:\/\//i.test(data.github_url)) {
      ['githubLink', 'archGithubLink', 'footerGithubLink'].forEach((id) => {
        const a = $(id);
        a.href = data.github_url;
        a.classList.remove('hidden');
      });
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
      }

      applyRuntimeLabels(data);
      renderKPIs(data);
      renderSeriesChart($('mainChart'), data.series || [], state.range, true);
      renderBreakdown();
      $('uptimeText').textContent = `Uptime ${fmtUptime(data.uptime_seconds)}`;

      // Populate feed only with clicks newer than any user Clear action.
      if (state.feedCount === 0 && Array.isArray(data.recent_clicks)) {
        const fresh = data.recent_clicks.filter((c) => new Date(c.clicked_at).getTime() > state.feedClearedAt);
        const list = $('liveFeedList');
        if (fresh.length > 0) {
          list.innerHTML = '';
          fresh.slice(0, 14).forEach((ev) => appendFeedItem(ev, false));
        } else if (state.feedClearedAt > 0) {
          list.innerHTML = `<li class="feed-empty">Feed cleared. Waiting for new live clicks…</li>`;
        }
      }
    } catch (err) {
      console.error(err);
    }
  }

  function renderKPIs(data) {
    const rt = data.runtime || {};
    $('kpiClicks').textContent = fmtNum(data.total_clicks);
    $('kpiUnique').textContent = data.demo_seed_active
      ? `${fmtNum(data.unique_visitors)} unique (${data.range}) · seeded baseline`
      : `${fmtNum(data.unique_visitors)} unique visitors (${data.range})`;
    $('kpiLinks').textContent = fmtNum(data.total_links);

    const hits = Number(rt.cache_hits || 0) + Number(rt.cache_negative_hits || 0);
    const misses = Number(rt.cache_misses || 0);
    if (hits + misses > 0) {
      $('kpiCacheHit').textContent = `${Number(rt.cache_hit_ratio || 0).toFixed(1)}%`;
      const hitWord = hits === 1 ? 'hit' : 'hits';
      const missWord = misses === 1 ? 'miss' : 'misses';
      $('kpiCacheFoot').textContent = `${fmtNum(hits)} live ${hitWord} · ${fmtNum(misses)} ${missWord} (since boot)`;
    } else {
      const clicks = data.recent_clicks || [];
      const h = clicks.filter((c) => c.cache_hit).length;
      const pct = clicks.length > 0 ? (h / clicks.length) * 100 : 0;
      $('kpiCacheHit').textContent = `${pct.toFixed(1)}%`;
      $('kpiCacheFoot').textContent = clicks.length > 0 ? 'Historical ratio · live counter ready' : '0 hits · 0 misses';
    }

    const blocked = Number(rt.rate_limit_blocked || 0);
    const blockedEl = $('kpiBlocked');
    blockedEl.textContent = fmtNum(blocked);
    blockedEl.classList.toggle('kpi-alert', blocked > 0);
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

    const yTicks = interactive ? 4 : 2;
    const rawMax = Math.max(yTicks, ...series.map((s) => Number(s.clicks || 0)));
    // Round ceiling to an exact multiple of yTicks so labels are always evenly spaced integers.
    const maxVal = Math.ceil(rawMax / yTicks) * yTicks;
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
        const typeBadge = l.expired
          ? `<span class="tag tag-danger">Expired</span>`
          : l.is_demo
            ? `<span class="tag tag-demo">Demo</span>`
            : l.is_custom
              ? `<span class="tag tag-slate">Custom</span>`
              : `<span class="tag tag-teal">Base62</span>`;

        const deleteControl = l.is_demo
          ? `<span class="protected-pill" title="Seeded showcase link is read-only on public demo">Protected</span>`
          : `<button type="button" class="btn btn-ghost btn-sm btn-danger-ghost" data-action="delete" data-code="${escapeHTML(l.short_code)}" data-url="${escapeHTML(l.original_url)}">Delete</button>`;

        return `
          <tr>
            <td>
              <a href="${escapeHTML(l.short_url)}" target="_blank" rel="noopener" class="code-link">/${escapeHTML(l.short_code)}</a>
            </td>
            <td class="dest-cell" title="${escapeHTML(l.original_url)}">${escapeHTML(l.original_url)}</td>
            <td>${typeBadge}</td>
            <td class="num">${fmtNum(l.click_count)}</td>
            <td>
              <div class="row-actions">
                <button type="button" class="btn btn-ghost btn-sm" data-action="copy" data-url="${escapeHTML(l.short_url)}">Copy</button>
                <button type="button" class="btn btn-ghost btn-sm" data-action="stats" data-code="${escapeHTML(l.short_code)}" data-url="${escapeHTML(l.original_url)}">Stats</button>
                ${deleteControl}
              </div>
            </td>
          </tr>
        `;
      }).join('');

      tbody.querySelectorAll('button[data-action]').forEach((btn) => {
        btn.addEventListener('click', () => {
          const { action, code, url } = btn.dataset;
          if (action === 'copy') return copyText(url);
          if (action === 'stats') return openDrawer(code, url);
          if (action === 'delete') return promptDelete(code, url);
        });
      });
    } catch (err) {
      console.error(err);
      $('linksCountSub').textContent = 'Temporarily unavailable (database quota)';
      $('linksTableBody').innerHTML = `<tr><td colspan="5" class="empty-cell">Links temporarily unavailable while daily database quota resets. Try the Rate Limiter Lab above!</td></tr>`;
    }
  }

  // ---- Delete Confirmation Modal ----
  function promptDelete(code, url) {
    state.pendingDelete = code;
    $('deleteModalCode').textContent = `/${code}`;
    $('deleteModalURL').textContent = url;
    $('deleteModalBackdrop').classList.remove('hidden');
  }

  function closeDeleteModal() {
    state.pendingDelete = null;
    $('deleteModalBackdrop').classList.add('hidden');
  }

  $('cancelDeleteBtn').addEventListener('click', closeDeleteModal);
  $('deleteModalBackdrop').addEventListener('click', (e) => {
    if (e.target === $('deleteModalBackdrop')) closeDeleteModal();
  });

  $('confirmDeleteBtn').addEventListener('click', async () => {
    const code = state.pendingDelete;
    if (!code) return;
    const btn = $('confirmDeleteBtn');
    btn.disabled = true;
    try {
      const res = await fetch(`/api/v1/links/${encodeURIComponent(code)}`, { method: 'DELETE' });
      if (res.status === 204) {
        showToast(`Deleted /${code}`);
        closeDeleteModal();
        loadLinks($('searchInput').value);
        loadOverview();
      } else {
        const err = await res.json().catch(() => ({}));
        showToast(err.error || 'Could not delete link');
        closeDeleteModal();
      }
    } finally {
      btn.disabled = false;
    }
  });

  // ---- Per-link Drawer (stale-safe) ----
  async function openDrawer(code, destURL) {
    state.activeDrawerCode = code;
    closeArchDrawer();

    // Immediately clear prior link's chart & stats so stale data never flashes.
    $('drawerTitle').textContent = `/${code}`;
    $('drawerURL').textContent = destURL;
    $('drawerClicks').textContent = '—';
    $('drawerUnique').textContent = '—';
    $('drawerCache').textContent = '—';
    $('drawerChart').innerHTML = `<text x="210" y="74" text-anchor="middle" fill="#64748b" font-size="12.5">Loading analytics…</text>`;
    $('drawerReferrers').innerHTML = `<li class="drawer-placeholder">Loading…</li>`;
    $('drawerDevices').innerHTML = `<li class="drawer-placeholder">Loading…</li>`;

    $('drawerBackdrop').classList.remove('hidden');
    $('analyticsDrawer').classList.remove('hidden');

    try {
      const res = await fetch(`/api/v1/links/${encodeURIComponent(code)}/analytics?range=24h`);
      if (!res.ok) throw new Error('drawer fetch failed');
      const data = await res.json();
      if (state.activeDrawerCode !== code) return; // Ignore stale response

      $('drawerClicks').textContent = fmtNum(data.total_clicks);
      $('drawerUnique').textContent = fmtNum(data.unique_visitors);
      $('drawerCache').textContent = `${Number(data.cache_hit_pct || 0).toFixed(0)}%`;
      renderSeriesChart($('drawerChart'), data.series || [], '24h', false);
      renderBarList($('drawerReferrers'), data.referrers || []);
      renderBarList($('drawerDevices'), data.devices || []);
    } catch {
      if (state.activeDrawerCode === code) {
        showToast('Could not load link analytics');
      }
    }
  }

  function closeDrawer() {
    state.activeDrawerCode = null;
    $('drawerBackdrop').classList.add('hidden');
    $('analyticsDrawer').classList.add('hidden');
  }

  // ---- Architecture Drawer ----
  function openArchDrawer() {
    closeDrawer();
    closeMobileNav();
    $('archBackdrop').classList.remove('hidden');
    $('archDrawer').classList.remove('hidden');
  }

  function closeArchDrawer() {
    $('archBackdrop').classList.add('hidden');
    $('archDrawer').classList.add('hidden');
  }

  // ---- Mobile Nav ----
  function closeMobileNav() {
    $('mobileNav').classList.add('hidden');
    $('mobileMenuBtn').setAttribute('aria-expanded', 'false');
  }

  $('mobileMenuBtn').addEventListener('click', () => {
    const nav = $('mobileNav');
    const willOpen = nav.classList.contains('hidden');
    nav.classList.toggle('hidden', !willOpen);
    $('mobileMenuBtn').setAttribute('aria-expanded', String(willOpen));
  });

  document.querySelectorAll('#mobileNav a.mobile-nav-link').forEach((link) => {
    link.addEventListener('click', closeMobileNav);
  });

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
      showToast('Short link created & cached');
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

  // ---- Rate Limiter Lab (race-safe meter + true parallel burst) ----
  function setRLMeter(used, limit) {
    const lim = Number(limit || state.probeLimit || 10);
    const u = Math.max(0, Math.min(lim, Number(used || 0)));
    const pct = Math.round((u / lim) * 100);
    const fill = $('rlMeterFill');
    fill.style.width = `${pct}%`;
    fill.classList.toggle('full', u >= lim);
    $('rlMeterText').textContent = `${u} / ${lim} used`;
  }

  async function refreshRLStatus() {
    if (state.rlBusy) return;
    const myEpoch = state.rlEpoch;
    try {
      const res = await fetch('/api/v1/ratelimit/status', {
        headers: { 'X-Demo-Client': state.demoClientId },
      });
      if (!res.ok) return;
      const data = await res.json();
      // Drop stale poll response if a Reset or Burst happened while in flight.
      if (myEpoch !== state.rlEpoch || state.rlBusy) return;
      const probe = data.burst_probe;
      if (probe && probe.limit) {
        state.probeLimit = probe.limit;
        setRLMeter(probe.current || 0, probe.limit);
      }
    } catch {
      // ignore transient errors
    }
  }

  async function sendProbe(index) {
    const t0 = performance.now();
    const res = await fetch('/api/v1/ratelimit/probe', {
      method: 'POST',
      headers: { 'X-Demo-Client': state.demoClientId },
    });
    const ms = Math.round(performance.now() - t0);
    let body = {};
    try { body = await res.json(); } catch {}
    const lim = Number(res.headers.get('X-RateLimit-Limit') || state.probeLimit);
    const remHeader = res.headers.get('X-RateLimit-Remaining');
    const rem = remHeader !== null ? Number(remHeader) : (res.status === 429 ? 0 : null);
    return {
      index,
      status: res.status,
      ms,
      limit: lim,
      remaining: rem,
      used: rem !== null ? lim - rem : null,
      retryAfter: Number(res.headers.get('Retry-After') || body.retry_after_seconds || 0),
    };
  }

  function renderRLCell(result) {
    const cell = document.createElement('div');
    const ok = result.status === 200;
    cell.className = `rl-cell ${ok ? 'ok' : 'blocked'}`;
    cell.title = ok
      ? `Req #${result.index}: HTTP 200 · Remaining: ${result.remaining} · ${result.ms}ms`
      : `Req #${result.index}: HTTP 429 Throttled · Retry-After: ${result.retryAfter || 1}s · ${result.ms}ms`;
    cell.innerHTML = `<span>#${String(result.index).padStart(2, '0')} · ${result.status}</span><small>${ok ? result.ms + 'ms' : 'retry ' + (result.retryAfter || 1) + 's'}</small>`;
    return cell;
  }

  function scheduleWindowRefresh(seconds) {
    clearTimeout(state.rlResetTimer);
    if (seconds > 0) {
      state.rlResetTimer = setTimeout(refreshRLStatus, (seconds + 1) * 1000);
    }
  }

  $('rlSingleBtn').addEventListener('click', async () => {
    state.rlBusy = true;
    state.rlEpoch++;
    try {
      const wrap = $('rlCells');
      if (wrap.querySelector('.rl-empty')) wrap.innerHTML = '';
      const nextIdx = wrap.children.length + 1;
      const r = await sendProbe(nextIdx);
      wrap.appendChild(renderRLCell(r));
      while (wrap.children.length > 30) wrap.removeChild(wrap.firstChild);

      // Update quota bar synchronously from response headers (zero lag).
      if (r.used !== null) setRLMeter(r.used, r.limit);
      if (r.status === 429) scheduleWindowRefresh(r.retryAfter);
      loadOverview();
    } finally {
      state.rlBusy = false;
    }
  });

  $('rlBurstBtn').addEventListener('click', async () => {
    const btn = $('rlBurstBtn');
    const singleBtn = $('rlSingleBtn');
    const resetBtn = $('rlResetBtn');
    btn.disabled = true;
    singleBtn.disabled = true;
    resetBtn.disabled = true;
    state.rlBusy = true;
    state.rlEpoch++;

    const wrap = $('rlCells');
    wrap.innerHTML = `<span class="rl-empty">Firing 15 parallel requests simultaneously…</span>`;
    const t0 = performance.now();

    try {
      // True concurrent burst proves atomic thread/Lua rate limiting with zero client throttle.
      const tasks = Array.from({ length: 15 }, (_, i) => sendProbe(i + 1));
      const settled = await Promise.allSettled(tasks);
      const totalMS = Math.round(performance.now() - t0);

      wrap.innerHTML = '';
      let allowed = 0;
      let blocked = 0;
      let maxRetry = 0;
      let peakUsed = 0;
      let lim = state.probeLimit;

      settled.forEach((item) => {
        if (item.status !== 'fulfilled') return;
        const r = item.value;
        wrap.appendChild(renderRLCell(r));
        lim = r.limit || lim;
        if (r.used !== null) peakUsed = Math.max(peakUsed, r.used);
        if (r.status === 200) allowed++;
        if (r.status === 429) {
          blocked++;
          maxRetry = Math.max(maxRetry, r.retryAfter || 1);
        }
      });

      setRLMeter(peakUsed, lim);
      const sum = $('rlSummary');
      sum.innerHTML = `Parallel burst complete in <strong>${totalMS} ms</strong>: <strong>${allowed} allowed (200)</strong>, <strong style="color:var(--danger)">${blocked} throttled (429)</strong>${blocked ? ` · <code>Retry-After: ${maxRetry}s</code>` : ''}.`;
      sum.classList.remove('hidden');
      if (blocked > 0) scheduleWindowRefresh(maxRetry);
      loadOverview();
    } finally {
      state.rlBusy = false;
      btn.disabled = false;
      singleBtn.disabled = false;
      resetBtn.disabled = false;
    }
  });

  $('rlResetBtn').addEventListener('click', async () => {
    clearTimeout(state.rlResetTimer);
    state.rlBusy = true;
    state.rlEpoch++; // Invalidate any older in-flight poll immediately
    try {
      await fetch('/api/v1/ratelimit/reset', {
        method: 'POST',
        headers: { 'X-Demo-Client': state.demoClientId },
      });
      setRLMeter(0, state.probeLimit);
      $('rlCells').innerHTML = `<span class="rl-empty">Window cleared. Run another parallel burst to test sliding-window throttling.</span>`;
      $('rlSummary').classList.add('hidden');
      showToast('Rate-limit window reset');
    } finally {
      state.rlBusy = false;
    }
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
    state.feedClearedAt = Date.now();
    sessionStorage.setItem(CLEARED_KEY, String(state.feedClearedAt));
    $('liveFeedList').innerHTML = `<li class="feed-empty">Feed cleared. Waiting for new live clicks…</li>`;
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

  ['openArchBtn', 'openArchHeroBtn', 'openArchMobileBtn', 'openArchFooterBtn'].forEach((id) => {
    $(id).addEventListener('click', openArchDrawer);
  });
  $('closeArchBtn').addEventListener('click', closeArchDrawer);
  $('archBackdrop').addEventListener('click', closeArchDrawer);

  document.addEventListener('keydown', (e) => {
    if (e.key === 'Escape') {
      closeDrawer();
      closeArchDrawer();
      closeDeleteModal();
      closeMobileNav();
    }
  });

  async function loadMeta() {
    try {
      const res = await fetch('/api/v1/meta');
      if (!res.ok) return;
      const meta = await res.json();
      if (meta.rate_policies && meta.rate_policies.burst_probe) {
        state.probeLimit = meta.rate_policies.burst_probe.limit;
        state.probeWindowSec = meta.rate_policies.burst_probe.window_seconds;
      }
      applyRuntimeLabels(meta);
      $('uptimeText').textContent = `Uptime ${fmtUptime(meta.uptime_seconds)}`;
    } catch {}
  }

  // Initial boot
  loadMeta();
  loadOverview();
  loadLinks();
  refreshRLStatus();
  connectSSE();
  // SSE pushes real-time click updates; periodic polls act only as a lightweight safety net.
  setInterval(() => {
    if (!document.hidden) loadOverview();
  }, 60000);
  setInterval(() => {
    if (!document.hidden) refreshRLStatus();
  }, 30000);
})();
