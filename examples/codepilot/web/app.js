// codepilot's page. No framework and no build step: it talks to codepilot's
// own /api routes and nothing else, and everything the agent says is put into
// the page as text, never as markup.
'use strict';

const $ = (id) => document.getElementById(id);

const state = {
  session: null,  // the open conversation's id
  running: null,  // the task the chat is following
  lastSeq: -1,    // the last sequence number seen on that task's stream
  follow: null,   // aborts the chat's stream
  pending: null,  // aborts a message not yet accepted
  feed: null,     // aborts the activity feed
  feedLast: '',   // the last id seen on the activity feed
  titles: new Map(),
  files: false,
};

const sleep = (ms, signal) => new Promise((resolve) => {
  const t = setTimeout(resolve, ms);
  if (signal) signal.addEventListener('abort', () => { clearTimeout(t); resolve(); }, { once: true });
});

function el(tag, className, text) {
  const node = document.createElement(tag);
  if (className) node.className = className;
  if (text !== undefined) node.textContent = text;
  return node;
}

// randomId is the page's own id for a message, kept for every retry of it.
// codepilot turns it into the task's Idempotency-Key, so a retry after a lost
// connection gets the task the first attempt started, not a second one.
function randomId() {
  const bytes = new Uint8Array(16);
  crypto.getRandomValues(bytes);
  return Array.from(bytes, (b) => b.toString(16).padStart(2, '0')).join('');
}

async function errorOf(res) {
  try {
    const body = await res.json();
    return (body.error && body.error.message) || res.statusText;
  } catch {
    return res.statusText || 'Something went wrong.';
  }
}

async function getJSON(path) {
  const res = await fetch(path);
  if (res.status === 401) {
    signedOut();
    throw new Error('signed out');
  }
  if (!res.ok) {
    const err = new Error(await errorOf(res));
    err.status = res.status;
    throw err;
  }
  return res.json();
}

function post(path, body) {
  return fetch(path, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(body || {}),
  });
}

// readSSE reads a Server-Sent Events response and calls onEvent for each
// event: {id, event, data}. id is undefined when the frame had no id line and
// '' when it had an empty one, which means "forget the resume point". Lines end
// in \n: this page only reads codepilot's own streams, and codepilot writes
// them that way.
async function readSSE(res, onEvent) {
  const reader = res.body.pipeThrough(new TextDecoderStream()).getReader();
  let buffer = '';
  let frame = { id: undefined, event: '', data: [] };
  for (;;) {
    const { value, done } = await reader.read();
    if (done) return;
    buffer += value;
    let nl;
    while ((nl = buffer.indexOf('\n')) >= 0) {
      const line = buffer.slice(0, nl);
      buffer = buffer.slice(nl + 1);
      if (line === '') {
        if (frame.data.length) {
          let data = null;
          try { data = JSON.parse(frame.data.join('\n')); } catch { data = null; }
          onEvent({ id: frame.id, event: frame.event, data });
        }
        frame = { id: undefined, event: '', data: [] };
        continue;
      }
      if (line.startsWith(':')) continue; // a keep-alive
      const colon = line.indexOf(':');
      const field = colon < 0 ? line : line.slice(0, colon);
      let value2 = colon < 0 ? '' : line.slice(colon + 1);
      if (value2.startsWith(' ')) value2 = value2.slice(1);
      if (field === 'data') frame.data.push(value2);
      else if (field === 'event') frame.event = value2;
      else if (field === 'id') frame.id = value2;
    }
  }
}

// answerText is the text of a response's messages. Tool calls and reasoning
// are how the agent got there, not what it said.
function answerText(resp) {
  const parts = [];
  for (const item of (resp && resp.output) || []) {
    if (item.type !== 'message') continue;
    const text = (item.content || []).map((p) => p.text || '').join('').trim();
    if (text) parts.push(text);
  }
  return parts.join('\n\n');
}

