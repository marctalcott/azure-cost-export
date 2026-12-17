// Two chart forms, each one series in one color: horizontal bars for comparing
// categories, and columns for spend by month. Both carry a hover/focus tooltip and a
// table view, so no value depends on hovering.
import { h, clear } from './ui.js';

const SVG = 'http://www.w3.org/2000/svg';
// tip is the one tooltip element the charts share.
const tip = () => document.getElementById('tooltip');

// s creates an SVG (drawing) element, the way h() creates an HTML one.
function s(tag, attrs = {}, ...children) {
  const el = document.createElementNS(SVG, tag);
  for (const [k, v] of Object.entries(attrs)) if (v !== undefined && v !== null) el.setAttribute(k, String(v));
  for (const c of children) el.append(c instanceof Node ? c : document.createTextNode(String(c)));
  return el;
}

// showTip puts the value first and the label second, at the pointer or the element.
function showTip(e, value, label) {
  const t = tip();
  clear(t).append(h('div', { class: 'tt-value' }, value), h('div', { class: 'tt-label' }, label));
  t.hidden = false;
  let x;
  let y;
  if (e.clientX !== undefined && e.type.startsWith('pointer')) {
    x = e.clientX;
    y = e.clientY;
  } else {
    const r = e.currentTarget.getBoundingClientRect();
    x = r.left + r.width / 2;
    y = r.top;
  }
  const w = t.offsetWidth;
  t.style.left = `${Math.min(window.innerWidth - w - 8, Math.max(8, x + 12))}px`;
  t.style.top = `${Math.max(8, y - t.offsetHeight - 10)}px`;
}

// hideTip hides the tooltip.
function hideTip() {
  tip().hidden = true;
}

// tooltipOn shows a tooltip while the mouse or keyboard focus is on an element.
function tooltipOn(el, value, label) {
  el.addEventListener('pointermove', (e) => showTip(e, value, label));
  el.addEventListener('pointerleave', hideTip);
  el.addEventListener('focus', (e) => showTip(e, value, label));
  el.addEventListener('blur', hideTip);
}

// tableView is the "Show as a table" section under a chart.
function tableView(items, format, labelHead, valueHead) {
  return h('details', { class: 'table-view' },
    h('summary', {}, 'Show as a table'),
    h('table', { class: 'data' },
      h('thead', {}, h('tr', {}, h('th', {}, labelHead), h('th', { class: 'num' }, valueHead))),
      h('tbody', {}, items.map((it) => h('tr', {}, h('td', {}, it.fullLabel || it.label), h('td', { class: 'num' }, format(it.value)))))));
}

// hbars: one bar per item, value printed at the bar's end. An item with onClick is a
// button (used to jump to a report).
export function hbars(items, { format, labelHead = 'Item', valueHead = 'Value' }) {
  const max = Math.max(0, ...items.map((i) => i.value || 0));
  const list = h('div', { class: 'hbars', role: 'list' }, items.map((it) => {
    const w = max > 0 ? Math.max(0.5, ((it.value || 0) / max) * 100) : 0;
    const row = h(it.onClick ? 'button' : 'div', {
      class: 'hbar',
      role: 'listitem',
      onclick: it.onClick,
      'aria-label': `${it.label}: ${format(it.value)}`,
      tabindex: it.onClick ? undefined : 0,
    },
    h('span', { class: 'hbar-label', title: it.label }, it.label),
    h('span', { class: 'hbar-track' },
      h('span', { class: 'hbar-fill', style: `width: calc((100% - 90px) * ${w / 100})` }),
      h('span', { class: 'hbar-value' }, format(it.value))));
    tooltipOn(row, format(it.value), it.note ? `${it.label} · ${it.note}` : it.label);
    return row;
  }));
  return h('div', {}, list, tableView(items, format, labelHead, valueHead));
}

