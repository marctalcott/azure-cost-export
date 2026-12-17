// Azure Cost Explorer: a guided setup (connect, directory, subscriptions, cost data,
// load) and five reports.
import { h, clear, rows, toCSV, dataTable, money, num, pct, date, dateTime, monthLabel, typeName, setCurrency } from './ui.js';
import { hbars, columns } from './charts.js';

const root = document.getElementById('app');

const state = {
  server: null, // GET /api/state
  view: 'overview',
  subFilter: '', // one subscription id, or '' for all selected
  counts: {}, // findings per report, for the sidebar
};

// api sends a request to the engine and returns the answer, or throws its error message.
// An async function runs without freezing the window; await waits for its result.
async function api(method, path, body) {
  const r = await window.azcost.api(method, path, body);
  if (!r.ok) throw new Error(r.data?.error || `The request failed (${r.status}).`);
  return r.data;
}

// refreshState asks the engine for the settings and sign-in, and updates the bar at the
// top.
async function refreshState() {
  state.server = await api('GET', '/api/state');
  drawAccountBar();
  return state.server;
}

// drawAccountBar shows which account Azure is read with, above every page.
function drawAccountBar() {
  const { signedIn, account, method } = state.server;
  const bar = clear(document.getElementById('account-bar'));
  bar.hidden = false;
  bar.classList.toggle('signed-out', !signedIn);
  if (!signedIn || !account) {
    bar.append(h('strong', {}, 'Not signed in to Azure'));
    return;
  }
  const name = account.name || account.username;
  bar.append(
    h('span', { class: 'avatar' }, initials(name)),
    h('span', {}, 'Signed in as ', h('strong', {}, name)),
    h('span', { class: 'detail' }, [name !== account.username && account.username, method === 'cli' ? 'Azure CLI' : 'browser sign-in'].filter(Boolean).join(' · ')));
}

// ---------- start ----------

// boot runs when the window opens and picks the first page: a load in progress, the
// reports if there is data, or the setup step still needed.
async function boot() {
  try {
    const s = await refreshState();
    if (s.sync?.running) return showSetup('load');
    if (s.hasData && s.config.subscriptions?.length) return showDashboard('overview');
    if (!s.signedIn) return showSetup('connect');
    return showSetup(s.config.tenantId ? 'subscriptions' : 'directory');
  } catch (err) {
    clear(root).append(h('div', { class: 'setup' }, h('div', { class: 'panel' },
      h('h1', {}, 'Azure Cost Explorer could not start'),
      h('div', { class: 'panel-body' }, h('div', { class: 'callout error' }, err.message)))));
  } finally {
    window.__ready = true;
  }
}

// For screenshots: window.__show('overview') or __show('setup-connect').
window.__show = async (v) => {
  if (!state.server) return; // start-up failed; its error is on screen
  window.__busy = true;
  try {
    if (v.startsWith('setup-')) await showSetup(v.slice(6));
    else await showDashboard(v);
  } finally {
    window.__busy = false;
  }
};

// ---------- setup ----------

const STEPS = [
  ['connect', 'Connect'],
  ['directory', 'Directory'],
  ['subscriptions', 'Subscriptions'],
  ['costs', 'Cost data'],
  ['load', 'Load'],
];

// Choices made during setup, kept until they are saved.
const draft = { tenants: null, subs: null, selected: null, billing: null, costSource: null, billingScope: '', months: 3, metricDays: 30 };

// showSetup replaces the page with one setup step, such as 'connect' or 'costs'.
async function showSetup(step) {
  const idx = STEPS.findIndex(([k]) => k === step);
  const stepper = h('ol', { class: 'steps' }, STEPS.map(([, label], i) =>
    h('li', { class: i < idx ? 'done' : i === idx ? 'current' : '' }, h('span', { class: 'dot' }, i < idx ? '✓' : String(i + 1)), label)));
  const panel = h('section', { class: 'panel' });
  clear(root).append(h('div', { class: 'setup' },
    h('div', { class: 'setup-brand' }, h('span', { class: 'brand-mark' }), 'Azure Cost Explorer'),
    stepper, panel));
  const steps = { connect: stepConnect, directory: stepDirectory, subscriptions: stepSubscriptions, costs: stepCosts, load: stepLoad };
  await steps[step](panel);
}

// errorBox is a red box showing an error.
function errorBox(err) {
  return h('div', { class: 'callout error', role: 'alert' }, err.message || String(err));
}

// waiting is a spinner with a message.
function waiting(text) {
  return h('div', { class: 'waiting', role: 'status' }, h('span', { class: 'spinner' }), h('span', {}, text));
}

// actions is the row of buttons under a step: Back on the left, the rest on the right.
function actions(back, ...right) {
  return h('div', { class: 'panel-actions' },
    back ? h('button', { class: 'btn', onclick: back }, 'Back') : h('span'),
    h('div', { class: 'right' }, right));
}

// initials makes up to two letters from a name, for the round badge.
function initials(name) {
  return (name || '?').split(/\s+/).map((w) => w[0]).slice(0, 2).join('').toUpperCase();
}