function statusLine(resp) {
  switch (resp && resp.status) {
    case 'completed': return '';
    case 'cancelled': return 'Stopped.';
    case 'incomplete': {
      const reason = resp.incomplete_details && resp.incomplete_details.reason;
      return 'Stopped early' + (reason ? ': ' + reason : '') + '.';
    }
    case 'failed': return 'Failed' + (resp.error && resp.error.message ? ': ' + resp.error.message : '') + '.';
    default: return '';
  }
}

// --- signing in ------------------------------------------------------------

async function boot() {
  const me = await (await fetch('/api/me')).json();
  $('harness').textContent = me.harness ? 'on ' + me.harness : '';
  state.files = Boolean(me.files);
  if (!me.user) {
    showSignIn(me.users || []);
    return;
  }
  $('signin').hidden = true;
  $('workspace').hidden = false;
  $('who').hidden = false;
  $('user').textContent = me.user;
  await loadSessions();
  const id = location.hash.slice(1);
  if (id) await openSession(id);
  else newConversation();
}

function showSignIn(users) {
  stopFollowing();
  closeFeed();
  $('workspace').hidden = true;
  $('who').hidden = true;
  $('signin').hidden = false;
  const box = $('users');
  box.replaceChildren();
  for (const user of users) {
    const b = el('button', 'primary', 'Sign in as ' + user);
    b.type = 'button';
    b.addEventListener('click', async () => {
      const res = await post('/api/login', { user });
      if (res.ok) boot();
    });
    box.append(b);
  }
}

function signedOut() {
  fetch('/api/me').then((r) => r.json()).then((me) => showSignIn(me.users || []));
}

// --- the sidebar -----------------------------------------------------------

async function loadSessions() {
  const { sessions } = await getJSON('/api/sessions');
  const list = $('sessions');
  list.replaceChildren();
  for (const s of sessions) {
    state.titles.set(s.id, s.title || s.id);
    const li = el('li');
    const a = el('a', s.id === state.session ? 'current' : '', s.title || 'Untitled');
    a.href = '#' + s.id;
    const when = el('span', 'when', s.status + ' · ' + new Date(s.updated_at * 1000).toLocaleString());
    li.append(a, when);
    list.append(li);
  }
}

// --- one turn of the chat --------------------------------------------------

class Turn {
  constructor(userText) {
    this.li = el('li', 'turn');
    this.you = el('div', 'you', userText);
    this.agent = el('div', 'agent');
    this.tools = el('ul', 'tools');
    this.text = el('div', 'text');
    this.meta = el('div', 'meta');
    this.files = el('ul', 'turn-files');
    this.agent.append(this.tools, this.text, this.meta, this.files);
    this.li.append(this.you, this.agent);
    this.calls = new Map();
    $('transcript').append(this.li);
  }

  scroll() { this.li.scrollIntoView({ block: 'end' }); }

  // reset clears what a replay of the stream is about to send again.
  reset() {
    this.text.textContent = '';
    this.tools.replaceChildren();
    this.calls.clear();
    this.meta.textContent = '';
    this.li.classList.add('working');
  }

  // append adds to the text node rather than rewriting textContent, which
  // would copy the whole answer again for every fragment of a long one.
  append(delta) {
    this.li.classList.add('working');
    const last = this.text.lastChild;
    if (last && last.nodeType === Node.TEXT_NODE) last.appendData(delta);
    else this.text.append(delta);
    this.scroll();
  }

  // tool shows a tool call as it happens. Only some harnesses report them
  // (claude-code, on uhpd), so on the rest this never runs.
  tool(item) {
    let row = this.calls.get(item.id || item.call_id);
    if (!row) {
      row = el('li');
      this.calls.set(item.id || item.call_id, row);
      this.tools.append(row);
    }
    const args = (item.arguments || '').replace(/\s+/g, ' ');
    row.textContent = '▸ ' + (item.name || 'tool') + (args ? ' ' + args.slice(0, 160) : '');
    this.scroll();
  }

  note(message) {
    this.meta.textContent = message;
  }

