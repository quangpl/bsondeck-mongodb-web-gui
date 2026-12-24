// Performance page: polls the data endpoint and draws the last two minutes as SVG lines.
// Server data only ever reaches the DOM through textContent.
(() => {
  'use strict';

  const root = document.querySelector('[data-perf]');
  if (!root) return;

  const POLL_MS = 2000;
  const MAX_BACKOFF_MS = 30000;
  const WINDOW_MS = 120000;
  const GAP_MS = 10000; // longer pauses between samples break the line and skip the rate
  const WIDTH = 600; // SVG viewBox
  const HEIGHT = 160;
  const SVG_NS = 'http://www.w3.org/2000/svg';

  // ---- formatting ----
  const whole = new Intl.NumberFormat(undefined, { maximumFractionDigits: 0 });
  const decimal = new Intl.NumberFormat(undefined, { maximumFractionDigits: 1 });
  const compact = new Intl.NumberFormat(undefined, { notation: 'compact', maximumFractionDigits: 1 });
  const num = (n) => (n >= 10000 ? compact : n < 10 ? decimal : whole).format(n);

  function scaled(n, units) {
    let i = 0;
    while (n >= 1024 && i < units.length - 1) { n /= 1024; i++; }
    return (n < 100 ? decimal : whole).format(n) + ' ' + units[i];
  }
  const bytes = (n) => scaled(n, ['B', 'KB', 'MB', 'GB', 'TB']);
  const megabytes = (n) => scaled(n, ['MB', 'GB', 'TB']);
  const byteRate = (n) => bytes(n) + '/s';

  // ---- chart definitions ----
  // get(metrics, rate) returns a number, or null when a rate cannot be computed yet.
  const opSeries = (key, label, color, dash) => ({ label, color, dash, get: (m, rate) => rate(key) });
  const gauge = (key, label, color) => ({ label, color, get: (m) => m[key] });
  const sum = (values) => (values.includes(null) ? null : values.reduce((a, b) => a + b, 0));

  const CHARTS = {
    ops: {
      format: num,
      head: (v) => { const t = sum(v); return t === null ? null : num(t) + ' ops/s'; },
      series: [
        opSeries('query', 'Query', 'var(--mv-info)'),
        opSeries('insert', 'Insert', 'var(--mv-accent)'),
        opSeries('update', 'Update', 'var(--mv-warning)'),
        opSeries('delete', 'Delete', 'var(--mv-danger)'),
        opSeries('command', 'Command', 'var(--mv-fg)'),
        opSeries('getmore', 'Get more', 'var(--mv-muted)', '5 4'),
      ],
    },
    connections: {
      format: num,
      head: (v) => num(v[0]) + ' open',
      series: [
        gauge('connCurrent', 'Open', 'var(--mv-accent)'),
        // Legend only: the capacity is so large that drawing it would flatten the open line.
        { ...gauge('connAvailable', 'Available'), hidden: true },
      ],
    },
    memory: {
      format: megabytes,
      base: 1024,
      head: (v) => megabytes(v[0]),
      series: [
        gauge('memResidentMB', 'Resident', 'var(--mv-accent)'),
        gauge('memVirtualMB', 'Virtual', 'var(--mv-info)'),
      ],
    },
    network: {
      format: byteRate,
      base: 1024,
      head: (v) => { const t = sum(v); return t === null ? null : byteRate(t); },
      series: [
        { label: 'In', color: 'var(--mv-info)', get: (m, rate) => rate('netIn') },
        { label: 'Out', color: 'var(--mv-accent)', get: (m, rate) => rate('netOut') },
      ],
    },
    clients: {
      format: num,
      head: (v) => num(v[0] + v[1]) + ' active · ' + num(v[2] + v[3]) + ' queued',
      series: [
        gauge('activeReaders', 'Active reads', 'var(--mv-info)'),
        gauge('activeWriters', 'Active writes', 'var(--mv-accent)'),
        gauge('queuedReaders', 'Queued reads', 'var(--mv-warning)'),
        gauge('queuedWriters', 'Queued writes', 'var(--mv-danger)'),
      ],
    },
  };

  function el(tag, className, text) {
    const node = document.createElement(tag);
    if (className) node.className = className;
    if (text !== undefined) node.textContent = text;
    return node;
  }

  const charts = Object.entries(CHARTS).map(([id, def]) => {
    const card = root.querySelector(`[data-chart="${id}"]`);
    const svg = card.querySelector('svg');
    const legend = card.querySelector('[data-chart-legend]');
    const series = def.series.map((s) => {
      const item = el('li', 'flex items-center gap-1.5');
      if (!s.hidden) {
        const swatch = el('span', 'h-0.5 w-3 shrink-0 rounded-full');
        swatch.style.background = s.color;
        swatch.setAttribute('aria-hidden', 'true');
        item.append(swatch);
      }
      const value = el('span', 'font-medium text-fg tabular-nums', '—');
      item.append(el('span', 'text-muted', s.label), value);
      legend.append(item);
      let path = null;
      if (!s.hidden) {
        path = document.createElementNS(SVG_NS, 'path');
        path.setAttribute('fill', 'none');
        path.setAttribute('stroke-width', '1.75');
        path.setAttribute('stroke-linecap', 'round');
        path.setAttribute('stroke-linejoin', 'round');
        path.setAttribute('vector-effect', 'non-scaling-stroke');
        if (s.dash) path.setAttribute('stroke-dasharray', s.dash);
        path.style.stroke = s.color;
        svg.append(path);
      }
      return { ...s, value, path, points: [] };
    });
    return {
      def,
      series,
      value: card.querySelector('[data-chart-value]'),
      yMax: card.querySelector('[data-y-max]'),
      yMid: card.querySelector('[data-y-mid]'),
    };
  });

  // Round the axis maximum up to 1, 2, 4, 5 or 10 times a power of ten (of the display unit).
  function axisMax(max, base) {
    if (max <= 4) return 4;
    const unit = base ? base ** Math.floor(Math.log(max) / Math.log(base)) : 1;
    const v = max / unit;
    const pow = 10 ** Math.floor(Math.log10(v));
    return [1, 2, 4, 5, 10].find((f) => f * pow >= v) * pow * unit;
  }

  function pathData(points, now, max) {
    let d = '';
    let last = null;
    let run = 0;
    const endRun = () => { if (run === 1) d += 'h0.1'; }; // a lone point still shows as a dot
    for (const [t, v] of points) {
      if (v === null) { endRun(); run = 0; last = null; continue; }
      const x = (WIDTH - ((now - t) / WINDOW_MS) * WIDTH).toFixed(1);
      const y = (HEIGHT - (v / max) * HEIGHT).toFixed(1);
      if (last === null || t - last > GAP_MS) {
        endRun();
        d += `M${x} ${y}`;
        run = 1;
      } else {
        d += `L${x} ${y}`;
        run++;
      }
      last = t;
    }
    endRun();
    return d;
  }

  let prev = null;

  function drawCharts(m) {
    const now = Date.parse(m.at);
    const dt = prev ? (now - prev.now) / 1000 : 0;
    const comparable = dt > 0 && dt * 1000 <= GAP_MS && m.uptimeSecs >= prev.m.uptimeSecs;
    const rate = (key) => (comparable && m[key] >= prev.m[key] ? (m[key] - prev.m[key]) / dt : null);

    for (const c of charts) {
      let max = 0;
      const current = c.series.map((s) => {
        const v = s.get(m, rate);
        s.value.textContent = v === null ? '—' : c.def.format(v);
        if (s.path) {
          s.points.push([now, v]);
          while (s.points[0][0] < now - WINDOW_MS) s.points.shift();
          for (const [, p] of s.points) if (p > max) max = p;
        }
        return v;
      });
      c.value.textContent = c.def.head(current) ?? '—';
      const top = axisMax(max, c.def.base);
      c.yMax.textContent = c.def.format(top);
      c.yMid.textContent = c.def.format(top / 2);
      for (const s of c.series) if (s.path) s.path.setAttribute('d', pathData(s.points, now, top));
    }
    prev = { m, now };
  }

  // ---- slow operations ----
  const opsNote = root.querySelector('[data-ops-note]');
  const opsEmpty = root.querySelector('[data-ops-empty]');
  const opsList = root.querySelector('[data-ops-list]');

  function opItem(op) {
    const item = el('li', 'grid gap-1.5 px-5 py-3 sm:px-6');
    const head = el('div', 'flex flex-wrap items-center gap-x-2.5 gap-y-1 text-sm');
    head.append(
      el('span', 'badge tabular-nums ' + (op.secsRunning >= 10 ? 'badge-red' : 'badge-amber'), num(op.secsRunning) + ' s'),
      el('code', 'code min-w-0 break-all text-fg', op.ns || op.type || 'operation'),
    );
    const meta = [
      op.opid && 'op ' + op.opid,
      op.client,
      op.plan,
    ].filter(Boolean).join(' · ');
    if (meta) head.append(el('span', 'min-w-0 text-xs break-all text-muted', meta));
    item.append(head);
    if (op.command) item.append(el('p', 'line-clamp-3 font-mono text-xs break-all text-muted', op.command));
    return item;
  }

  function drawOps(ops, error) {
    opsNote.textContent = error || '';
    opsNote.hidden = !error;
    opsEmpty.hidden = !!error || ops.length > 0;
    opsList.hidden = !!error || ops.length === 0;
    opsList.replaceChildren(...ops.map(opItem));
  }

  // ---- polling ----
  const toggle = document.querySelector('[data-perf-toggle]');
  const statusText = document.querySelector('[data-perf-status]');
  const dot = document.querySelector('[data-perf-dot]');
  const errorBox = root.querySelector('[data-perf-error]');
  const errorText = root.querySelector('[data-perf-error-text]');

  let paused = false;
  let timer = 0;
  let inflight = null; // AbortController of the running request
  let failures = 0;

  function setStatus(text, tone) {
    statusText.textContent = text;
    dot.classList.remove('bg-success', 'bg-warning', 'bg-faint');
    dot.classList.add(tone);
  }

  function showError(message) {
    errorText.textContent = message;
    errorBox.hidden = !message;
  }

  function stop() {
    clearTimeout(timer);
    if (inflight) {
      inflight.abort();
      inflight = null;
    }
  }

  async function poll() {
    clearTimeout(timer);
    if (inflight || paused || document.hidden) return;
    const request = new AbortController();
    inflight = request;
    const timeout = setTimeout(() => request.abort(), 20000);
    try {
      const res = await fetch(root.dataset.url, {
        credentials: 'same-origin',
        headers: { Accept: 'application/json' },
        cache: 'no-store',
        redirect: 'manual', // the only redirect is to the sign-in page
        signal: request.signal,
      });
      if (res.type === 'opaqueredirect' || res.status === 401) {
        paused = true;
        window.location.reload(); // lands on sign-in and comes back here afterwards
        return;
      }
      const body = await res.json().catch(() => null);
      if (inflight !== request) return; // paused or hidden meanwhile
      if (!res.ok || !body || !body.metrics) {
        const message = (body && body.error) || `Could not load metrics (status ${res.status}).`;
        fail(message, res.status === 403 || res.status === 404);
      } else {
        failures = 0;
        showError('');
        drawCharts(body.metrics);
        drawOps(body.slowOps, body.slowOpsError);
        setStatus('Live · ' + new Date().toLocaleTimeString(), 'bg-success');
        timer = setTimeout(poll, POLL_MS);
      }
    } catch {
      if (inflight === request) fail('Cannot reach MongoView. Check your network and that the server is running.', false);
    } finally {
      clearTimeout(timeout);
      if (inflight === request) inflight = null;
    }
  }

  // Permanent failures (no permission, connection gone) stop polling until the user retries.
  function fail(message, permanent) {
    if (!prev) opsNote.textContent = 'No data yet.';
    if (permanent) {
      paused = true;
      toggle.textContent = 'Retry';
      setStatus('Stopped', 'bg-faint');
      showError(message);
      return;
    }
    failures++;
    const delay = Math.min(POLL_MS * 2 ** failures, MAX_BACKOFF_MS);
    setStatus(`Retrying in ${delay / 1000} s`, 'bg-warning');
    showError(message);
    timer = setTimeout(poll, delay);
  }

  toggle.addEventListener('click', () => {
    paused = !paused;
    toggle.textContent = paused ? 'Resume' : 'Pause';
    if (paused) {
      stop();
      setStatus('Paused', 'bg-faint');
    } else {
      failures = 0;
      showError('');
      setStatus('Connecting…', 'bg-faint');
      poll();
    }
  });

  document.addEventListener('visibilitychange', () => {
    if (paused) return;
    if (document.hidden) {
      stop();
      setStatus('Paused while hidden', 'bg-faint');
    } else {
      poll();
    }
  });

  poll();
})();