// stepConnect is setup step 1: sign in to Azure, or carry on with the current account.
async function stepConnect(panel) {
  const s = state.server;
  const body = h('div', { class: 'panel-body' });
  panel.append(
    h('h1', {}, 'Connect to Azure'),
    h('p', { class: 'lead' }, 'Azure Cost Explorer reads your costs, resources and usage to find savings. It only reads: it never changes anything in Azure.'),
    body);

  // signIn signs in, then goes to the next step or shows what went wrong.
  const signIn = async (method) => {
    clear(body).append(waiting(method === 'browser'
      ? 'Finish signing in in the browser window that just opened. This page continues on its own.'
      : 'Checking your Azure CLI sign-in…'));
    try {
      await api('POST', '/api/signin', { method });
      await refreshState();
      showSetup('directory');
    } catch (err) {
      draw(err);
    }
  };

  // draw shows the current account, or the two ways to sign in.
  const draw = (err) => {
    clear(body);
    if (err) body.append(errorBox(err));
    if (s.signedIn && s.account && !err) {
      body.append(h('div', { class: 'account' },
        h('span', { class: 'avatar' }, initials(s.account.name)),
        h('div', {}, h('div', { style: 'font-weight:600' }, s.account.name || s.account.username),
          h('div', { class: 'muted small' }, `${s.account.username} · signed in with ${s.method === 'cli' ? 'the Azure CLI' : 'your browser'}`))));
      body.append(actions(null,
        h('button', { class: 'btn', onclick: async () => { await api('POST', '/api/signout'); await refreshState(); showSetup('connect'); } }, 'Use another account'),
        h('button', { class: 'btn primary', onclick: () => showSetup('directory') }, 'Continue')));
      return;
    }
    body.append(h('div', { class: 'choices' },
      h('button', { class: 'choice', onclick: () => signIn('browser') },
        h('div', {}, h('div', { class: 'title' }, 'Sign in with Microsoft'),
          h('div', { class: 'desc' }, 'Opens your browser to sign in with your work account, including multi-factor authentication. You sign in again each time the app starts.'))),
      h('button', { class: 'choice', onclick: () => signIn('cli') },
        h('div', {}, h('div', { class: 'title' }, 'Use my Azure CLI sign-in'),
          h('div', { class: 'desc' }, 'Uses the account you signed in to with az login. Nothing to type, and it lasts between sessions.')))));
    body.append(h('p', { class: 'muted small' },
      'You need Reader on the subscriptions to analyze, and Cost Management Reader (or a billing reader role) to see their costs.'));
  };
  draw();
}

// stepDirectory is setup step 2: choose the directory (tenant) to analyze.
async function stepDirectory(panel) {
  const s = state.server;
  const body = h('div', { class: 'panel-body' }, waiting('Finding your directories…'));
  panel.append(h('h1', {}, 'Choose a directory'),
    h('p', { class: 'lead' }, 'A directory (Microsoft Entra tenant) holds your organization\'s subscriptions. Choose the one to analyze.'), body);
  let tenants;
  try {
    tenants = draft.tenants = await api('GET', '/api/tenants');
  } catch (err) {
    clear(body).append(errorBox(err), actions(() => showSetup('connect')));
    return;
  }
  let chosen = s.config.tenantId || s.account?.tenantId || tenants[0]?.tenantId;
  const list = h('div', { class: 'choices' });
  // drawList draws the directories, marking the chosen one.
  const drawList = () => clear(list).append(...tenants.map((t) =>
    h('label', { class: `choice${t.tenantId === chosen ? ' selected' : ''}` },
      h('input', { type: 'radio', name: 'tenant', checked: t.tenantId === chosen, onchange: () => { chosen = t.tenantId; drawList(); } }),
      h('div', {}, h('div', { class: 'title' }, t.displayName), h('div', { class: 'desc' }, t.defaultDomain || t.tenantId)))));
  drawList();
  const status = h('div');
  // next signs in to the chosen directory and goes on to the subscriptions.
  const next = async () => {
    const t = tenants.find((x) => x.tenantId === chosen);
    clear(status).append(waiting(`Signing in to ${t.displayName}… If your organization requires multi-factor authentication, finish it in your browser.`));
    try {
      await api('POST', '/api/tenant', { tenantId: t.tenantId, name: t.displayName });
      await refreshState();
      draft.subs = null;
      showSetup('subscriptions');
    } catch (err) {
      clear(status).append(errorBox(err));
    }
  };
  clear(body).append(tenants.length ? list : h('div', { class: 'callout' }, 'Your account belongs to no directories.'), status,
    actions(() => showSetup('connect'), h('button', { class: 'btn primary', onclick: next, disabled: !tenants.length }, 'Continue')));
}

// stepSubscriptions is setup step 3: choose subscriptions. It starts with the ones saved
// last time, or all enabled ones.
async function stepSubscriptions(panel) {
  const s = state.server;
  const body = h('div', { class: 'panel-body' }, waiting('Listing subscriptions…'));
  panel.append(h('h1', {}, 'Choose subscriptions'),
    h('p', { class: 'lead' }, `Subscriptions in ${s.config.tenantName || 'this directory'} that your account can read. Reports cover the ones you choose.`), body);
  let subs;
  try {
    subs = draft.subs = draft.subs || (await api('GET', '/api/subscriptions'));
  } catch (err) {
    clear(body).append(errorBox(err), actions(() => showSetup('directory')));
    return;
  }
  if (!draft.selected) {
    const saved = new Set((s.config.subscriptions || []).map((x) => x.id.toLowerCase()));
    draft.selected = new Set(subs.filter((x) => (saved.size ? saved.has(x.subscriptionId.toLowerCase()) : x.state === 'Enabled')).map((x) => x.subscriptionId));
  }
  const sel = draft.selected;
  let query = '';
  // shown is the subscriptions matching the search box.
  const shown = () => subs.filter((x) => !query || x.displayName.toLowerCase().includes(query) || x.subscriptionId.includes(query));
  const count = h('span', { class: 'muted' });
  const nextBtn = h('button', { class: 'btn primary', onclick: () => showSetup('costs') }, 'Continue');
  const table = h('div', { class: 'scroll' });
  // update shows how many are selected, and allows Continue when any are.
  const update = () => {
    count.textContent = `${num(sel.size)} of ${num(subs.length)} selected`;
    nextBtn.disabled = sel.size === 0;
  };
  // drawTable draws the list of subscriptions with their checkboxes.
  const drawTable = () => {
    const list = shown();
    clear(table).append(h('table', { class: 'data' },
      h('thead', {}, h('tr', {}, h('th', { style: 'width:36px' }), h('th', {}, 'Name'), h('th', {}, 'Subscription ID'), h('th', {}, 'State'))),
      h('tbody', {}, list.length ? list.map((x) => h('tr', {},
        h('td', {}, h('input', { type: 'checkbox', checked: sel.has(x.subscriptionId), 'aria-label': x.displayName,
          onchange: (e) => { e.target.checked ? sel.add(x.subscriptionId) : sel.delete(x.subscriptionId); update(); } })),
        h('td', {}, x.displayName), h('td', {}, h('code', {}, x.subscriptionId)), h('td', { class: 'muted' }, x.state)))
        : h('tr', {}, h('td', { colspan: 4, class: 'empty' }, subs.length ? 'No subscriptions match.' : 'Your account cannot read any subscriptions in this directory.')))));
    update();
  };
  drawTable();
  clear(body).append(
    h('div', { class: 'toolbar' },
      h('input', { type: 'search', placeholder: 'Search by name or ID', oninput: (e) => { query = e.target.value.trim().toLowerCase(); drawTable(); } }),
      h('button', { class: 'btn small', onclick: () => { shown().forEach((x) => sel.add(x.subscriptionId)); drawTable(); } }, 'Select all shown'),
      h('button', { class: 'btn small', onclick: () => { shown().forEach((x) => sel.delete(x.subscriptionId)); drawTable(); } }, 'Clear shown'),
      h('span', { class: 'grow' }), count),
    table,
    actions(() => showSetup('directory'), nextBtn));
}

