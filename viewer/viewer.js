(() => {
  'use strict';
  const $ = id => document.getElementById(id);
  const data = JSON.parse($('report').textContent);
  $('report').remove();
  const {plan, evidence, grades, attempts, metrics} = data;
  const config = plan.config;
  const selection = data.metadata?.selection;
  const applicable = new Map(Object.entries(selection?.keys ?? {}).map(([id, keys]) => [id, new Set(keys.map(k => k.scorer))]));
  const cases = new Map(plan.cases.map(c => [c.case_id, c]));
  const profiles = new Map(config.profiles.map(p => [p.id, p]));
  const number = n => n.toLocaleString('en-US');
  const plural = (n, label) => `${number(n)} ${label}${n === 1 ? '' : 's'}`;
  const text = (...values) => values.filter(v => v != null && v !== '').join(' · ');
  const pretty = obj => JSON.stringify(obj, null, 2);
  const group = g => selection ? g.scorer : JSON.stringify([g.scorer, g.revision, g.key_revision]);
  const rule = g => text(g.scorer, `Rule ${g.revision}`, g.key_revision ? `Key ${g.key_revision}` : 'Selected keys');
  const model = p => text(p.model, p.id);
  const entries = new Map(), byJob = new Map(), rules = new Map();
  const byProfile = new Map(config.profiles.map(p => [p.id, {total: 0, complete: 0}]));
  const counts = {complete: 0, pending: 0, running: 0, blocked: 0, hold: 0, error: 0, stopped: 0, recovered: 0};
  const tabs = [...$('tabs').children];
  const pageSize = 50;
  let selected, visible, position, active, view = 'transcript';

  // Export values always go into text nodes. All tag names, classes and event
  // handlers come from the viewer, including those in the transcript.
  function el(tag, cls, ...children) {
    const node = document.createElement(tag);
    if (cls) node.className = cls;
    for (const child of children) if (child != null) node.append(child);
    return node;
  }
  const badge = (label, cls = '') => el('span', `badge ${cls}`, label);
  const block = value => el('pre', '', value);
  const note = value => el('p', 'note', value);
  function disclosure(label, value) {
    const d = el('details', '', el('summary', '', label));
    d.ontoggle = () => {
      if (d.open && d.childElementCount === 1) d.append(block(pretty(value)));
    };
    return d;
  }
  function facts(values) {
    const list = el('dl');
    for (const [label, value] of Object.entries(values)) {
      if (value != null && value !== '') list.append(el('dt', '', label), el('dd', '', value));
    }
    return list;
  }
  // Date.parse discards the sub-millisecond part of Go's RFC3339 timestamps.
  function subMillisecondNS(time) {
    const digits = time.match(/\.[0-9]{3}([0-9]+)/)?.[1];
    return digits ? Number(digits.padEnd(6, '0')) : 0;
  }
  function duration(a) {
    if (!a.started || !a.ended) return null;
    const ms = Date.parse(a.ended) - Date.parse(a.started) + (subMillisecondNS(a.ended) - subMillisecondNS(a.started)) / 1e6;
    if (!Number.isFinite(ms) || ms < 0) return null;
    return ms;
  }
  const elapsed = ms => ms == null ? '' : ms < 1 ? '<1 ms' : ms < 1000 ? `${Math.round(ms)} ms` : `${(ms / 1000).toFixed(2)} s`;
  function usage(o) {
    if (!o) return '';
    const parts = [];
    if (o.input_tokens != null) parts.push(`${o.input_tokens} in`);
    if (o.output_tokens != null) parts.push(`${o.output_tokens} out`);
    if (o.total_tokens != null) parts.push(`${o.total_tokens} total`);
    return parts.length ? `Tokens: ${parts.join(' / ')}` : '';
  }
  const cost = (v, p) => v == null ? 'Unsettled' : `${v} billionths of ${p.currency}`;
  const problem = o => o && !['accepted', 'continued'].includes(o.kind);
  const issue = o => Boolean(problem(o) || o?.limit || o?.refusal || ['length', 'content_filter', 'filter'].includes(o?.finish));
  const detail = o => o && text(o.kind, o.code, o.limit, o.finish);
  const score = row => row.decisions.get(active);
  const applies = row => !selection || applicable.get(row.sample.case_id).has(active);
  const noGrade = row => !applies(row) ? 'Not applicable: this case has no key for the selected scorer.' :
    rules.size ? 'No grade recorded for this selection.' : 'No grades in this export.';
  const scoreLabel = g => g ? g.score ?? 'Ungraded' : '—';

  const jobs = evidence.map(e => {
    const {job, outcome: o} = e;
    const profile = profiles.get(job.profile_id), sample = cases.get(job.case_id);
    const totals = byProfile.get(profile.id);
    totals.total++;
    if (e.state === 'complete') totals.complete++;
    counts[e.state]++;
    const row = {e, sample, profile, decisions: new Map(), history: [], slowest: duration(e) ?? -1,
      hold: e.attempt > 0 && e.cost == null && ['running', 'blocked', 'complete'].includes(e.state),
      error: issue(o) || e.state === 'blocked', stopped: Boolean(o?.limit),
      tool: Boolean(o?.tool_calls?.length || e.turns?.some(t => t.outcome.tool_calls?.length))};
    if (row.hold) counts.hold++;
    if (e.response_id) entries.set(e.response_id, row);
    byJob.set(job.job_id, row);
    return row;
  });
  for (const g of grades) {
    const row = entries.get(g.response_id);
    row.decisions.set(group(g), g);
    if (g.status === 'ungraded') row.error = true;
  }
  for (const a of attempts) {
    const row = byJob.get(a.job_id);
    row.history.push(a);
    row.slowest = Math.max(row.slowest, duration(a) ?? -1);
  }
  for (const row of jobs) {
    row.history.sort((a, b) => a.attempt - b.attempt);
    row.recovered = row.e.state === 'complete' && !issue(row.e.outcome) &&
      row.history.some(a => a.attempt < row.e.attempt && issue(a.outcome));
    if (row.error) counts.error++;
    if (row.recovered) counts.recovered++;
    if (row.stopped) counts.stopped++;
  }
  for (const m of metrics) {
    const id = group(m);
    if (!rules.has(id)) {
      rules.set(id, new Map());
      $('scoring').add(new Option(rule(m), id));
    }
    rules.get(id).set(m.profile_id, m);
  }
  for (const p of profiles.values()) $('model').add(new Option(model(p), p.id));
  $('name').textContent = config.experiment;
  $('revision').textContent = config.revision;
  $('scope').textContent = text(plural(cases.size, 'case'), plural(profiles.size, 'profile'), plural(config.repeats, 'repeat'), plural(jobs.length, 'job'));
  $('rules').hidden = !rules.size;
  $('grade').disabled = !rules.size;
  if (selection) {
    $('graded').textContent = 'Graded / applicable';
    $('grade').add(new Option('Not applicable', 'na'));
  }
  $('method').textContent = rules.size ? 'Mean weights each scored case equally after averaging its graded repeats. Ungraded counts explicit decisions without a score.' : 'No grades in this export. Completion includes every accepted response.';
  if (rules.size) $('method').prepend(selection ? 'Each scorer includes the selected keys across applicable cases. ' :
    'History shows recorded decisions by scorer, rule and key revision. Case applicability is unknown. ');
  for (const [id, label] of Object.entries({complete: 'Complete', pending: 'Pending', running: 'Running', blocked: 'Blocked', error: 'Errors', hold: 'On hold'})) {
    if (!counts[id] && !['complete', 'pending', 'blocked'].includes(id)) continue;
    const b = el('button', id, el('strong', '', number(counts[id])), label);
    if (id === 'error') b.title = 'Blocked jobs, latest attempt errors, refusals, limits, truncation, filtering or ungraded decisions';
    b.onclick = () => { $('state').value = id; filter(); };
    $('counts').append(b);
  }
  function stat(value) {
    if (value == null) return '—';
    if (Math.abs(value) >= 1e5 || (value && Math.abs(value) < 0.001)) return String(value);
    return Number(value).toFixed(3);
  }
  function overview() {
    active = $('scoring').value;
    $('metrics').replaceChildren();
    for (const profile of profiles.values()) {
      const m = rules.get(active)?.get(profile.id);
      const {complete, total} = byProfile.get(profile.id);
      const link = el('button', 'link', profile.model);
      link.onclick = () => { $('model').value = profile.id; filter(); };
      const cell = (...args) => el('td', '', ...args);
      const graded = cell(number(m?.graded ?? 0));
      if (m?.applicable) {
        const bar = el('progress');
        bar.max = m.applicable;
        bar.value = m.graded;
        bar.setAttribute('aria-label', 'Graded jobs among applicable jobs');
        graded.prepend(bar);
        graded.append(` / ${number(m.applicable)}`);
      }
      $('metrics').append(el('tr', '', cell(link, el('span', 'profile', profile.id)),
        cell(el('strong', '', stat(m?.mean))), cell(number(m?.cases ?? 0)), cell(stat(m?.stderr)),
        graded, cell(number(m?.ungraded ?? 0)), cell(`${number(complete)} / ${number(total)}`)));
    }
    filter();
  }

  const searchCache = new WeakMap();
  function contains(obj, query) {
    if (!searchCache.has(obj)) searchCache.set(obj, JSON.stringify(obj).toLowerCase());
    return searchCache.get(obj).includes(query);
  }
  function filter() {
    const query = $('search').value.trim().toLowerCase();
    const profile = $('model').value, state = $('state').value, grade = $('grade').value;
    visible = jobs.filter(row => {
      const {e} = row, g = score(row);
      if (profile && row.profile.id !== profile) return false;
      if (state && !(state === e.state || (state === 'gap' && e.state !== 'complete') || row[state] === true)) return false;
      if (grade && !({graded: g?.status === 'graded', ungraded: g?.status === 'ungraded', missing: !g && applies(row), na: !applies(row),
        positive: g?.score > 0, negative: g?.score < 0, zero: g?.score === 0})[grade]) return false;
      return !query || contains(row.sample, query) || contains(row.profile, query) || contains(e, query) ||
        contains(row.history, query) || [...row.decisions.values()].some(d => contains(d, query));
    });
    const sort = $('sort').value;
    if (sort) visible.sort((a, b) => {
      if (sort === 'case') return a.sample.case_id.localeCompare(b.sample.case_id, undefined, {numeric: true});
      if (sort === 'repeat') return a.e.job.repeat - b.e.job.repeat;
      if (sort === 'slow') return b.slowest - a.slowest;
      const x = score(a)?.score, y = score(b)?.score;
      if (x == null || y == null) return (x == null) - (y == null);
      return (sort === 'low' ? 1 : -1) * (x - y);
    });
    $('matches').textContent = `${number(visible.length)} of ${number(jobs.length)}`;
    choose(0, true);
  }
  function choose(index, refresh = false) {
    const id = Math.max(0, Math.min(index, visible.length - 1));
    const page = Math.floor(id / pageSize);
    const old = position;
    position = id;
    selected = visible[id];
    const start = page * pageSize, end = Math.min(start + pageSize, visible.length);
    const list = $('rows');
    if (refresh || Math.floor(old / pageSize) !== page) {
      list.replaceChildren();
      if (!selected) list.append(note('No jobs match. Try clearing a filter.'));
      for (let i = start; i < end; i++) {
        const row = visible[i], {sample, e, profile} = row;
        const status = el('span', `dot ${e.state}`);
        status.title = e.state;
        const line = el('span', 'row-title', status, el('b', 'truncate', sample.case_id),
          el('span', 'score', applies(row) ? scoreLabel(score(row)) : 'N/A'));
        const prompt = sample.messages.at(-1).content;
        const meta = text(profile.id, `Repeat ${e.job.repeat}`, e.state, row.hold ? 'On hold' : '',
          row.stopped ? 'Stopped' : row.error ? 'Error' : '', row.recovered ? 'Recovered' : '');
        const b = el('button', 'job', line, el('span', 'truncate', prompt.slice(0, 240)), el('small', 'truncate', meta));
        b.onclick = () => {
          choose(i);
          if (matchMedia('(max-width: 760px)').matches) $('detail').scrollIntoView({block: 'start'});
        };
        list.append(b);
      }
      $('page').textContent = selected ? `${start + 1}–${end} of ${number(visible.length)}` : '0 jobs';
      $('back').disabled = !page;
      $('more').disabled = end >= visible.length;
      list.scrollTop = 0;
    }
    $('detail').hidden = !selected;
    if (!selected) return;
    list.querySelector('[aria-current]')?.removeAttribute('aria-current');
    const node = list.children[id - start];
    node.setAttribute('aria-current', 'true');
    if (list.contains(document.activeElement)) node.focus({preventScroll: true});
    const box = node.getBoundingClientRect(), pane = list.getBoundingClientRect();
    if (box.top < pane.top) list.scrollTop -= pane.top - box.top;
    if (box.bottom > pane.bottom) list.scrollTop += box.bottom - pane.bottom;
    $('prev').disabled = id === 0;
    $('next').disabled = id + 1 === visible.length;
    const {e, sample, profile} = selected;
    const heading = el('div', 'title', el('h3', '', sample.case_id), badge(e.state, e.state));
    if (selected.stopped) heading.append(badge('Stopped', 'error'));
    if (selected.recovered) heading.append(badge('Recovered after retry', 'complete'));
    if (selected.hold) heading.append(badge('Cost on hold', 'hold'));
    $('identity').replaceChildren(heading, el('small', '', text(model(profile), `Repeat ${e.job.repeat} of ${config.repeats}`, sample.group_id, sample.variant)));
    show();
  }

  function message(panel, kind, label, body, meta) {
    const heading = el('div', 'message-head', el('strong', '', label), el('small', '', meta));
    const item = el('article', `message ${kind}`, heading);
    if (body !== '' && body != null) item.append(block(body));
    panel.append(item);
    return item;
  }
  function calls(panel, list) {
    for (const call of list ?? []) message(panel, 'tool', `Tool call · ${call.name}`, call.arguments, call.id);
  }
  function prompt(panel, m) {
    const tool = m.role === 'tool';
    message(panel, tool ? 'tool' : 'prompt', tool ? 'Tool result' : m.role, m.content, m.tool_call_id);
    calls(panel, m.tool_calls);
  }
  function outcome(panel, turn) {
    const o = turn.outcome;
    if (!o) return;
    const a = selected.history[turn.attempt - 1] ?? (turn.attempt === selected.e.attempt ? selected.e : turn);
    const meta = text(`Attempt ${turn.attempt}`, elapsed(duration(a)), usage(o), a.actual_tokens != null ? `Actual tokens: ${a.actual_tokens}` : '');
    const item = message(panel, issue(o) ? 'failure' : 'answer', problem(o) ? o.kind : 'Assistant', o.text, meta);
    if (o.refusal) item.append(el('p', 'warning', `Refusal: ${o.refusal}`));
    if (o.code || o.limit || o.finish || problem(o)) item.append(el('small', '', detail(o)));
    calls(panel, o.tool_calls);
    if (o.submission != null) message(panel, 'answer', 'Submission', o.submission, o.submission === '' ? 'Empty string' : '');
    for (const m of o.next?.messages ?? []) prompt(panel, m);
  }
  function transcript(panel) {
    const {sample, e} = selected;
    for (const m of sample.messages) prompt(panel, m);
    for (const t of e.turns ?? []) outcome(panel, t);
    if (e.outcome?.kind !== 'continued') outcome(panel, e);
    if (selected.stopped) panel.append(note(`Stopped: ${e.outcome.limit}. No valid final answer.`));
    if (e.state !== 'complete') panel.append(note(`No final answer · ${text(e.state, detail(e.outcome))}`));
    const g = score(selected);
    if (g) {
      const b = el('button', 'decision', el('strong', '', `Score ${scoreLabel(g)}`), el('span', '', rule(g)), el('span', 'spacer'), '›');
      b.onclick = () => { view = 'grades'; show(); };
      panel.append(b);
    } else if (e.state === 'complete') panel.append(note(noGrade(selected)));
  }
  function scoring(panel) {
    if (!score(selected)) panel.append(note(noGrade(selected)));
    const decisions = [...selected.decisions.values()].sort((a, b) => (group(b) === active) - (group(a) === active));
    for (const g of decisions) {
      const card = el('article', 'record', el('h4', '', g.scorer, group(g) === active ? badge('Selected') : null));
      card.append(facts({'Rule revision': g.revision, 'Key revision': g.key_revision, Status: g.status, Score: g.score,
        Extracted: g.extracted, Reason: g.reason, 'Key digest': g.key_digest}));
      panel.append(card);
    }
  }
  function history(panel) {
    const {e, history, profile} = selected;
    if (!e.attempt) { panel.append(note('No attempt recorded.')); return; }
    const records = history.length ? history : [...(e.turns ?? []).filter(t => t.attempt !== e.attempt), e];
    if (!history.length) panel.append(note('Attempt log unavailable. Showing saved turns and the latest job record.'));
    for (const a of records) {
      const o = a.outcome;
      const card = el('article', 'record', el('h4', '', `Attempt ${a.attempt}`, badge(o?.kind ?? 'running', issue(o) ? 'error' : '')));
      card.append(facts({Started: a.started, Ended: a.ended, Duration: elapsed(duration(a)), Model: o?.served_model,
        Outcome: detail(o), 'Request ID': o?.request_id, 'Input tokens': o?.input_tokens, 'Output tokens': o?.output_tokens,
        'Total tokens': o?.total_tokens, 'Actual tokens': history.length ? a.actual_tokens ?? 'Unknown' : null, 'Quota tokens': a.tokens,
        [history.length ? 'Original cost' : 'Cost']: cost(a.cost, profile), Reserved: a.reserved == null ? '' : cost(a.reserved, profile),
        Resolved: a.resolved, 'Resolved cost': a.resolution && cost(a.resolution.cost, profile),
        'Resolved tokens': a.resolution?.tokens, Reason: a.resolution?.reason}));
      card.append(disclosure('Full record', a));
      panel.append(card);
    }
  }
  function metadata(panel) {
    const {sample, profile, e} = selected;
    panel.append(facts({'Job ID': e.job.job_id, 'Response ID': e.response_id, 'Group': sample.group_id, Variant: sample.variant,
      Protocol: profile.protocol, Profile: profile.id, Revision: profile.revision, Model: profile.model, 'Served model': e.outcome?.served_model,
      'Turn limit': e.job.turn_limit ?? 1, 'Case token limit': sample.token_limit, 'Case cost limit': sample.cost_limit == null ? '' : cost(sample.cost_limit, profile),
      'Input bound': profile.input_bound, 'Max output tokens': profile.max_output, 'Account token limit': profile.token_limit,
      'Account cost cap': cost(profile.cap, profile), 'Limit mode': profile.limit_mode ?? 'reserve', 'Tokens per minute': profile.tpm,
      'Requests per minute': profile.rpm, Concurrency: profile.concurrency, 'Stop reason': e.outcome?.limit,
      'Latest cost': e.attempt ? cost(e.cost, profile) : '', 'Latest attempt': e.attempt, 'Request digest': e.job.request_digest}));
    if (sample.follow_ups?.length) panel.append(disclosure('Planned follow-ups', sample.follow_ups));
    if (sample.tools?.length) panel.append(disclosure('Available tools', sample.tools));
    for (const [key, obj] of Object.entries({Case: sample, Profile: profile, Evidence: e, 'Run metadata': data.metadata, 'Export summary': data.summary})) {
      if (obj) panel.append(disclosure(key, obj));
    }
  }
  function show() {
    for (const b of tabs) b.setAttribute('aria-pressed', String(b.dataset.view === view));
    const panel = $('content');
    panel.replaceChildren();
    ({transcript, grades: scoring, attempts: history, metadata})[view](panel);
    panel.scrollTop = 0;
  }
  $('run').onclick = () => {
    const panel = $('run-data');
    panel.replaceChildren(facts({Experiment: config.experiment, Revision: config.revision, Manifest: plan.id,
      Cases: cases.size, Repeats: config.repeats, Profiles: profiles.size, Jobs: jobs.length, 'Missing answers': jobs.length - counts.complete,
      'Cost on hold': counts.hold, 'Jobs with errors': counts.error, Stopped: counts.stopped, 'Recovered after retry': counts.recovered,
      'Grade records': grades.length, 'Attempt records': attempts.length}));
    panel.append(note('Errors include blocked jobs, latest attempt failures, refusals, limits, length stops, filters and ungraded decisions across all revisions. Recovered jobs completed successfully after an earlier failed attempt.'));
    panel.append(disclosure('Configuration', config));
    if (data.metadata) panel.append(disclosure('Run metadata', data.metadata));
    if (data.summary) panel.append(disclosure('Export summary', data.summary));
    $('info').showModal();
  };
  $('close').onclick = () => $('info').close();
  $('theme').onclick = () => {
    const root = document.documentElement;
    const dark = root.dataset.theme ? root.dataset.theme === 'dark' : matchMedia('(prefers-color-scheme: dark)').matches;
    root.dataset.theme = dark ? 'light' : 'dark';
  };
  for (const b of tabs) b.onclick = () => { view = b.dataset.view; show(); };
  for (const id of ['model', 'state', 'grade', 'sort']) $(id).onchange = filter;
  $('scoring').onchange = overview;
  $('search').oninput = filter;
  $('prev').onclick = () => choose(position - 1);
  $('next').onclick = () => choose(position + 1);
  $('back').onclick = () => choose((Math.floor(position / pageSize) - 1) * pageSize);
  $('more').onclick = () => choose((Math.floor(position / pageSize) + 1) * pageSize);
  $('reset').onclick = () => {
    for (const id of ['model', 'state', 'grade', 'sort', 'search']) $(id).value = '';
    filter();
  };
  document.addEventListener('keydown', event => {
    if (event.altKey || event.metaKey || event.ctrlKey || $('info').open) return;
    if (event.key === 'Escape') { $('reset').click(); $('search').blur(); return; }
    if (event.target.matches('input, select')) return;
    if (event.key === '/') { event.preventDefault(); $('search').focus(); return; }
    const delta = ['j', 'ArrowDown'].includes(event.key) ? 1 : ['k', 'ArrowUp'].includes(event.key) ? -1 : 0;
    if (delta && selected) { event.preventDefault(); choose(position + delta); }
  });
  overview();
})();
