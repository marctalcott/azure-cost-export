// Small DOM, formatting and table helpers. Text from Azure is always set with
// textContent, never as HTML.

export function h(tag, attrs = {}, ...children) {
  const el = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs || {})) {
    if (v === undefined || v === null || v === false) continue;
    if (k === 'class') el.className = v;
    // Through the CSSOM: the page's Content Security Policy blocks style attributes.
    else if (k === 'style') el.style.cssText = v;
    else if (k.startsWith('on') && typeof v === 'function') el.addEventListener(k.slice(2).toLowerCase(), v);
    else if (k === 'checked' || k === 'disabled' || k === 'value' || k === 'selected') el[k] = v;
    else el.setAttribute(k, v === true ? '' : String(v));
  }
  append(el, children);
  return el;
}

function append(el, children) {
  for (const c of children.flat(Infinity)) {
    if (c === undefined || c === null || c === false) continue;
    el.append(c instanceof Node ? c : document.createTextNode(String(c)));
  }
}

export function clear(el) {
  el.replaceChildren();
  return el;
}

// ---- formatting ----

let currency = 'USD';
export function setCurrency(c) {
  if (c) currency = c;
}

export function money(v, { compact = false } = {}) {
  if (v === null || v === undefined || Number.isNaN(v)) return '—';
  const abs = Math.abs(v);
  const opts = { style: 'currency', currency };
  if (compact && abs >= 10000) Object.assign(opts, { notation: 'compact', maximumFractionDigits: 1 });
  else opts.maximumFractionDigits = abs >= 1000 ? 0 : 2;
  try {
    return new Intl.NumberFormat(undefined, opts).format(v);
  } catch {
    return `${v.toFixed(2)} ${currency}`;
  }
}

export function num(v, digits = 0) {
  if (v === null || v === undefined) return '—';
  return new Intl.NumberFormat(undefined, { maximumFractionDigits: digits }).format(v);
}

export function pct(v, digits = 0) {
  if (v === null || v === undefined) return '—';
  return `${num(v, digits)}%`;
}

export function date(v) {
  if (!v) return '—';
  const d = new Date(v.length === 10 ? `${v}T00:00:00` : v);
  if (Number.isNaN(d.getTime())) return v;
  return d.toLocaleDateString(undefined, { year: 'numeric', month: 'short', day: 'numeric' });
}

export function dateTime(v) {
  if (!v) return '—';
  const d = new Date(v);
  if (Number.isNaN(d.getTime())) return v;
  return d.toLocaleString(undefined, { month: 'short', day: 'numeric', hour: 'numeric', minute: '2-digit' });
}

export function monthLabel(period, { long = false } = {}) {
  const [y, m] = period.split('-').map(Number);
  return new Date(y, m - 1, 1).toLocaleDateString(undefined, long ? { month: 'long', year: 'numeric' } : { month: 'short' });
}

const typeNames = {
  'microsoft.compute/virtualmachines': 'Virtual machine',
  'microsoft.compute/virtualmachinescalesets': 'VM scale set',
  'microsoft.compute/disks': 'Managed disk',
  'microsoft.compute/snapshots': 'Disk snapshot',
  'microsoft.sql/servers/databases': 'SQL database',
  'microsoft.sql/servers/elasticpools': 'SQL elastic pool',
  'microsoft.web/serverfarms': 'App Service plan',
  'microsoft.web/sites': 'App Service app',
  'microsoft.dbforpostgresql/flexibleservers': 'PostgreSQL server',
  'microsoft.dbformysql/flexibleservers': 'MySQL server',
  'microsoft.cache/redis': 'Redis cache',
  'microsoft.documentdb/databaseaccounts': 'Cosmos DB account',
  'microsoft.storage/storageaccounts': 'Storage account',
  'microsoft.network/publicipaddresses': 'Public IP address',
  'microsoft.network/networkinterfaces': 'Network interface',
  'microsoft.network/loadbalancers': 'Load balancer',
  'microsoft.containerservice/managedclusters': 'AKS cluster',
  'microsoft.containerregistry/registries': 'Container registry',
};

export function typeName(t) {
  if (!t) return '';
  return typeNames[t.toLowerCase()] || t.split('/').pop();
}

// ---- report tables ----

// rows turns a report table ({columns, rows}) into objects.
export function rows(table) {
  if (!table) return [];
  return table.rows.map((r) => Object.fromEntries(table.columns.map((c, i) => [c, r[i]])));
}

export function toCSV(table) {
  const esc = (v) => {
    if (v === null || v === undefined) return '';
    const s = typeof v === 'object' ? JSON.stringify(v) : String(v);
    return /[",\n]/.test(s) ? `"${s.replace(/"/g, '""')}"` : s;
  };
  return [table.columns.map(esc).join(','), ...table.rows.map((r) => r.map(esc).join(','))].join('\n') + '\n';
}

// dataTable renders sortable rows. columns: [{key, label, num, render(row), sort(row)}].
export function dataTable(columns, data, { sortKey, desc = true, empty = 'Nothing to show.' } = {}) {
  const wrap = h('div', { class: 'table-wrap' });
  let key = sortKey;
  let descending = desc;
  const draw = () => {
    const col = columns.find((c) => c.key === key);
    const sorted = [...data];
    if (col) {
      const val = col.sort || ((r) => r[col.key]);
      sorted.sort((a, b) => {
        const x = val(a);
        const y = val(b);
        if (x === y) return 0;
        if (x === null || x === undefined) return 1;
        if (y === null || y === undefined) return -1;
        const cmp = typeof x === 'number' && typeof y === 'number' ? x - y : String(x).localeCompare(String(y));
        return descending ? -cmp : cmp;
      });
    }
    const head = h('tr', {}, columns.map((c) =>
      h('th', {
        class: c.num ? 'num' : '',
        scope: 'col',
        tabindex: 0,
        'aria-sort': c.key === key ? (descending ? 'descending' : 'ascending') : 'none',
        onclick: () => {
          if (key === c.key) descending = !descending;
          else { key = c.key; descending = !!c.num; }
          draw();
        },
        onkeydown: (e) => { if (e.key === 'Enter') e.currentTarget.click(); },
      }, c.label, c.key === key ? h('span', { class: 'arrow' }, descending ? '▼' : '▲') : null)));
    const body = sorted.length
      ? sorted.map((r) => h('tr', {}, columns.map((c) => h('td', { class: c.num ? 'num' : '' }, c.render ? c.render(r) : fmtCell(r[c.key])))))
      : [h('tr', {}, h('td', { colspan: columns.length, class: 'empty' }, empty))];
    clear(wrap).append(h('table', { class: 'data' }, h('thead', {}, head), h('tbody', {}, body)));
  };
  draw();
  return wrap;
}

function fmtCell(v) {
  if (v === null || v === undefined || v === '') return '—';
  if (typeof v === 'number') return num(v, 2);
  if (typeof v === 'object') return JSON.stringify(v);
  return String(v);
}