// stepCosts is setup step 4: choose where costs come from and how far back to read.
async function stepCosts(panel) {
  const s = state.server;
  const body = h('div', { class: 'panel-body' }, waiting('Checking billing access…'));
  panel.append(h('h1', {}, 'Where should cost data come from?'),
    h('p', { class: 'lead' }, 'A billing account gives every subscription\'s costs in one request. Without access to one, costs are read subscription by subscription.'), body);
  let accounts;
  try {
    accounts = draft.billing = draft.billing || (await api('GET', '/api/billing-accounts'));
  } catch (err) {
    accounts = [];
    body.append(errorBox(err));
  }
  if (!draft.costSource) {
    draft.costSource = s.config.costSource || (accounts.length ? 'billing' : 'subscriptions');
    draft.billingScope = s.config.billingScope || accounts[0]?.id || '';
    draft.months = s.config.months || 3;
    draft.metricDays = s.config.metricDays || 30;
  }
  const choices = h('div', { class: 'choices' });
  const agreement = { MicrosoftCustomerAgreement: 'Microsoft Customer Agreement', EnterpriseAgreement: 'Enterprise Agreement', MicrosoftOnlineServicesProgram: 'Pay-as-you-go' };
  // drawChoices draws the billing accounts and the "each subscription" choice.
  const drawChoices = () => clear(choices).append(
    ...accounts.map((a) => {
      const on = draft.costSource === 'billing' && draft.billingScope === a.id;
      return h('label', { class: `choice${on ? ' selected' : ''}` },
        h('input', { type: 'radio', name: 'source', checked: on, onchange: () => { draft.costSource = 'billing'; draft.billingScope = a.id; drawChoices(); } }),
        h('div', {}, h('div', { class: 'title' }, `Billing account: ${a.displayName || a.name}`),
          h('div', { class: 'desc' }, `${agreement[a.agreementType] || a.agreementType || 'Billing account'}. Fastest: one report covers every subscription in the account; reports show the ones you chose.`)));
    }),
    h('label', { class: `choice${draft.costSource === 'subscriptions' ? ' selected' : ''}` },
      h('input', { type: 'radio', name: 'source', checked: draft.costSource === 'subscriptions', onchange: () => { draft.costSource = 'subscriptions'; drawChoices(); } }),
      h('div', {}, h('div', { class: 'title' }, `Each selected subscription (${num(draft.selected?.size ?? s.config.subscriptions?.length ?? 0)})`),
        h('div', { class: 'desc' }, 'Needs Cost Management Reader on each one. Takes about half a minute per subscription per month, four at a time.'))));
  drawChoices();
  // select makes a dropdown of numbers and calls onchange with the one picked.
  const select = (value, options, onchange) => h('select', { onchange: (e) => onchange(Number(e.target.value)) },
    options.map(([v, label]) => h('option', { value: String(v), selected: v === value }, label)));
  const status = h('div');
  // start saves the choices and begins loading.
  const start = async () => {
    clear(status).append(waiting('Saving your choices…'));
    const subs = (draft.subs || []).filter((x) => draft.selected.has(x.subscriptionId)).map((x) => ({ id: x.subscriptionId, name: x.displayName }));
    const acct = accounts.find((a) => a.id === draft.billingScope);
    try {
      await api('POST', '/api/config', {
        subscriptions: subs, costSource: draft.costSource,
        billingScope: draft.costSource === 'billing' ? draft.billingScope : '',
        billingName: acct?.displayName || '', months: draft.months, metricDays: draft.metricDays,
      });
      await api('POST', '/api/sync');
      await refreshState();
      showSetup('load');
    } catch (err) {
      clear(status).append(errorBox(err));
    }
  };
  if (!accounts.length) body.append(h('div', { class: 'callout' }, 'Your account cannot read any billing accounts, so costs will be read per subscription.'));
  body.replaceChildren(...[...body.children].filter((c) => !c.classList.contains('waiting')));
  body.append(choices,
    h('div', { class: 'form-row' },
      h('label', {}, 'Months of cost history', h('span', { class: 'muted small' }, 'Including this month'),
        select(draft.months, [[1, '1 month'], [2, '2 months'], [3, '3 months'], [6, '6 months'], [12, '12 months'], [13, '13 months (the most Azure keeps)']], (v) => { draft.months = v; })),
      h('label', {}, 'Days of usage metrics', h('span', { class: 'muted small' }, 'Used to judge what is underused'),
        select(draft.metricDays, [[14, '14 days'], [30, '30 days'], [60, '60 days'], [90, '90 days']], (v) => { draft.metricDays = v; }))),
    status,
    actions(() => showSetup('subscriptions'), h('button', { class: 'btn primary', onclick: start }, 'Load data')));
}

