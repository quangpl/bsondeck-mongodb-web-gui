// Data model page: arranges the server-rendered collection cards as a diagram on wide screens, draws the
// relationship lines and exports SVG/PNG. Database names only reach the DOM through textContent and attributes.
(() => {
  'use strict';

  const root = document.querySelector('[data-model]');
  if (!root) return;

  const SVG_NS = 'http://www.w3.org/2000/svg';
  const WIDTH = 264; // box width
  const GAP_X = 112; // between layers, room for the lines
  const GAP_Y = 32;
  const PAD = 40; // also leaves room for lines that loop outside the outermost boxes
  const MIN_ZOOM = 0.1;
  const MAX_ZOOM = 2;
  const START_ZOOM = 0.5; // the first view never shrinks text below this

  const view = root.querySelector('[data-model-view]');
  const stage = root.querySelector('[data-model-stage]');
  const bar = root.querySelector('[data-model-bar]');
  const level = root.querySelector('[data-model-level]');
  const errorBox = root.querySelector('[data-model-error]');
  const stackedClass = stage.className;

  // ---- model ----
  const nodes = Array.from(stage.querySelectorAll('[data-coll]'), (card) => ({
    card,
    name: card.dataset.coll,
    x: 0,
    y: 0,
    w: WIDTH,
    h: 0,
    headH: 0,
    rows: [], // {el, y, h}, relative to the box
    fields: new Map(), // dotted path -> row
  }));
  const byName = new Map(nodes.map((n) => [n.name, n]));
  const nodeOf = new Map(nodes.map((n) => [n.card, n]));

  const links = Array.from(root.querySelectorAll('[data-rel]'), (item) => ({
    from: byName.get(item.dataset.from),
    to: byName.get(item.dataset.to),
    field: item.dataset.field,
    many: item.dataset.many === 'true',
    fan: 0, // vertical offset at the target, so lines into one _id stay apart
    lane: 0, // how far a looping line swings out
  })).filter((l) => l.from && l.to);

  for (const node of nodes) {
    const incoming = links.filter((l) => l.to === node);
    const step = Math.min(5, 14 / Math.max(1, incoming.length - 1));
    incoming.forEach((l, i) => {
      l.fan = (i - (incoming.length - 1) / 2) * step;
      l.lane = i % 6;
    });
  }

  // ---- geometry: measured from the page, or estimated when the cards are stacked ----
  function setRows(node, place) {
    node.fields.clear();
    node.rows = Array.from(node.card.querySelectorAll('[data-row]'), (el) => {
      const row = { el, ...place(el) };
      if (el.dataset.field !== undefined) node.fields.set(el.dataset.field, row);
      return row;
    });
  }

  function measure() {
    for (const n of nodes) {
      n.w = n.card.offsetWidth;
      n.h = n.card.offsetHeight;
      n.headH = n.card.querySelector('[data-head]').offsetHeight;
      setRows(n, (el) => ({ y: el.offsetTop + n.card.clientTop, h: el.offsetHeight }));
    }
  }

  function estimate() {
    for (const n of nodes) {
      n.w = WIDTH;
      n.headH = 57;
      let y = n.headH + 7;
      setRows(n, (el) => {
        const row = { y, h: el.dataset.ref ? 40 : 24 };
        y += row.h;
        return row;
      });
      n.h = y + 7;
    }
  }

  // ---- layout ----
  // Referencing collections go left of the ones they reference; unrelated groups are packed in rows.
  function layout() {
    const out = new Map(nodes.map((n) => [n, new Set()]));
    const near = new Map(nodes.map((n) => [n, new Set()]));
    for (const { from, to } of links) {
      if (from === to) continue;
      out.get(from).add(to);
      near.get(from).add(to);
      near.get(to).add(from);
    }

    const seen = new Set();
    const groups = [];
    for (const start of nodes) {
      if (seen.has(start)) continue;
      seen.add(start);
      const members = [start];
      for (let i = 0; i < members.length; i++) {
        for (const m of near.get(members[i])) {
          if (!seen.has(m)) {
            seen.add(m);
            members.push(m);
          }
        }
      }
      groups.push(layoutGroup(members, out, near));
    }

    groups.sort((a, b) => (b.members.length > 1) - (a.members.length > 1) || b.h - a.h);
    const area = groups.reduce((sum, g) => sum + (g.w + GAP_X) * (g.h + GAP_Y), 0);
    const rowWidth = groups.reduce((max, g) => Math.max(max, g.w), Math.sqrt(area) * 1.5);
    let x = 0;
    let y = 0;
    let rowHeight = 0;
    for (const g of groups) {
      if (x > 0 && x + g.w > rowWidth) {
        x = 0;
        y += rowHeight + GAP_Y * 2;
        rowHeight = 0;
      }
      for (const n of g.members) {
        n.x += x;
        n.y += y;
      }
      x += g.w + GAP_X;
      rowHeight = Math.max(rowHeight, g.h);
    }
  }

  function layoutGroup(members, out, near) {
    // Depth-first order; edges that would close a cycle are ignored.
    const state = new Map();
    const forward = new Map(members.map((n) => [n, []]));
    const referenced = new Set();
    const order = [];
    const visit = (n) => {
      state.set(n, 'open');
      for (const m of out.get(n)) {
        if (state.get(m) === 'open') continue;
        forward.get(n).push(m);
        referenced.add(m);
        if (!state.has(m)) visit(m);
      }
      state.set(n, 'done');
      order.push(n);
    };
    for (const n of members) if (!state.has(n)) visit(n);

    const layer = new Map(members.map((n) => [n, 0]));
    for (let i = order.length - 1; i >= 0; i--) {
      const n = order[i];
      for (const m of forward.get(n)) layer.set(m, Math.max(layer.get(m), layer.get(n) + 1));
    }
    // Move collections nobody references next to what they point at.
    for (const n of order) {
      const targets = forward.get(n);
      if (!referenced.has(n) && targets.length) layer.set(n, Math.min(...targets.map((m) => layer.get(m))) - 1);
    }

    const layers = [];
    for (const n of members) (layers[layer.get(n)] ||= []).push(n);
    const columns = layers.filter(Boolean);

    // Order each layer by the average position of its neighbours to reduce crossings.
    const pos = new Map();
    const index = (column) => column.forEach((n, i) => pos.set(n, i - (column.length - 1) / 2));
    columns.forEach(index);
    for (let sweep = 0; sweep < 4; sweep++) {
      for (const column of sweep % 2 ? [...columns].reverse() : columns) {
        const weight = new Map(column.map((n) => {
          const others = [...near.get(n)].filter((m) => layer.get(m) !== layer.get(n));
          return [n, others.length ? others.reduce((s, m) => s + pos.get(m), 0) / others.length : pos.get(n)];
        }));
        column.sort((a, b) => weight.get(a) - weight.get(b));
        index(column);
      }
    }

    // A crowded layer wraps into several columns instead of one very tall one.
    const area = members.reduce((sum, n) => sum + (n.w + GAP_X) * (n.h + GAP_Y), 0);
    // 1.5: a wrapped column sits between a box and what it references, so wrap late.
    const maxHeight = members.reduce((max, n) => Math.max(max, n.h), Math.sqrt(area) * 1.5);
    const stacks = [];
    let x = 0;
    for (const column of columns) {
      let stack = null;
      for (const n of column) {
        if (!stack || stack.h + GAP_Y + n.h > maxHeight) {
          if (stack) x += WIDTH + GAP_X / 2;
          stack = { items: [], h: -GAP_Y };
          stacks.push(stack);
        }
        n.x = x;
        n.y = stack.h + GAP_Y;
        stack.items.push(n);
        stack.h += GAP_Y + n.h;
      }
      x += WIDTH + GAP_X;
    }
    const height = stacks.reduce((max, s) => Math.max(max, s.h), 0);
    for (const s of stacks) for (const n of s.items) n.y += Math.round((height - s.h) / 2);
    return { members, w: x - GAP_X, h: height };
  }

  // ---- remembered positions ----
  const storeKey = 'mv-model:' + JSON.stringify([root.dataset.conn, root.dataset.db]);

  function savedPositions() {
    try {
      const list = JSON.parse(localStorage.getItem(storeKey));
      return new Map(list.filter(([, x, y]) => Number.isFinite(x) && Number.isFinite(y)).map(([name, x, y]) => [name, { x, y }]));
    } catch {
      return new Map(); // nothing stored, unreadable, or storage unavailable
    }
  }

  function save() {
    try {
      localStorage.setItem(storeKey, JSON.stringify(nodes.map((n) => [n.name, Math.round(n.x), Math.round(n.y)])));
    } catch { /* storage unavailable */ }
  }

  function arrange() {
    layout();
    const saved = savedPositions();
    const known = nodes.filter((n) => saved.has(n.name));
    if (!known.length) return;
    for (const n of known) Object.assign(n, saved.get(n.name));
    // Collections added since the last visit go in rows below, clear of the arranged ones.
    const left = Math.min(...known.map((n) => n.x));
    let y = Math.max(...known.map((n) => n.y + n.h)) + GAP_Y * 2;
    let rowHeight = 0;
    nodes.filter((n) => !saved.has(n.name)).forEach((n, i) => {
      if (i && i % 4 === 0) {
        y += rowHeight + GAP_Y;
        rowHeight = 0;
      }
      n.x = left + (i % 4) * (WIDTH + GAP_X);
      n.y = y;
      rowHeight = Math.max(rowHeight, n.h);
    });
  }

  function bounds() {
    const x = Math.min(...nodes.map((n) => n.x));
    const y = Math.min(...nodes.map((n) => n.y));
    return {
      x,
      y,
      w: Math.max(...nodes.map((n) => n.x + n.w)) - x,
      h: Math.max(...nodes.map((n) => n.y + n.h)) - y,
    };
  }

  // ---- lines ----
  const anchorY = (n, path) => {
    const row = n.fields.get(path);
    return n.y + (row ? row.y + Math.min(row.h, 24) / 2 : n.headH / 2);
  };

  // From the referencing field to the target's _id. A bar marks one target, a fork a list of them.
  function route({ from: a, to: b, field, many, fan, lane }) {
    let out; // direction the line leaves the source: 1 right, -1 left
    let into; // the side of the target it arrives on
    if (a !== b && b.x >= a.x + a.w + 24) [out, into] = [1, -1];
    else if (a !== b && a.x >= b.x + b.w + 24) [out, into] = [-1, 1];
    else out = into = 1; // self reference or boxes above each other: loop round the right side
    const sx = out > 0 ? a.x + a.w : a.x;
    const tx = into > 0 ? b.x + b.w : b.x;
    const sy = anchorY(a, field);
    const ty = anchorY(b, '_id') + fan;
    let c1;
    let c2;
    if (out === into) {
      c1 = c2 = Math.max(sx, tx) + 48 + lane * 14;
    } else {
      const reach = Math.max(40, Math.abs(tx - sx) / 2) + lane * 6;
      c1 = sx + out * reach;
      c2 = tx + into * reach;
    }
    const end = many
      ? `M${tx + into * 12} ${ty}L${tx} ${ty - 7}M${tx + into * 12} ${ty}L${tx} ${ty + 7}`
      : `M${tx + into * 9} ${ty - 6}v12`;
    return { d: `M${sx} ${sy}C${c1} ${sy} ${c2} ${ty} ${tx} ${ty}${end}`, sx, sy };
  }

  function svgEl(parent, tag, attrs, text) {
    const node = document.createElementNS(SVG_NS, tag);
    for (const [name, value] of Object.entries(attrs)) node.setAttribute(name, value);
    if (text !== undefined) node.textContent = text;
    if (parent) parent.append(node);
    return node;
  }

  const lines = svgEl(null, 'svg', { width: 1, height: 1, 'aria-hidden': 'true' });
  lines.style.cssText = 'position:absolute;left:0;top:0;overflow:visible;pointer-events:none';
  for (const l of links) {
    l.group = svgEl(lines, 'g', { fill: 'none', stroke: 'currentColor', 'stroke-width': 1.5, 'stroke-linecap': 'round' });
    l.path = svgEl(l.group, 'path', {});
    l.dot = svgEl(l.group, 'circle', { r: 2.5, fill: 'currentColor' });
    l.group.style.color = 'var(--mv-faint)';
  }

  function draw() {
    for (const n of nodes) {
      n.card.style.left = n.x + 'px';
      n.card.style.top = n.y + 'px';
    }
    for (const l of links) {
      const { d, sx, sy } = route(l);
      l.path.setAttribute('d', d);
      l.dot.setAttribute('cx', sx);
      l.dot.setAttribute('cy', sy);
    }
  }

  function highlight(node) {
    const mine = node ? links.filter((l) => l.from === node || l.to === node) : [];
    const related = new Set(mine.flatMap((l) => [l.from, l.to]));
    for (const n of nodes) {
      n.card.style.opacity = mine.length && !related.has(n) ? '0.4' : '';
      for (const row of n.rows) row.el.classList.remove('bg-accent-soft');
    }
    for (const l of links) {
      const on = mine.includes(l);
      l.group.style.color = on ? 'var(--mv-accent)' : 'var(--mv-faint)';
      l.group.style.opacity = mine.length && !on ? '0.15' : '';
      l.group.setAttribute('stroke-width', on ? 2 : 1.5);
      if (on) {
        l.from.fields.get(l.field)?.el.classList.add('bg-accent-soft');
        l.to.fields.get('_id')?.el.classList.add('bg-accent-soft');
      }
    }
  }

  // ---- pan and zoom ----
  const pan = { x: 0, y: 0, k: 1 };
  const clampZoom = (k) => Math.min(MAX_ZOOM, Math.max(MIN_ZOOM, k));

  function applyPan() {
    stage.style.transform = `translate(${pan.x}px, ${pan.y}px) scale(${pan.k})`;
    level.textContent = Math.round(pan.k * 100) + '%';
  }

  function zoom(factor, cx = view.clientWidth / 2, cy = view.clientHeight / 2) {
    const k = clampZoom(pan.k * factor);
    pan.x = cx - (cx - pan.x) * (k / pan.k);
    pan.y = cy - (cy - pan.y) * (k / pan.k);
    pan.k = k;
    applyPan();
  }

  // Centres the diagram, or shows its top left corner when it does not fit at the smallest allowed zoom.
  function fit(smallest = MIN_ZOOM) {
    const b = bounds();
    pan.k = Math.max(smallest, clampZoom(Math.min(1, (view.clientWidth - 2 * PAD) / b.w, (view.clientHeight - 2 * PAD) / b.h)));
    pan.x = Math.max(PAD, (view.clientWidth - b.w * pan.k) / 2) - b.x * pan.k;
    pan.y = Math.max(PAD, (view.clientHeight - b.h * pan.k) / 2) - b.y * pan.k;
    applyPan();
  }

  function reveal(n) {
    const shift = (start, size, room) => {
      if (start < PAD) return PAD - start;
      return start + size > room - PAD ? -Math.min(start + size - room + PAD, start - PAD) : 0;
    };
    pan.x += shift(n.x * pan.k + pan.x, n.w * pan.k, view.clientWidth);
    pan.y += shift(n.y * pan.k + pan.y, n.h * pan.k, view.clientHeight);
    applyPan();
  }

  // ---- diagram / stacked cards ----
  const wide = window.matchMedia('(min-width: 768px)');
  let active = false;
  let top = 0; // z-index of the box moved last

  function refresh() {
    if (!active) return;
    measure();
    arrange();
    draw();
    fit(START_ZOOM);
  }

  function setMode() {
    active = wide.matches;
    bar.hidden = !active;
    view.className = active ? 'relative h-[70vh] min-h-[26rem] cursor-grab touch-none overflow-clip rounded-2xl border border-border bg-bg-subtle select-none' : '';
    stage.className = active ? 'absolute top-0 left-0 origin-top-left' : stackedClass;
    for (const n of nodes) {
      n.card.classList.toggle('absolute', active);
      n.card.classList.toggle('cursor-move', active);
      if (active) {
        n.card.style.width = WIDTH + 'px';
        n.card.tabIndex = 0;
      } else {
        n.card.removeAttribute('style');
        n.card.removeAttribute('tabindex');
      }
    }
    if (active) {
      stage.prepend(lines);
      refresh();
      document.fonts.ready.then(refresh); // row heights can change once the web font arrives
    } else {
      highlight(null);
      lines.remove();
      stage.removeAttribute('style');
    }
  }

  // ---- input ----
  let drag = null;
  let suppressClick = false;

  function moveTo(n, x, y) {
    n.x = x;
    n.y = y;
    draw();
  }

  view.addEventListener('pointerdown', (e) => {
    if (!active || e.button !== 0 || drag) return;
    const card = e.target.closest('[data-coll]');
    const node = card ? nodeOf.get(card) : null;
    const origin = node || pan;
    drag = { id: e.pointerId, node, px: e.clientX, py: e.clientY, x: origin.x, y: origin.y, moved: false };
  });

  function endDrag() {
    if (drag.moved) {
      if (drag.node) save();
      suppressClick = true; // a drag that started on a link must not follow it
      setTimeout(() => { suppressClick = false; });
    }
    drag = null;
  }

  window.addEventListener('pointermove', (e) => {
    if (!drag || e.pointerId !== drag.id) return;
    if (!e.buttons) { endDrag(); return; } // released outside the window
    const dx = e.clientX - drag.px;
    const dy = e.clientY - drag.py;
    if (!drag.moved) {
      if (Math.hypot(dx, dy) < 4) return;
      drag.moved = true;
      if (drag.node) drag.node.card.style.zIndex = ++top;
    }
    if (drag.node) {
      moveTo(drag.node, drag.x + dx / pan.k, drag.y + dy / pan.k);
    } else {
      pan.x = drag.x + dx;
      pan.y = drag.y + dy;
      applyPan();
    }
  });

  for (const type of ['pointerup', 'pointercancel']) {
    window.addEventListener(type, (e) => { if (drag && e.pointerId === drag.id) endDrag(); });
  }

  view.addEventListener('click', (e) => {
    if (suppressClick) {
      e.preventDefault();
      e.stopPropagation();
    }
  }, true);

  view.addEventListener('dragstart', (e) => { if (active) e.preventDefault(); });

  view.addEventListener('wheel', (e) => {
    if (!active || !(e.ctrlKey || e.metaKey)) return; // a plain wheel scrolls the page
    e.preventDefault();
    const delta = e.deltaY * (e.deltaMode === 1 ? 16 : 1);
    const box = view.getBoundingClientRect();
    zoom(Math.exp(-Math.max(-50, Math.min(50, delta)) * 0.005), e.clientX - box.left - view.clientLeft, e.clientY - box.top - view.clientTop);
  }, { passive: false });

  const ARROWS = { ArrowLeft: [-1, 0], ArrowRight: [1, 0], ArrowUp: [0, -1], ArrowDown: [0, 1] };

  view.addEventListener('keydown', (e) => {
    const n = active && nodeOf.get(e.target);
    const dir = ARROWS[e.key];
    if (!n || !dir || e.ctrlKey || e.metaKey || e.altKey) return;
    e.preventDefault();
    const step = e.shiftKey ? 50 : 10;
    n.card.style.zIndex = ++top;
    moveTo(n, n.x + dir[0] * step, n.y + dir[1] * step);
    reveal(n);
    save();
  });

  const focusedNode = () => nodeOf.get(document.activeElement?.closest('[data-coll]')) || null;

  for (const n of nodes) {
    n.card.addEventListener('pointerenter', () => { if (active && !drag) highlight(n); });
    n.card.addEventListener('pointerleave', () => { if (active && !drag) highlight(focusedNode()); });
    n.card.addEventListener('focusin', (e) => {
      if (!active) return;
      highlight(n);
      if (e.target.matches(':focus-visible')) reveal(n);
    });
    n.card.addEventListener('focusout', (e) => { if (active && !n.card.contains(e.relatedTarget)) highlight(null); });
  }

  bar.addEventListener('click', (e) => {
    const action = e.target.closest('[data-model-zoom]')?.dataset.modelZoom;
    if (action === 'in') zoom(1.25);
    else if (action === 'out') zoom(0.8);
    else if (action === 'fit') fit();
    else if (action === 'reset') {
      try {
        localStorage.removeItem(storeKey);
      } catch { /* storage unavailable */ }
      layout();
      draw();
      fit(START_ZOOM);
    }
  });

  // ---- export ----
  const SANS = 'ui-sans-serif, system-ui, -apple-system, "Segoe UI", sans-serif';
  const MONO = 'ui-monospace, SFMono-Regular, Menlo, Consolas, monospace';
  const ruler = document.createElement('canvas').getContext('2d');

  // Characters XML cannot carry would make the whole file unreadable.
  const xmlSafe = (s) => s.replace(/[^\t\n\r\u0020-\uD7FF\uE000-\uFFFD\u{10000}-\u{10FFFF}]/gu, '\uFFFD');

  // Adds one line of text, shortened with an ellipsis to fit; returns the width used.
  function label(parent, text, x, y, room, { size = 12, family = SANS, weight = 400, fill, anchor = 'start' }) {
    ruler.font = `${weight} ${size}px ${family}`;
    let shown = xmlSafe(text);
    if (ruler.measureText(shown).width > room) {
      const chars = Array.from(shown);
      do chars.pop(); while (chars.length && ruler.measureText(chars.join('') + '…').width > room);
      shown = chars.join('') + '…';
    }
    svgEl(parent, 'text', { x, y, fill, 'font-family': family, 'font-size': size, 'font-weight': weight, 'text-anchor': anchor }, shown);
    return ruler.measureText(shown).width;
  }

  function buildSVG() {
    if (!active) {
      estimate();
      arrange();
    }
    const style = getComputedStyle(document.documentElement);
    const color = (name) => style.getPropertyValue('--mv-' + name).trim();
    const b = bounds();
    const margin = 48 + 14 * links.reduce((max, l) => Math.max(max, l.lane + 1), 0);
    const width = Math.ceil(b.w + 2 * margin);
    const height = Math.ceil(b.h + 2 * margin);
    const svg = svgEl(null, 'svg', { width, height, viewBox: `${b.x - margin} ${b.y - margin} ${width} ${height}` });
    svg.setAttributeNS('http://www.w3.org/XML/1998/namespace', 'xml:space', 'preserve');
    svgEl(svg, 'rect', { x: b.x - margin, y: b.y - margin, width, height, fill: color('bg') });

    for (const l of links) {
      const { d, sx, sy } = route(l);
      svgEl(svg, 'path', { d, fill: 'none', stroke: color('faint'), 'stroke-width': 1.5, 'stroke-linecap': 'round' });
      svgEl(svg, 'circle', { cx: sx, cy: sy, r: 2.5, fill: color('faint') });
    }

    for (const n of nodes) {
      const g = svgEl(svg, 'g', { transform: `translate(${n.x} ${n.y})` });
      const box = { width: n.w, height: n.h, rx: 14 };
      svgEl(g, 'rect', { ...box, fill: color('surface') });
      svgEl(g, 'path', { d: `M0 ${n.headH}V14Q0 0 14 0H${n.w - 14}Q${n.w} 0 ${n.w} 14V${n.headH}Z`, fill: color('bg-subtle') });
      svgEl(g, 'path', { d: `M0 ${n.headH}H${n.w}`, stroke: color('border') });
      svgEl(g, 'rect', { ...box, fill: 'none', stroke: color('border-strong') });
      label(g, n.name, 12, 25, n.w - 24, { size: 14, weight: 600, fill: color('fg') });
      label(g, n.card.querySelector('[data-sub]').textContent, 12, 43, n.w - 24, { fill: color('muted') });

      for (const { el, y } of n.rows) {
        const { name, depth, type, presence, ref, error } = el.dataset;
        if (name === undefined) {
          label(g, el.textContent, 12, y + 16, n.w - 24, { fill: color(error === undefined ? 'muted' : 'danger') });
          continue;
        }
        const x = 12 + Math.min(Number(depth), 3) * 12;
        label(g, presence, n.w - 12, y + 16, 44, { fill: color('faint'), anchor: 'end' });
        const typeWidth = label(g, type, n.w - 62, y + 16, 90, { family: MONO, fill: color('muted'), anchor: 'end' });
        label(g, name, x, y + 16, n.w - 70 - typeWidth - x, { family: MONO, fill: color('fg') });
        if (ref) label(g, '→ ' + ref, x, y + 32, n.w - 12 - x, { fill: color('accent') });
      }
    }
    return { xml: new XMLSerializer().serializeToString(svg), width, height };
  }

  const fileName = (ext) => `${root.dataset.db}-data-model.${ext}`;

  function download(blob, name) {
    const a = document.createElement('a');
    a.href = URL.createObjectURL(blob);
    a.download = name;
    document.body.append(a);
    a.click();
    a.remove();
    setTimeout(() => URL.revokeObjectURL(a.href), 10000);
  }

  function exportPNG() {
    const { xml, width, height } = buildSVG();
    const fail = () => { errorBox.hidden = false; };
    const image = new Image();
    image.onerror = fail;
    image.onload = () => {
      // Twice the size for sharp text, within what browsers allow a canvas to be.
      const scale = Math.min(2, 8192 / width, 8192 / height, Math.sqrt(32e6 / (width * height)));
      const canvas = document.createElement('canvas');
      canvas.width = Math.floor(width * scale);
      canvas.height = Math.floor(height * scale);
      canvas.getContext('2d').drawImage(image, 0, 0, canvas.width, canvas.height);
      canvas.toBlob((blob) => (blob ? download(blob, fileName('png')) : fail()), 'image/png');
    };
    image.src = 'data:image/svg+xml;charset=utf-8,' + encodeURIComponent(xml); // the CSP allows data: images only
  }

  for (const button of document.querySelectorAll('[data-model-export]')) {
    button.hidden = false;
    button.addEventListener('click', () => {
      errorBox.hidden = true;
      if (button.dataset.modelExport === 'png') exportPNG();
      else download(new Blob([buildSVG().xml], { type: 'image/svg+xml' }), fileName('svg'));
    });
  }

  wide.addEventListener('change', setMode);
  setMode();
})();