  finish(resp) {
    this.li.classList.remove('working');
    const text = answerText(resp);
    if (text) this.text.textContent = text; // the stored answer is the authoritative one
    this.meta.textContent = statusLine(resp);
    this.li.dataset.status = resp ? resp.status : '';
  }

  refused(message) {
    this.li.classList.remove('working');
    this.li.classList.add('refused');
    this.meta.textContent = 'Not sent. ' + message;
  }

  showFiles(session, files) {
    this.files.replaceChildren(...files.map((f) => fileLink(session, f)));
  }
}

function fileLink(session, f) {
  const li = el('li');
  const a = el('a', '', f.filename);
  a.href = '/api/sessions/' + encodeURIComponent(session) + '/files/' + encodeURIComponent(f.id);
  // A bare download attribute: the name comes from codepilot's
  // Content-Disposition header, which is what keeps 报告.md its name.
  a.setAttribute('download', '');
  li.append(a, el('span', 'when', ' ' + f.bytes + ' bytes'));
  return li;
}

// --- following a task ------------------------------------------------------

function stopFollowing() {
  if (state.follow) state.follow.abort();
  if (state.pending) state.pending.abort();
  state.follow = null;
  state.pending = null;
  state.running = null;
  $('stop').hidden = true;
}

function beginFollowing() {
  stopFollowing();
  state.follow = new AbortController();
  return state.follow.signal;
}

function following(id) {
  state.running = id;
  $('stop').hidden = !id;
}

// learn notes the task a stream belongs to, and the conversation it is in. A
// first message starts a conversation, and this is where the page finds out
// which one.
function learn(resp) {
  if (!resp || !resp.id) return;
  following(resp.id);
  const session = resp.metadata && resp.metadata.session_id;
  if (session && session !== state.session) {
    state.session = session;
    history.replaceState(null, '', '#' + session); // no hashchange, so nothing reloads
    loadSessions();
  }
}

// readTask reads a task's stream into a turn, and reports whether its final
// event arrived.
async function readTask(res, turn) {
  let ended = false;
  await readSSE(res, (ev) => {
    if (ev.id) state.lastSeq = Number(ev.id);
    const d = ev.data || {};
    switch (ev.event) {
      case 'response.created':
        learn(d.response);
        break;
      case 'response.output_text.delta':
        turn.append(d.delta || '');
        break;
      case 'response.output_item.added':
      case 'response.output_item.done':
        if (d.item && d.item.type === 'function_call') turn.tool(d.item);
        break;
      case 'response.completed':
      case 'response.incomplete':
      case 'response.failed':
        turn.finish(d.response);
        ended = true;
        break;
      case 'error':
        turn.note(d.message || 'The agent reported a problem and carried on.');
        break;
      case 'codepilot.waiting':
        turn.note(d.message);
        break;
      case 'codepilot.gone':
        turn.note(d.message);
        ended = true;
        break;
      default:
        break; // an event this page does not show
    }
  });
  return ended;
}

// rejoin follows a running task through codepilot's events route: after a
// reload (fresh, from the start of the task) or after a dropped connection
// (from the last event seen, which the page sends as Last-Event-ID).
async function rejoin(id, turn, fresh, signal) {
  following(id);
  for (let attempt = 0; attempt < 30 && !signal.aborted; attempt++) {
    const headers = {};
    if (fresh) turn.reset();
    else if (state.lastSeq >= 0) headers['Last-Event-ID'] = String(state.lastSeq);
    try {
      const res = await fetch('/api/responses/' + encodeURIComponent(id) + '/events', { headers, signal });
      if (res.status === 401) return signedOut();
      if (res.status === 404) {
        turn.note('This answer can no longer be followed.');
        break;
      }
      if (res.ok) {
        fresh = false;
        if (await readTask(res, turn)) break;
      }
    } catch {
      if (signal.aborted) return;
    }
    await sleep(Math.min(500 * 2 ** attempt, 8000), signal);
  }
  if (!signal.aborted) done();
}

// done is the end of a task the chat was following.
function done() {
  following(null);
  loadSessions();
  loadFiles();
}