// stepLoad is setup step 5: show progress until the load finishes, fails or is stopped.
async function stepLoad(panel) {
  const body = h('div', { class: 'panel-body' });
  panel.append(h('h1', {}, 'Loading your data'),
    h('p', { class: 'lead' }, 'This reads your resources, costs and usage from Azure. It can take a few minutes, longer for many subscriptions. You can leave this window open and come back.'), body);
  const phases = [
    ['inventory', 'Resources and Advisor recommendations'],
    ['costs', 'Costs'],
    ['metrics', 'Usage metrics'],
  ];
  let timer;
  // poll asks the engine for progress and draws it, again every 1.5 seconds while loading.
  const poll = async () => {
    let st;
    try {
      st = await api('GET', '/api/sync');
    } catch (err) {
      clear(body).append(errorBox(err));
      return;
    }
    const at = st.phase === 'done' ? phases.length : phases.findIndex(([k]) => k === st.phase);
    const list = h('ol', { class: 'phases' }, phases.map(([k, label], i) => {
      const cls = i < at ? 'done' : i === at && st.running ? 'active' : 'pending';
      let detail = '';
      if (i === at && st.running && k === 'costs' && st.total > 1) detail = `${num(st.done)} of ${num(st.total)} subscriptions`;
      return h('li', { class: `phase ${cls}` },
        h('span', { class: 'icon' }, cls === 'done' ? '✓' : cls === 'active' ? h('span', { class: 'spinner', style: 'width:14px;height:14px' }) : ''),
        h('div', {}, h('div', {}, label), detail ? h('div', { class: 'detail' }, detail) : null));
    }));
    const progress = st.total > 0 && st.running ? h('div', { class: 'meter', 'aria-hidden': 'true' }, h('span', { style: `width:${(100 * (at + st.done / st.total)) / phases.length}%` })) : null;
    const warnings = (st.warnings || []).map(simplifyLogLine);
    clear(body).append(list, progress);
    if (warnings.length) {
      body.append(h('div', { class: 'callout' }, h('strong', {}, `${num(warnings.length)} warning${warnings.length === 1 ? '' : 's'}. `),
        'Some data could not be read; the rest loaded. ', h('br'), ...warnings.slice(0, 4).flatMap((w) => [h('span', { class: 'small' }, w), h('br')])));
    }
    body.append(h('details', { class: 'log' }, h('summary', {}, 'Show details'), h('pre', {}, (st.log || []).join('\n'))));
    if (st.running) {
      body.append(actions(null, h('button', { class: 'btn', onclick: () => api('POST', '/api/sync/cancel') }, 'Stop')));
      timer = setTimeout(poll, 1500);
    } else if (st.error) {
      body.prepend(errorBox(new Error(st.error)));
      body.append(actions(() => showSetup('costs'), h('button', { class: 'btn primary', onclick: async () => { await api('POST', '/api/sync'); showSetup('load'); } }, 'Try again')));
    } else if (st.phase === 'done') {
      await refreshState();
      body.append(actions(null, h('button', { class: 'btn primary', onclick: () => showDashboard('overview') }, 'View reports')));
    } else {
      body.append(actions(() => showSetup('costs')));
    }
  };
  await poll();
  return () => clearTimeout(timer);
}