// niceTicks picks 3 to 5 round tick values from 0 to at least max.
function niceTicks(max) {
  if (max <= 0) return [0, 1];
  const raw = max / 4;
  const mag = 10 ** Math.floor(Math.log10(raw));
  const step = [1, 2, 2.5, 5, 10].map((m) => m * mag).find((st) => st >= raw);
  const ticks = [];
  for (let v = 0; v < max + step * 0.999; v += step) ticks.push(Number(v.toPrecision(12)));
  return ticks;
}

// columns: one column per item (such as a month), on a y axis with round ticks. Only
// the latest column is labeled; the rest are in the tooltip and the table view. An item
// marked partial (a month still in progress) is drawn as an outline.
export function columns(items, { format, tickFormat, height = 220, labelHead = 'Month', valueHead = 'Cost' }) {
  const box = h('div', {});
  // draw draws the chart to fit the space it has.
  const draw = () => {
    const width = Math.max(320, box.clientWidth || 640);
    const left = 56;
    const right = 12;
    const top = 22;
    const bottom = 38;
    const plotW = width - left - right;
    const plotH = height - top - bottom;
    const ticks = niceTicks(Math.max(0, ...items.map((i) => i.value || 0)));
    const yMax = ticks[ticks.length - 1] || 1;
    // y turns a value into a height on the chart. SVG counts down from the top.
    const y = (v) => top + plotH - (v / yMax) * plotH;
    const slot = plotW / Math.max(items.length, 1);
    const barW = Math.min(24, slot * 0.6);
    const svg = s('svg', { class: 'chart', width, height, role: 'img', 'aria-label': `${valueHead} by ${labelHead.toLowerCase()}` });
    for (const t of ticks) {
      svg.append(s('line', { class: t === 0 ? 'baseline' : 'gridline', x1: left, x2: width - right, y1: y(t), y2: y(t) }));
      svg.append(s('text', { x: left - 8, y: y(t) + 4, 'text-anchor': 'end' }, tickFormat(t)));
    }
    items.forEach((it, i) => {
      const cx = left + slot * i + slot / 2;
      const x = cx - barW / 2;
      const yTop = y(it.value || 0);
      const hgt = top + plotH - yTop;
      const r = Math.min(4, barW / 2, hgt);
      // Rounded at the data end, square at the baseline.
      const d = hgt <= 0 ? '' : `M${x},${top + plotH} V${yTop + r} Q${x},${yTop} ${x + r},${yTop} H${x + barW - r} Q${x + barW},${yTop} ${x + barW},${yTop + r} V${top + plotH} Z`;
      const hit = s('rect', { class: 'hit', x: left + slot * i, y: top, width: slot, height: plotH, tabindex: 0, 'aria-label': `${it.fullLabel}: ${format(it.value)}` });
      const col = s('path', { class: it.partial ? 'col partial' : 'col', d });
      hit.addEventListener('pointerenter', () => col.classList.add('hover'));
      hit.addEventListener('pointerleave', () => col.classList.remove('hover'));
      tooltipOn(hit, format(it.value), it.fullLabel + (it.partial ? ' (so far)' : ''));
      svg.append(hit, col);
      svg.append(s('text', { x: cx, y: height - bottom + 16, 'text-anchor': 'middle' }, it.label));
      if (it.partial) svg.append(s('text', { x: cx, y: height - bottom + 30, 'text-anchor': 'middle' }, 'to date'));
      if (i === items.length - 1) svg.append(s('text', { class: 'value', x: cx, y: yTop - 6, 'text-anchor': 'middle' }, format(it.value)));
    });
    clear(box).append(svg);
  };
  let drawnWidth = -1;
  // redraw draws again only when the width has changed.
  const redraw = () => {
    if (box.clientWidth !== drawnWidth) {
      drawnWidth = box.clientWidth;
      draw();
    }
  };
  requestAnimationFrame(redraw);
  new ResizeObserver(redraw).observe(box);
  return h('div', {}, box, tableView(items, format, labelHead, valueHead));
}