// send posts a message and follows its answer. The answer already being
// followed is left alone until the server has accepted this one: while the
// agent is still working, the server refuses a second message in the same
// conversation (session_busy), and the first answer carries on streaming.
async function send(text) {
  if (state.pending) state.pending.abort();
  const ctrl = new AbortController();
  state.pending = ctrl;
  const signal = ctrl.signal;
  const turn = new Turn(text);
  turn.li.classList.add('working');
  turn.scroll();
  const body = { text, session_id: state.session || '', message_id: randomId() };

  // Retried with the same message_id when the request never got an answer,
  // so a retry cannot start a second task.
  let res;
  for (let attempt = 0; ; attempt++) {
    try {
      res = await fetch('/api/messages', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(body),
        signal,
      });
      break;
    } catch {
      if (signal.aborted) return;
      if (attempt >= 2) {
        turn.refused('codepilot cannot be reached.');
        return;
      }
      await sleep(1000 * (attempt + 1), signal);
    }
  }
  if (state.pending === ctrl) state.pending = null;
  if (res.status === 401) return signedOut();
  if (!res.ok) {
    // 409 is session_busy: the agent is still on the last message.
    turn.refused(await errorOf(res));
    return;
  }
  // Accepted: this answer is the one the chat follows now.
  if (state.follow) state.follow.abort();
  state.follow = ctrl;
  $('message').value = '';
  state.lastSeq = -1;
  let ended = false;
  try {
    ended = await readTask(res, turn);
  } catch {
    if (signal.aborted) return;
  }
  if (ended) done();
  else if (state.running) await rejoin(state.running, turn, false, signal);
}

async function stop() {
  const id = state.running;
  if (!id) return;
  $('stop').disabled = true;
  try {
    const res = await post('/api/responses/' + encodeURIComponent(id) + '/cancel');
    if (!res.ok) showNotice(await errorOf(res));
  } finally {
    $('stop').disabled = false;
  }
}

// --- a conversation --------------------------------------------------------

function showNotice(message) {
  const n = $('notice');
  n.textContent = message || '';
  n.hidden = !message;
}

function newConversation() {
  stopFollowing();
  state.session = null;
  history.replaceState(null, '', location.pathname);
  $('transcript').replaceChildren();
  $('files').hidden = true;
  showNotice('');
  loadSessions();
  $('message').focus();
}

async function openSession(id) {
  const signal = beginFollowing();
  state.session = id;
  $('transcript').replaceChildren();
  $('files').hidden = true;
  showNotice('');
  let view;
  try {
    view = await getJSON('/api/sessions/' + encodeURIComponent(id));
  } catch (err) {
    state.session = null;
    showNotice(err.status === 404 ? 'No such conversation.' : err.message);
    return;
  }
  if (signal.aborted) return;
  let last = null;
  for (const t of view.turns) {
    last = new Turn(t.user);
    last.text.textContent = t.assistant;
    last.meta.textContent = statusLine({ status: t.status });
    last.showFiles(id, t.files || []);
  }
  loadSessions();
  loadFiles();
  if (view.running && last) {
    state.lastSeq = -1;
    await rejoin(view.running, last, true, signal);
  }
}

async function loadFiles() {
  const box = $('files');
  if (!state.files || !state.session) {
    box.hidden = true;
    return;
  }
  const session = state.session;
  try {
    const { files } = await getJSON('/api/sessions/' + encodeURIComponent(session) + '/files');
    if (session !== state.session) return;
    $('file-list').replaceChildren(...files.map((f) => fileLink(session, f)));
    $('archive').href = '/api/sessions/' + encodeURIComponent(session) + '/archive';
    box.hidden = files.length === 0;
  } catch {
    box.hidden = true;
  }
}

// --- the activity tab ------------------------------------------------------

function closeFeed() {
  if (state.feed) state.feed.abort();
  state.feed = null;
}

const cards = new Map();

function clearCards() {
  cards.clear();
  $('tasks').replaceChildren();
}