// simplifyLogLine turns a structured log line into its message and error.
function simplifyLogLine(line) {
  const msg = /msg="?([^"]*)"?(?: |$)/.exec(line)?.[1] || line;
  const scope = /scope=(\S+)/.exec(line)?.[1];
  const err = /err="((?:[^"\\]|\\.)*)"/.exec(line)?.[1] || /err=(\S+)/.exec(line)?.[1];
  return [msg, scope, err && err.replace(/\\"/g, '"').slice(0, 200)].filter(Boolean).join(' · ');
}

// ---------- dashboard ----------

const VIEWS = {
  overview: { title: 'Overview', sub: 'Where the money goes, and what you could save.' },
  rightsizing: { title: 'Rightsizing', sub: 'Resources that cost money but stayed lightly used: candidates for a smaller size, tier or instance count.' },
  idle: { title: 'Idle resources', sub: 'Resources that are probably paid for and unused, such as disks attached to nothing.' },
  commitments: { title: 'Reservations and savings plans', sub: 'Steady usage paid at pay-as-you-go prices, and what committing to it would save.' },
  advisor: { title: 'Advisor', sub: 'Every cost recommendation Azure Advisor has for the chosen subscriptions.' },
};

// showDashboard draws the sidebar and one report. view is a key of VIEWS.
async function showDashboard(view) {
  state.view = view;
  const s = state.server;
  const cfg = s.config;
  const main = h('main', { class: 'main' });
  const nav = Object.entries(VIEWS).map(([k, v]) => h('button', {
    class: `nav-item${k === view ? ' active' : ''}`, onclick: () => showDashboard(k), 'aria-current': k === view ? 'page' : undefined,
  }, h('span', {}, v.title), state.counts[k] !== undefined ? h('span', { class: 'count' }, num(state.counts[k])) : null));
  // refresh loads everything from Azure again with the same choices.
  const refresh = async () => {
    if (!s.signedIn) {
      showSetup('connect');
      return;
    }
    try {
      await api('POST', '/api/sync');
      showSetup('load');
    } catch (err) {
      alert(err.message);
    }
  };
  clear(root).append(h('div', { class: 'shell' },
    h('aside', { class: 'sidebar' },
      h('div', { class: 'setup-brand' }, h('span', { class: 'brand-mark' }), 'Azure Cost Explorer'),
      nav,
      h('div', { class: 'spacer' }),
      h('div', { class: 'who' },
        h('strong', {}, cfg.tenantName || 'Directory'),
        h('span', {}, `${num(cfg.subscriptions?.length || 0)} subscription${cfg.subscriptions?.length === 1 ? '' : 's'}`),
        h('span', {}, `Loaded ${dateTime(cfg.lastSync)}`),
        s.signedIn ? h('span', {}, s.account?.username) : h('span', {}, 'Signed out: sign in to refresh'),
        h('div', { class: 'toolbar' },
          h('button', { class: 'btn small', onclick: refresh }, 'Refresh data'),
          h('button', { class: 'btn small', onclick: () => { Object.assign(draft, { selected: null, subs: null, billing: null, costSource: null }); showSetup('connect'); } }, 'Change setup')))),
    main));

  const subSelect = h('select', { 'aria-label': 'Subscriptions', onchange: (e) => { state.subFilter = e.target.value; showDashboard(state.view); } },
    h('option', { value: '' }, `All selected subscriptions (${num(cfg.subscriptions?.length || 0)})`),
    [...(cfg.subscriptions || [])].sort((a, b) => a.name.localeCompare(b.name)).map((x) => h('option', { value: x.id, selected: x.id === state.subFilter }, x.name)));
  main.append(h('div', { class: 'page-head' },
    h('div', {}, h('h1', {}, VIEWS[view].title), h('p', { class: 'sub' }, VIEWS[view].sub)),
    h('div', { class: 'controls' }, subSelect)));
  const content = h('div', {}, waiting('Loading the report…'));
  main.append(content);

  try {
    const data = await api('POST', '/api/report', { name: view, subscriptions: state.subFilter ? [state.subFilter] : [] });
    clear(content).append(RENDER[view](data));
  } catch (err) {
    clear(content).append(errorBox(err));
  }
  if (view === 'overview' || state.counts.overview === undefined) updateCounts();
}

// updateCounts fills the sidebar's finding counts from the overview's savings table.
async function updateCounts() {
  try {
    const data = await api('POST', '/api/report', { name: 'overview', subscriptions: state.subFilter ? [state.subFilter] : [] });
    const before = JSON.stringify(state.counts);
    state.counts = { overview: 0 };
    for (const r of rows(data.savings)) state.counts[r.report] = r.items;
    const adv = await api('POST', '/api/report', { name: 'advisor', subscriptions: state.subFilter ? [state.subFilter] : [] });
    state.counts.advisor = adv.rows.rows.length;
    delete state.counts.overview;
    if (JSON.stringify(state.counts) !== before) {
      document.querySelectorAll('.nav-item').forEach((el) => {
        const key = Object.keys(VIEWS).find((k) => VIEWS[k].title === el.firstChild.textContent);
        el.querySelector('.count')?.remove();
        if (state.counts[key] !== undefined) el.append(h('span', { class: 'count' }, num(state.counts[key])));
      });
    }
  } catch {
    // The counts are a convenience; the reports show their own errors.
  }
}

// card is a titled box on a report. With table, it gets an Export CSV button. span is its
// width, out of 12.
function card(title, note, content, { span = 12, table } = {}) {
  const exportBtn = table ? h('button', {
    class: 'btn small',
    onclick: () => window.azcost.saveCsv(`${title.toLowerCase().replace(/[^a-z0-9]+/g, '-')}.csv`, toCSV(table)),
  }, 'Export CSV') : null;
  return h('section', { class: `card span-${span}` },
    h('div', { class: 'card-head' }, h('div', {}, h('h2', {}, title), note ? h('div', { class: 'note' }, note) : null), exportBtn),
    content);
}

// portalLink is the "Open" link to a resource in the Azure portal.
function portalLink(resourceId) {
  if (!resourceId) return null;
  const tenant = state.server.config.tenantId;
  const url = `https://portal.azure.com/#@${tenant}/resource${resourceId}`;
  return h('button', { class: 'link small nowrap', onclick: () => window.azcost.openPortal(url), title: 'Open in the Azure portal' }, 'Open ↗');
}

// resourceCell is a table cell with a resource's name, type, group and portal link.
function resourceCell(r) {
  return h('div', { class: 'resource-cell' }, h('div', { class: 'primary' }, r.name || r.resource_id?.split('/').pop() || '—'),
    h('div', { class: 'secondary' }, [typeName(r.type), r.resource_group].filter(Boolean).join(' · ')),
    portalLink(r.resource_id));
}

// empty is the message shown when a report has nothing in it.
function empty(title, text) {
  return h('div', { class: 'empty' }, h('strong', {}, title), text);
}

// RENDER has one function per report. Each takes the report's data and returns the page.
const RENDER = {
  // overview shows savings found, spend by month, service and subscription, and the
  // biggest changes.
  overview(data) {
    const k = rows(data.kpis)[0] || {};
    setCurrency(k.currency);
    const savings = rows(data.savings);
    const total = savings.reduce((a, r) => a + (r.monthly || 0), 0);
    const monthly = rows(data.monthly);
    if (!k.data_through) {
      return empty('No cost data yet', 'Load data to see your reports. If loading finished, your account may not be able to read costs for these subscriptions.');
    }
    const share = k.cost_30d ? total / k.cost_30d : null;
    let delta = null;
    if (k.prev_30d) {
      const d = (k.cost_30d - k.prev_30d) / k.prev_30d;
      delta = h('div', { class: `delta ${d > 0 ? 'bad' : 'good'}` }, `${d > 0 ? '▲' : '▼'} ${pct(Math.abs(d) * 100, 1)} vs the previous 30 days`);
    }
    // tile is a small box with one number.
    const tile = (label, value, extra) => h('section', { class: 'card span-3' }, h('div', { class: 'tile-label' }, label), h('div', { class: 'tile-value' }, value), extra);

    const grid = h('div', { class: 'grid' },
      h('section', { class: 'card span-12' }, h('div', { class: 'hero' },
        h('div', {},
          h('div', { class: 'hero-label' }, 'Savings found'),
          h('div', { class: 'hero-value' }, money(total), h('span', { class: 'per' }, ' a month')),
          h('div', { class: 'muted' }, `About ${money(total * 12)} a year${share !== null ? `, ${pct(share * 100)} of the last 30 days' spend` : ''}. Estimates: check each before acting.`)),
        h('div', {}, hbars(savings.map((r) => ({
          label: r.category, value: r.monthly, note: `${num(r.items)} item${r.items === 1 ? '' : 's'}`, onClick: () => showDashboard(r.report),
        })), { format: (v) => `${money(v)}/mo`, labelHead: 'Category', valueHead: 'Monthly savings' })))),
      tile('Spend, last 30 days', money(k.cost_30d), delta),
      tile('Subscriptions with costs', num(k.subscriptions)),
      tile('Resources', num(k.resources)),
      tile('Cost data', date(k.data_through), h('div', { class: 'delta muted' }, `from ${date(k.data_from)}`)),
      card('Spend by month', monthly.some((m) => m.partial) ? 'The outlined month is still in progress.' : null,
        columns(monthly.map((m) => ({ label: monthLabel(m.period), fullLabel: monthLabel(m.period, { long: true }), value: m.cost, partial: m.partial })),
          { format: (v) => money(v), tickFormat: (v) => money(v, { compact: true }).replace(/\.00$/, '') }), { span: 7, table: data.monthly }),
      card('Spend by service', 'Last 30 days',
        hbars(rows(data.by_service).map((r) => ({ label: r.service, value: r.cost })), { format: (v) => money(v), labelHead: 'Service', valueHead: 'Cost' }),
        { span: 5, table: data.by_service }),
      card('Spend by subscription', 'Last 30 days, top 15',
        hbars(rows(data.by_subscription).map((r) => ({ label: r.subscription, value: r.cost })), { format: (v) => money(v), labelHead: 'Subscription', valueHead: 'Cost' }),
        { span: 6, table: data.by_subscription }));
    const movers = rows(data.movers);
    grid.append(card('Biggest changes', 'Resources whose cost moved most: last 30 days against the 30 before',
      movers.length ? dataTable([
        { key: 'name', label: 'Resource', render: (r) => h('div', {}, h('div', { class: 'primary' }, r.name || '—'), h('div', { class: 'secondary' }, typeName(r.type))) },
        { key: 'previous', label: 'Before', num: true, render: (r) => money(r.previous) },
        { key: 'latest', label: 'Last 30 days', num: true, render: (r) => money(r.latest) },
        { key: 'change', label: 'Change', num: true, sort: (r) => Math.abs(r.change), render: (r) => `${r.change > 0 ? '+' : ''}${money(r.change)}` },
      ], movers, { sortKey: 'change' })
        : empty('Not enough history', 'Load at least two months of costs to compare.'),
      { span: 6, table: data.movers }));
    return grid;
  },

  // rightsizing lists resources that could be smaller, with the usage that shows it.
  rightsizing(data) {
    const r = rows(data.rows);
    const total = r.reduce((a, x) => a + (x.est_monthly_savings || 0), 0);
    if (r[0]) setCurrency(r[0].currency);
    return h('div', { class: 'grid' }, card(`${num(r.length)} resource${r.length === 1 ? '' : 's'} to scale down`,
      `Estimated ${money(total)} a month`,
      h('div', {},
        h('p', { class: 'explain' }, 'Listed when CPU (or DTU) never passed 40% and memory never passed 60% over the metrics loaded, or a Cosmos DB account never used 30% of its throughput. "High" means CPU stayed under 20%. The saving assumes the next size down costs about half, which holds for most VM, database and plan sizes. Check peak times and memory before resizing.'),
        dataTable([
          { key: 'name', label: 'Resource', render: resourceCell },
          { key: 'subscription_name', label: 'Subscription' },
          { key: 'sku_name', label: 'Size', render: (x) => x.sku_name || '—' },
          { key: 'cpu_peak', label: 'CPU avg / peak', num: true, render: (x) => `${pct(x.cpu_avg, 1)} / ${pct(x.cpu_peak)}` },
          { key: 'memory_peak', label: 'Memory peak', num: true, render: (x) => (x.ru_peak !== null ? `RU ${pct(x.ru_peak)}` : pct(x.memory_peak)) },
          { key: 'recommendation', label: 'Recommendation', render: (x) => h('div', {}, x.recommendation, x.caveat ? h('div', { class: 'secondary' }, x.caveat) : null) },
          { key: 'confidence', label: 'Confidence', render: (x) => h('span', { class: `badge ${x.confidence === 'High' ? 'high' : ''}` }, h('span', { class: 'pip' }), x.confidence) },
          { key: 'cost_30d', label: 'Cost, 30 days', num: true, render: (x) => money(x.cost_30d) },
          { key: 'est_monthly_savings', label: 'Est. savings / month', num: true, render: (x) => money(x.est_monthly_savings) },
        ], r, { sortKey: 'est_monthly_savings', empty: 'Nothing found: everything with usage metrics is busy enough.' })),
      { table: data.rows }));
  },

  // idle lists resources that are probably unused.
  idle(data) {
    const r = rows(data.rows);
    const total = r.reduce((a, x) => a + (x.cost_30d || 0), 0);
    return h('div', { class: 'grid' }, card(`${num(r.length)} finding${r.length === 1 ? '' : 's'}`,
      `${money(total)} in the last 30 days`,
      h('div', {},
        h('p', { class: 'explain' }, 'Each is a lead to check, not proof: a disk may be kept on purpose, and a deallocated VM still pays for its disks. Cost is blank when the resource had no charges of its own in the data loaded.'),
        dataTable([
          { key: 'finding', label: 'Finding' },
          { key: 'name', label: 'Resource', render: resourceCell },
          { key: 'subscription_name', label: 'Subscription' },
          { key: 'detail', label: 'Detail', render: (x) => x.detail || '—' },
          { key: 'cost_30d', label: 'Cost, 30 days', num: true, render: (x) => money(x.cost_30d) },
        ], r, { sortKey: 'cost_30d', empty: 'No idle resources found.' })),
      { table: data.rows }));
  },

  // commitments shows what reservations and savings plans cover, and could.
  commitments(data) {
    const recs = rows(data.recommendations);
    const cov = rows(data.coverage);
    const always = rows(data.always_on);
    if (always[0]) setCurrency(always[0].currency);
    const covered = cov.reduce((a, r) => a + (r.reservation || 0) + (r.savings_plan || 0), 0);
    const eligible = cov.reduce((a, r) => a + (r.total || 0), 0);
    const steady = always.reduce((a, r) => a + (r.cost_30d || 0), 0);
    const best = rows(data.summary)[0]?.best_monthly_savings || 0;
    // tile is a small box with one number.
    const tile = (label, value, note) => h('section', { class: 'card span-4' }, h('div', { class: 'tile-label' }, label), h('div', { class: 'tile-value' }, value), note ? h('div', { class: 'delta muted' }, note) : null);
    return h('div', { class: 'grid' },
      tile('Eligible usage already covered', eligible ? pct((100 * covered) / eligible) : '—', 'By reservations or savings plans, last 30 days'),
      tile('Always-on, pay-as-you-go', money(steady), 'Last 30 days: what a commitment could cover'),
      tile('Advisor\'s best estimate', `${money(best)}/mo`, 'The largest recommendation per subscription'),
      card('Advisor\'s recommendations', 'Options for the same spend are alternatives (a 1- or 3-year term, a reservation or a savings plan): choose one, don\'t add them up.',
        dataTable([
          { key: 'kind', label: 'Type' },
          { key: 'term', label: 'Term' },
          { key: 'sku', label: 'What to buy', render: (x) => h('div', {}, h('div', { class: 'primary' }, x.sku || '—'), h('div', { class: 'secondary' }, [x.reserved_resource_type, x.region, x.quantity ? `× ${num(x.quantity)}` : null].filter(Boolean).join(' · '))) },
          { key: 'hourly_commitment', label: 'Commitment', num: true, render: (x) => (x.hourly_commitment ? `${money(x.hourly_commitment)}/hour` : '—') },
          { key: 'benefit_scope', label: 'Scope', render: (x) => x.benefit_scope || '—' },
          { key: 'monthly_savings', label: 'Savings / month', num: true, render: (x) => money(x.monthly_savings) },
          { key: 'annual_savings', label: 'Savings / year', num: true, render: (x) => money(x.annual_savings) },
          { key: 'subscription_name', label: 'Subscription' },
        ], recs, { sortKey: 'annual_savings', empty: 'Advisor has no reservation or savings plan recommendations for these subscriptions.' }),
        { table: data.recommendations }),
      card('Coverage by service', 'Last 30 days of eligible usage, valued at pay-as-you-go prices',
        dataTable([
          { key: 'service', label: 'Service' },
          { key: 'total', label: 'Eligible usage', num: true, render: (x) => money(x.total) },
          { key: 'on_demand', label: 'Pay-as-you-go', num: true, render: (x) => money(x.on_demand || 0) },
          { key: 'reservation', label: 'Reservations', num: true, render: (x) => money(x.reservation || 0) },
          { key: 'savings_plan', label: 'Savings plans', num: true, render: (x) => money(x.savings_plan || 0) },
          { key: 'covered', label: 'Covered', num: true, render: (x) => h('span', {}, h('span', { class: 'coverage-meter', 'aria-hidden': 'true' }, h('span', { style: `width:${Math.round(100 * (x.covered || 0))}%` })), pct(100 * (x.covered || 0))) },
        ], cov, { sortKey: 'total', empty: 'No eligible usage in the last 30 days.' }),
        { span: 12, table: data.coverage }),
      card('Running all the time at pay-as-you-go prices', 'Billed on nearly every day of the last 30. Steady usage like this is what reservations and savings plans discount most.',
        dataTable([
          { key: 'name', label: 'Resource', render: (x) => h('div', {}, h('div', { class: 'primary' }, x.name || '—'), h('div', { class: 'secondary' }, [x.service, x.location].filter(Boolean).join(' · '))) },
          { key: 'meter', label: 'Meter' },
          { key: 'subscription_name', label: 'Subscription' },
          { key: 'days', label: 'Days billed', num: true },
          { key: 'cost_30d', label: 'Cost, 30 days', num: true, render: (x) => money(x.cost_30d) },
          { key: 'resource_id', label: '', render: (x) => portalLink(x.resource_id) },
        ], always, { sortKey: 'cost_30d', empty: 'Nothing has run every day at pay-as-you-go prices.' }),
        { table: data.always_on }));
  },

  // advisor shows every Advisor cost recommendation, with the term, lookback period,
  // scope and SKU that tell Advisor's alternatives apart, and filters for each. Filtering
  // on a detail keeps the recommendations that don't have it (a resize has no term), so
  // only the alternatives drop out.
  advisor(data) {
    const all = rows(data.rows);
    // periodLabel writes a lookback period, such as 30 days.
    const periodLabel = (d) => (d ? `${d} days` : '—');
    // distinct lists a column's different values, sorted, for a filter's choices.
    const distinct = (key) => [...new Set(all.map((x) => x[key]).filter((v) => v !== null && v !== undefined && v !== ''))]
      .sort((a, b) => (typeof a === 'number' ? a - b : String(a).localeCompare(String(b))));
    const periods = distinct('lookback_days');
    const terms = distinct('term');
    // Start on one period and one term, so the total doesn't add those alternatives up.
    const f = { q: '', impact: '', term: terms.includes('1 year') ? '1 year' : '', lookback: periods.includes(30) ? '30' : '', scope: '', problem: '' };

    // select makes one filter dropdown, which redraws the table when changed.
    const select = (key, label, values, fmt = (v) => v) => h('select', {
      'aria-label': label,
      onchange: (e) => { f[key] = e.target.value; draw(); },
    }, h('option', { value: '' }, `${label}: all`), values.map((v) => h('option', { value: String(v), selected: String(v) === f[key] }, `${label}: ${fmt(v)}`)));

    // matches tells whether a recommendation passes every filter.
    const matches = (x) => {
      // has is true when a filter is off, the value is missing, or the two are equal.
      const has = (key, v) => !f[key] || v === null || v === undefined || v === '' || String(v) === f[key];
      if (!has('impact', x.impact) || !has('term', x.term) || !has('lookback', x.lookback_days) || !has('scope', x.benefit_scope)) return false;
      if (f.problem && x.problem !== f.problem) return false;
      if (f.q) {
        const text = [x.impacted_name, x.subscription_name, x.problem, x.solution, x.sku, x.region, x.resource_group].join(' ').toLowerCase();
        if (!text.includes(f.q.toLowerCase())) return false;
      }
      return true;
    };

    const bar = h('div', { class: 'filters' },
      h('input', { type: 'search', placeholder: 'Search name, SKU, region…', 'aria-label': 'Search', oninput: (e) => { f.q = e.target.value; draw(); } }),
      select('lookback', 'Period', periods, periodLabel),
      select('term', 'Term', terms),
      select('scope', 'Scope', distinct('benefit_scope')),
      select('impact', 'Impact', ['High', 'Medium', 'Low'].filter((v) => all.some((x) => x.impact === v))),
      select('problem', 'Recommendation', distinct('problem')),
      h('button', { class: 'btn small', onclick: () => { Object.assign(f, { q: '', impact: '', term: '', lookback: '', scope: '', problem: '' }); bar.querySelectorAll('select').forEach((el) => { el.value = ''; }); bar.querySelector('input').value = ''; draw(); } }, 'Clear filters'));

    // The export follows the filters.
    const exported = { columns: data.rows.columns, rows: data.rows.rows };
    const holder = h('div', {});
    // The title here names the exported file; draw() then puts the count in the heading.
    const section = card('Advisor recommendations', ' ', h('div', {}, bar, holder), { table: exported });

    const columns = [
      { key: 'impact', label: 'Impact', sort: (x) => ({ High: 3, Medium: 2, Low: 1 })[x.impact] || 0, render: (x) => h('span', { class: `badge ${x.impact === 'High' ? 'impact-high' : ''}` }, x.impact || '—') },
      { key: 'impacted_name', label: 'Applies to', render: (x) => /subscriptions\/subscriptions$/i.test(x.impacted_type || '')
        ? h('div', { class: 'resource-cell' }, h('div', { class: 'primary' }, x.subscription_name || x.impacted_name), h('div', { class: 'secondary' }, 'Whole subscription'))
        : h('div', { class: 'resource-cell' }, h('div', { class: 'primary' }, x.impacted_name || '—'), h('div', { class: 'secondary' }, typeName(x.impacted_type) || x.impacted_type || '')) },
      { key: 'problem', label: 'Recommendation', render: (x) => h('div', {}, x.problem || '—', x.solution && x.solution !== x.problem ? h('div', { class: 'secondary' }, x.solution) : null) },
      { key: 'annual_savings', label: 'Savings / year', num: true, render: (x) => (x.annual_savings ? money(x.annual_savings) : '—') },
      { key: 'sku', label: 'What to buy', render: (x) => (x.sku || x.region ? h('div', { class: 'resource-cell' }, h('div', { class: 'primary' }, x.sku || '—'), h('div', { class: 'secondary' }, x.region || '')) : '—') },
      { key: 'term', label: 'Term', render: (x) => x.term || '—' },
      { key: 'lookback_days', label: 'Period', num: true, render: (x) => periodLabel(x.lookback_days) },
      { key: 'benefit_scope', label: 'Scope', render: (x) => x.benefit_scope || '—' },
      { key: 'subscription_name', label: 'Subscription' },
      { key: 'last_updated', label: 'Updated', render: (x) => date(x.last_updated) },
      { key: 'resource_id', label: '', render: (x) => portalLink(x.resource_id) },
    ];

    let sortKey = 'annual_savings';
    let sortDesc = true;
    const empty = all.length ? 'Nothing matches these filters.' : 'Advisor has no cost recommendations for these subscriptions.';
    // draw applies the filters, then updates the table, the totals and the export.
    const draw = () => {
      const keep = all.map(matches);
      const r = all.filter((_, i) => keep[i]);
      exported.rows = data.rows.rows.filter((_, i) => keep[i]);
      const total = r.reduce((a, x) => a + (x.annual_savings || 0), 0);
      section.querySelector('h2').textContent = `${num(r.length)} recommendation${r.length === 1 ? '' : 's'}${r.length !== all.length ? ` of ${num(all.length)}` : ''}`;
      section.querySelector('.note').textContent = total
        ? `Estimates total ${money(total)} a year. Choose one period and one term to avoid counting the same spend twice. Reservations and savings plans can still overlap, so treat this as an upper estimate.`
        : r.length ? 'These recommendations have no savings estimate.' : empty;
      const table = dataTable(columns, r, { sortKey, desc: sortDesc, empty });
      // Remember the sort the user chose across redraws.
      table.addEventListener('click', () => {
        const ths = [...table.querySelectorAll('th')];
        const i = ths.findIndex((th) => th.getAttribute('aria-sort') !== 'none');
        if (i >= 0) { sortKey = columns[i].key; sortDesc = ths[i].getAttribute('aria-sort') === 'descending'; }
      });
      clear(holder).append(table);
    };
    draw();
    return h('div', { class: 'grid' }, section);
  },
};

boot();