function cardFor(id, session) {
  let card = cards.get(id);
  if (card) return card;
  const li = el('li', 'task');
  const head = el('div', 'task-head');
  const link = el('a', '', state.titles.get(session) || session || id);
  link.href = '#' + (session || '');
  if (session && !state.titles.has(session)) {
    // A conversation started since the sidebar was read: read it again for
    // the title.
    loadSessions().then(() => { link.textContent = state.titles.get(session) || link.textContent; }, () => {});
  }
  const status = el('span', 'status', 'running');
  const stopButton = el('button', 'danger small', 'Stop');
  stopButton.type = 'button';
  stopButton.addEventListener('click', async () => {
    const res = await post('/api/responses/' + encodeURIComponent(id) + '/cancel');
    if (!res.ok) status.textContent = await errorOf(res);
  });
  head.append(link, status, stopButton);
  const tail = el('div', 'tail');
  li.append(head, tail);
  $('tasks').prepend(li);
  card = { li, status, stop: stopButton, tail, text: '' };
  cards.set(id, card);
  return card;
}

function onFeedEvent(ev) {
  if (ev.id === '') state.feedLast = '';
  else if (ev.id !== undefined) state.feedLast = ev.id;
  if (ev.event === 'codepilot.reset') {
    clearCards();
    return;
  }
  const d = ev.data || {};
  if (!d.response_id) return; // a notice about the feed itself
  const card = cardFor(d.response_id, d.session_id);
  switch (ev.event) {
    case 'response.output_text.delta':
      card.text = (card.text + (d.delta || '')).slice(-600);
      card.tail.textContent = card.text;
      break;
    case 'response.completed':
    case 'response.incomplete':
    case 'response.failed': {
      const resp = d.response || {};
      card.status.textContent = resp.status || 'ended';
      card.stop.hidden = true;
      const text = answerText(resp);
      if (text) card.tail.textContent = text.slice(-600);
      break;
    }
    default:
      break;
  }
}

async function openFeed() {
  closeFeed();
  const ctrl = new AbortController();
  state.feed = ctrl;
  for (let attempt = 0; !ctrl.signal.aborted; attempt++) {
    const headers = {};
    // Without a resume point the feed starts with everything the server still
    // holds, so whatever is on screen would arrive twice.
    if (state.feedLast) headers['Last-Event-ID'] = state.feedLast;
    else clearCards();
    try {
      const res = await fetch('/api/activity', { headers, signal: ctrl.signal });
      if (res.status === 401) return signedOut();
      if (res.ok) {
        attempt = 0;
        await readSSE(res, onFeedEvent);
      }
    } catch {
      if (ctrl.signal.aborted) return;
    }
    await sleep(Math.min(1000 * 2 ** attempt, 10000), ctrl.signal);
  }
}

function showTab(name) {
  const chat = name === 'chat';
  $('tab-chat').setAttribute('aria-selected', String(chat));
  $('tab-activity').setAttribute('aria-selected', String(!chat));
  $('chat').hidden = !chat;
  $('activity').hidden = chat;
  if (chat) closeFeed();
  else openFeed();
}

// --- wiring ----------------------------------------------------------------

document.addEventListener('DOMContentLoaded', () => {
  $('composer').addEventListener('submit', (e) => {
    e.preventDefault();
    const text = $('message').value.trim();
    if (text) send(text);
  });
  $('message').addEventListener('keydown', (e) => {
    if (e.key === 'Enter' && (e.ctrlKey || e.metaKey)) {
      e.preventDefault();
      $('composer').requestSubmit();
    }
  });
  $('stop').addEventListener('click', stop);
  $('new-chat').addEventListener('click', newConversation);
  $('tab-chat').addEventListener('click', () => showTab('chat'));
  $('tab-activity').addEventListener('click', () => showTab('activity'));
  $('signout').addEventListener('click', async () => {
    await post('/api/logout');
    state.session = null;
    history.replaceState(null, '', location.pathname);
    boot();
  });
  window.addEventListener('hashchange', () => {
    const id = location.hash.slice(1);
    showTab('chat');
    if (id) openSession(id);
    else newConversation();
  });
  boot();
});
