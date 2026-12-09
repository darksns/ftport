import './style.css';
import * as Go from '../wailsjs/go/main/App';
import { EventsOn, OnFileDrop } from '../wailsjs/runtime/runtime';
import { icon, fileIconName } from './icons';

// ---------------------------------------------------------------- state
const S = {
  store: { folders: [], sites: [] },
  open: new Set(JSON.parse(localStorage.getItem('openFolders') || '[]')),
  filter: '',
  connected: new Set(),
  sort: { key: 'name', dir: 1 },
  editingPath: false,
  jobs: new Map(),
  edits: new Map(),
  tab: 'queue',          // bottom panel
  tabs: [],              // open sites
  cur: null,             // active tab
  history: JSON.parse(localStorage.getItem('lastPaths') || '{}'),
  settings: {},
};

// Per-tab state lives on tab objects; S.site, S.cwd… read the active tab.
// anchor is where a Shift selection starts, cursor the row the arrows move
// from. navTo is the folder a listing is running for.
const blankTab = () => ({ key: Math.random().toString(36).slice(2), site: null, root: '/', cwd: '/', entries: [], sel: new Set(), anchor: null, cursor: null, loading: false, error: '', stale: false, navTo: null, refreshAfter: false });
S.cur = blankTab();
for (const k of ['site', 'root', 'cwd', 'entries', 'sel', 'anchor', 'cursor', 'loading']) {
  Object.defineProperty(S, k, { get: () => S.cur[k], set: (v) => { S.cur[k] = v; } });
}

const $ = (s, el = document) => el.querySelector(s);
const esc = (s) => String(s ?? '').replace(/[&<>"']/g, (c) => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c]));
const joinPath = (a, b) => (a.endsWith('/') ? a : a + '/') + b;
const parentOf = (p) => { const i = p.replace(/\/$/, '').lastIndexOf('/'); return i <= 0 ? '/' : p.slice(0, i); };
const baseName = (p) => p.replace(/\/$/, '').split('/').pop() || '/';

function fmtSize(n) {
  if (n == null) return '';
  if (n < 1024) return n + ' B';
  const u = ['KB', 'MB', 'GB', 'TB']; let i = -1;
  do { n /= 1024; i++; } while (n >= 1024 && i < u.length - 1);
  return n.toFixed(n < 10 ? 1 : 0) + ' ' + u[i];
}
function fmtDate(s) {
  if (!s || s.startsWith('0001')) return '';
  const d = new Date(s);
  return d.toLocaleDateString('it-IT', { day: '2-digit', month: '2-digit', year: 'numeric' }) + ' ' + d.toLocaleTimeString('it-IT', { hour: '2-digit', minute: '2-digit' });
}
// with seconds: several versions of a file can be saved in the same minute
function fmtDateSec(s) {
  if (!s || s.startsWith('0001')) return '';
  const d = new Date(s);
  return d.toLocaleDateString('it-IT', { day: '2-digit', month: '2-digit', year: 'numeric' }) + ' ' + d.toLocaleTimeString('it-IT', { hour: '2-digit', minute: '2-digit', second: '2-digit' });
}
const protoLabel = (p) => ({ ftp: 'FTP', ftps: 'FTPS', 'ftps-implicit': 'FTPS-I', sftp: 'SFTP' }[p] || p);


// ---------------------------------------------------------------- toasts
function toast(msg, err = false) {
  const t = document.createElement('div');
  t.className = 'toast' + (err ? ' err' : '');
  t.textContent = msg;
  $('.toasts').appendChild(t);
  setTimeout(() => t.remove(), err ? 6000 : 2600);
}
const rawErr = (e) => String(e?.message ?? e ?? '').replace(/^Error:\s*/, '');
const needsPassword = (e) => rawErr(e).startsWith('NEED_PASSWORD');
// the codes the server side uses to ask for a password or a confirmation are
// handled where the site connects (openSite); anywhere else they read as text
const errMsg = (e) => {
  const r = rawErr(e);
  if (r === 'NEED_PASSWORD') return 'Password richiesta: collegati al sito per inserirla';
  if (r.includes('CERT_UNTRUSTED:')) return 'Certificato del server da verificare: collegati al sito per confermarlo';
  if (r.includes('HOSTKEY_UNTRUSTED:')) return 'Chiave del server da verificare: collegati al sito per confermarla';
  return r.replace(/^NEED_PASSWORD:?\s*/, '') || 'Errore sconosciuto';
};

// ---------------------------------------------------------------- layout
document.querySelector('#app').innerHTML = `
<div class="app">
  <aside class="sidebar">
    <div class="drag"></div>
    <div class="side-search"><input id="search" placeholder="Cerca siti…" spellcheck="false"></div>
    <div class="tree" id="tree"></div>
    <div class="side-foot">
      <button class="btn" id="bNewSite" title="Nuovo sito">${icon('plus')}<span>Sito</span></button>
      <button class="btn" id="bNewFolder" title="Nuova cartella">${icon('folderPlus')}<span>Cartella</span></button>
      <button class="btn icon" id="bImport" title="Importa">${icon('import')}</button>
      <button class="btn icon" id="bSettings" title="Impostazioni">${icon('settings')}</button>
    </div>
    <div class="resizer" id="sideRes"></div>
  </aside>
  <section class="main">
    <div class="topbar"><div class="tabbar" id="tabbar"></div><div class="sub" id="sub"></div><span id="status"></span></div>
    <div class="toolbar" id="toolbar"></div>
    <div class="files" id="files"></div>
    <div class="bottom">
      <div class="hres" id="botRes"></div>
      <div class="tabs" id="tabs"></div>
      <div class="panel" id="panel"></div>
    </div>
  </section>
</div>
<div class="toasts"></div>`;

// ---------------------------------------------------------------- sidebar
async function loadStore() {
  try { S.store = await Go.GetStore(); } catch (e) { toast(errMsg(e), true); }
  for (const t of S.tabs) t.site = S.store.sites.find((s) => s.id === t.site.id) || t.site;
  renderTabs();
  renderTree();
  renderTop();
}

function buildTree() {
  const root = { name: '', path: '', folders: new Map(), sites: [] };
  const node = (path) => {
    let n = root;
    if (!path) return n;
    let acc = '';
    for (const part of path.split('/')) {
      acc = acc ? acc + '/' + part : part;
      if (!n.folders.has(part)) n.folders.set(part, { name: part, path: acc, folders: new Map(), sites: [] });
      n = n.folders.get(part);
    }
    return n;
  };
  S.store.folders.forEach(node);
  S.store.sites.forEach((s) => node(s.folder || '').sites.push(s));
  return root;
}
const countSites = (n) => n.sites.length + [...n.folders.values()].reduce((a, f) => a + countSites(f), 0);

function renderTree() {
  const q = S.filter.trim().toLowerCase();
  const el = $('#tree');
  let html = '';
  if (q) {
    const hits = S.store.sites.filter((s) => (s.path + ' ' + s.host + ' ' + (s.user || '')).toLowerCase().includes(q));
    html = hits.map((s) => siteRow(s, 0, true)).join('') || '<div class="nothing">Nessun sito</div>';
  } else {
    const walk = (n, depth) => {
      const fs = [...n.folders.values()].sort((a, b) => a.name.localeCompare(b.name, 'it', { sensitivity: 'base' }));
      for (const f of fs) {
        const open = S.open.has(f.path);
        html += `<div class="tree-row folder" data-folder="${esc(f.path)}" style="padding-left:${6 + depth * 14}px">
          <span class="caret ${open ? 'open' : ''}">${icon('chevron')}</span><span class="ico folder-ic">${icon(open ? 'folderOpen' : 'folder')}</span>
          <span class="label">${esc(f.name)}</span><span class="tree-count">${countSites(f)}</span></div>`;
        if (open) walk(f, depth + 1);
      }
      n.sites.sort((a, b) => a.name.localeCompare(b.name, 'it', { sensitivity: 'base' })).forEach((s) => (html += siteRow(s, depth)));
    };
    walk(buildTree(), 0);
    if (!S.store.sites.length && !S.store.folders.length) {
      html = `<div class="nothing">Nessun sito salvato.<br><br><button class="btn" data-act="import-fz">Importa da FileZilla</button><br><br><button class="btn" data-act="import-tr">Importa da Transmit</button></div>`;
    }
  }
  el.innerHTML = html;
}

function siteRow(s, depth, showFolder = false) {
  const active = S.site?.id === s.id;
  return `<div class="tree-row site ${active ? 'active' : S.picked === s.id ? 'picked' : ''}" draggable="true" data-site="${esc(s.id)}" style="padding-left:${20 + depth * 14}px" title="${esc((s.user ? s.user + '@' : '') + s.host)}">
    <span class="ico">${icon('server')}</span><span class="label">${esc(showFolder ? s.path : s.name)}</span>
    ${tabFor(s.id) && S.connected.has(s.id) ? '<span class="dot"></span>' : ''}<span class="proto">${protoLabel(s.protocol)}</span></div>`;
}

$('#search').addEventListener('input', (e) => { S.filter = e.target.value; renderTree(); });

$('#tree').addEventListener('click', (e) => {
  const act = e.target.closest('[data-act]')?.dataset.act;
  if (act === 'import-fz') return doImport('filezilla');
  if (act === 'import-tr') return doImport('transmit');
  const f = e.target.closest('.folder');
  if (f) {
    const p = f.dataset.folder;
    S.open.has(p) ? S.open.delete(p) : S.open.add(p);
    localStorage.setItem('openFolders', JSON.stringify([...S.open]));
    return renderTree();
  }
  // one click selects the site, a double click connects (Modifica… is in
  // the context menu). The row is not re-rendered, or the second click of a
  // double click would land on a new element.
  const s = e.target.closest('.site');
  if (s) {
    S.picked = s.dataset.site;
    $('#tree').querySelectorAll('.site.picked').forEach((r) => r.classList.remove('picked'));
    if (!s.classList.contains('active')) s.classList.add('picked');
  }
});
$('#tree').addEventListener('dblclick', (e) => {
  const s = e.target.closest('.site');
  if (s) openSite(s.dataset.site);
});
$('#tree').addEventListener('contextmenu', (e) => {
  e.preventDefault();
  const s = e.target.closest('.site');
  const f = e.target.closest('.folder');
  if (s) {
    const site = S.store.sites.find((x) => x.id === s.dataset.site);
    menu(e, [
      ['Connetti', () => openSite(site.id)],
      ['Modifica…', () => editSiteDialog(site)],
      ['Duplica', async () => { await Go.DuplicateSite(site.id); loadStore(); }],
      ['Sposta in cartella…', () => moveSiteDialog(site)],
      ['Cronologia…', () => siteHistoryDialog(site)],
      S.connected.has(site.id) ? ['Disconnetti', () => disconnect(site.id)] : null,
      '-',
      ['Elimina sito…', () => confirmDialog(`Eliminare “${site.name}”?`, 'Verrà rimossa anche la password dal Portachiavi.', 'Elimina', async () => {
        await Go.DeleteSite(site.id);
        const t = tabFor(site.id); if (t) closeTab(t);
        loadStore();
      }), 'danger'],
    ]);
  } else if (f) {
    const p = f.dataset.folder;
    menu(e, [
      ['Nuovo sito qui…', () => editSiteDialog({ folder: p })],
      ['Nuova sottocartella…', () => promptDialog('Nuova sottocartella', 'Nome', '', async (v) => { await Go.AddFolder(p + '/' + v); S.open.add(p); loadStore(); })],
      ['Rinomina…', () => promptDialog('Rinomina cartella', 'Percorso', p, async (v) => { await Go.RenameFolder(p, v); loadStore(); })],
      '-',
      ['Elimina cartella', async () => { try { await Go.DeleteFolder(p); loadStore(); } catch (err) { toast('La cartella non è vuota', true); } }, 'danger'],
    ]);
  } else {
    menu(e, [
      ['Nuovo sito…', () => editSiteDialog({})],
      ['Nuova cartella…', newFolder],
    ]);
  }
});

// drag sites onto folders. With the WebView's own drop off (main.go) the page
// never gets the drop event: Wails reports the drop as a file drop with an
// empty path (OnFileDrop below), and siteDropped gets the element under the
// pointer. "Sposta in cartella…" in the context menu does the same.
let dragSite = null;
$('#tree').addEventListener('dragstart', (e) => {
  const s = e.target.closest('.site');
  if (!s) return;
  dragSite = s.dataset.site;
  e.dataTransfer.effectAllowed = 'move';
  e.dataTransfer.setData('text/plain', dragSite);
});
$('#tree').addEventListener('dragover', (e) => {
  if (!dragSite) return;
  e.preventDefault();
  document.querySelectorAll('.tree-row.drop').forEach((x) => x.classList.remove('drop'));
  e.target.closest('.folder')?.classList.add('drop');
});
$('#tree').addEventListener('dragend', () => {
  document.querySelectorAll('.tree-row.drop').forEach((x) => x.classList.remove('drop'));
  // the drop can be reported after dragend: the site is forgotten a bit later
  const id = dragSite;
  setTimeout(() => { if (dragSite === id) dragSite = null; }, 2000);
});
$('#tree').addEventListener('drop', (e) => { e.preventDefault(); siteDropped(e.target); });

async function siteDropped(el) {
  const id = dragSite;
  dragSite = null;
  document.querySelectorAll('.tree-row.drop').forEach((x) => x.classList.remove('drop'));
  if (!id || !el?.closest('#tree')) return;
  const f = el.closest('.folder');
  const over = el.closest('.site'); // dropped on a site: into its folder
  const folder = f ? f.dataset.folder : over ? (S.store.sites.find((x) => x.id === over.dataset.site)?.folder || '') : '';
  const site = S.store.sites.find((x) => x.id === id);
  if (!site || (site.folder || '') === folder) return;
  try { await Go.MoveSite(id, folder); } catch (e) { toast(errMsg(e), true); }
  loadStore();
}

$('#bNewSite').onclick = () => editSiteDialog({});
$('#bNewFolder').onclick = newFolder;
$('#bImport').onclick = (e) => menu(e, [
  ['Importa da FileZilla', () => doImport('filezilla')],
  ['Importa da Transmit', () => doImport('transmit')],
  '-',
  ['Importa da file FileZilla…', () => doImport('filezilla', true)],
]);
$('#bSettings').onclick = settingsDialog;

function newFolder() {
  promptDialog('Nuova cartella', 'Percorso (usa / per le sottocartelle)', '', async (v) => {
    await Go.AddFolder(v);
    loadStore();
  });
}

async function doImport(src, pick = false) {
  toast('Importazione in corso…');
  try {
    const r = await Go.Import(src, pick);
    const parts = [`${r.added} nuovi`, `${r.updated} aggiornati`];
    if (src === 'filezilla') parts.push(`${r.withPassword} password importate`);
    else parts.push('le password di Transmit vanno reinserite alla prima connessione');
    if (r.skipped?.length) parts.push(`${r.skipped.length} saltati`);
    toast((src === 'filezilla' ? 'FileZilla: ' : 'Transmit: ') + parts.join(' · '));
    S.open.add(src === 'filezilla' ? 'FileZilla' : 'Transmit');
    localStorage.setItem('openFolders', JSON.stringify([...S.open]));
    loadStore();
  } catch (e) { toast(errMsg(e), true); }
}

// resizers
function resizer(handle, apply) {
  handle.addEventListener('mousedown', (e) => {
    e.preventDefault();
    const move = (ev) => apply(ev);
    const up = () => { removeEventListener('mousemove', move); removeEventListener('mouseup', up); };
    addEventListener('mousemove', move); addEventListener('mouseup', up);
  });
}
const root = document.documentElement;
root.style.setProperty('--sidew', (localStorage.getItem('sidew') || 270) + 'px');
root.style.setProperty('--bottomh', (localStorage.getItem('bottomh') || 190) + 'px');
resizer($('#sideRes'), (e) => { const w = Math.max(190, Math.min(520, e.clientX)); root.style.setProperty('--sidew', w + 'px'); localStorage.setItem('sidew', w); });
resizer($('#botRes'), (e) => { const h = Math.max(90, Math.min(innerHeight - 220, innerHeight - e.clientY)); root.style.setProperty('--bottomh', h + 'px'); localStorage.setItem('bottomh', h); });

// ---------------------------------------------------------------- tabs & connection
function activate(t) {
  S.cur = t;
  S.editingPath = false;
  renderTabs(); renderTree(); renderTop(); renderToolbar(); renderFiles();
  if (t.stale && t.site && S.connected.has(t.site.id)) { t.stale = false; refreshTab(t); }
}

function tabFor(siteId) { return S.tabs.find((t) => t.site?.id === siteId); }

// openSite shows the site in its tab (creating one if needed) and connects.
// force reconnects even if the tab is already connected.
async function openSite(id, password = '', remember = false, force = false) {
  const site = S.store.sites.find((s) => s.id === id);
  if (!site) return;
  let t = tabFor(id);
  if (!t) {
    t = S.tabs.length === 0 ? S.cur : blankTab();
    if (!S.tabs.includes(t)) S.tabs.push(t);
    t.site = site;
  }
  t.site = site;
  activate(t);
  if (!force && !password && S.connected.has(id) && !t.error && t.root) return;
  t.entries = []; t.sel = new Set(); t.loading = true; t.error = '';
  if (S.cur === t) { renderToolbar(); renderFiles(); }
  try {
    const root = await Go.Connect(id, password, remember);
    if (!S.tabs.includes(t)) { // closed while connecting
      if (!tabFor(id)) Go.Disconnect(id);
      return;
    }
    t.root = root;
    S.connected.add(id);
    await navigateTab(t, S.history[id] || t.root, true);
    if (password && remember) loadStore();
    const now = S.store.sites.find((s) => s.id === id) || site;
    if (!now.localPath && !now.backupAsked && !backupShown.has(id)) backupDialog(now);
  } catch (e) {
    t.loading = false;
    if (!S.tabs.includes(t)) return; // closed while connecting
    const raw = rawErr(e);
    const ci = raw.indexOf('CERT_UNTRUSTED:');
    let info = null;
    if (ci >= 0) { try { info = JSON.parse(raw.slice(ci + 15)); } catch (_) { /* ignore */ } }
    const hi = raw.indexOf('HOSTKEY_UNTRUSTED:');
    let hk = null;
    if (hi >= 0) { try { hk = JSON.parse(raw.slice(hi + 18)); } catch (_) { /* ignore */ } }
    t.error = info ? 'Certificato non verificato' : hk ? 'Chiave del server da verificare' : needsPassword(e) ? 'Password richiesta' : errMsg(e);
    if (S.cur === t) renderFiles();
    if (info) certDialog(site, info);
    else if (hk) hostKeyDialog(site, hk);
    else if (needsPassword(e)) passwordDialog(site, raw.includes(':') ? errMsg(e) : '');
  }
  renderTabs(); renderTree(); renderTop();
}

// backupDialog is shown the first time a site connects: it suggests a local
// folder where files opened for editing are kept as a backup. Optional.
// backupShown remembers it for this session too: a loadStore that read the
// sites before SetBackupFolder saved would bring back backupAsked false.
const backupShown = new Set();
async function backupDialog(site) {
  backupShown.add(site.id);
  const mark = () => S.store.sites.forEach((x) => { if (x.id === site.id) x.backupAsked = true; });
  mark();
  try { await Go.SetBackupFolder(site.id, ''); } catch (e) { toast(errMsg(e), true); }
  mark();
  const def = await Go.DefaultBackupDir(site.id);
  dialog('Copia locale dei file modificati', `
    <p>Vuoi tenere in locale una copia dei file che modifichi su <b>${esc(site.name)}</b>? Ogni file aperto in modifica verrà salvato in questa cartella, con lo stesso percorso che ha sul server, e resterà anche dopo la chiusura.</p>
    <div class="row2"><input class="plain" id="bk_dir" value="${esc(def)}" spellcheck="false" style="flex:1"><button class="btn" id="bk_pick">Scegli…</button></div>
    <div class="hint">Puoi cambiarla in qualsiasi momento da Modifica sito → Cartella locale.</div>`, [
    { label: 'Non ora' },
    { label: 'Usa questa cartella', cls: 'primary', fn: async (o) => {
      const d = $('#bk_dir', o).value.trim();
      if (!d) return true;
      await Go.SetBackupFolder(site.id, d);
      await loadStore();
      toast('Cartella locale impostata');
    } },
  ], (o) => { $('#bk_pick', o).onclick = async () => { const d = await Go.PickDirFrom($('#bk_dir', o).value.trim()); if (d) $('#bk_dir', o).value = d; }; });
}

function closeTab(t) {
  const i = S.tabs.indexOf(t);
  if (i < 0) return;
  S.tabs.splice(i, 1);
  const id = t.site?.id;
  if (id && !tabFor(id)) { Go.Disconnect(id); S.connected.delete(id); }
  if (S.cur === t) activate(S.tabs[Math.min(i, S.tabs.length - 1)] || blankTab());
  else { renderTabs(); renderTree(); }
}

async function disconnect(id) {
  S.tabs.filter((t) => t.site?.id === id).forEach(closeTab);
  await Go.Disconnect(id);
  S.connected.delete(id);
  renderTabs(); renderTree(); renderTop();
}

async function navigateTab(t, path, fallback = false) {
  if (!t.site) return;
  const id = t.site.id;
  // only the last listing asked for counts: an older one (a refresh after a
  // transfer) answering late must not take the tab back to its folder
  const seq = (t.navSeq = (t.navSeq || 0) + 1);
  t.navTo = path;
  t.loading = true;
  if (S.cur === t) renderFiles();
  try {
    const list = await Go.List(id, path);
    if (seq !== t.navSeq) return;
    if (path === t.cwd) keepSelection(t, list);
    else { t.sel = new Set(); t.anchor = null; t.cursor = null; }
    t.cwd = path; t.entries = list; t.error = '';
    S.history[id] = path; localStorage.setItem('lastPaths', JSON.stringify(S.history));
  } catch (e) {
    if (seq !== t.navSeq) return;
    if (fallback && path !== t.root) return navigateTab(t, t.root);
    toast(errMsg(e), true);
  }
  t.navTo = null;
  t.loading = false;
  if (S.cur === t) { renderToolbar(); renderFiles(); }
  if (t.refreshAfter) { // asked for while this listing ran
    t.refreshAfter = false;
    if (S.cur === t) refreshTab(t); else t.stale = true;
  }
}

// keepSelection carries the selection over a new listing of the same folder,
// by name: a refresh must not leave Scarica or Elimina with nothing to act on.
function keepSelection(t, list) {
  const nameOf = new Map(t.entries.map((e) => [e.path, e.name]));
  const pathOf = new Map(list.map((e) => [e.name, e.path]));
  const names = new Set([...t.sel].map((p) => nameOf.get(p)));
  t.sel = new Set(list.filter((e) => names.has(e.name)).map((e) => e.path));
  t.anchor = pathOf.get(nameOf.get(t.anchor)) ?? null;
  t.cursor = pathOf.get(nameOf.get(t.cursor)) ?? null;
}

// refreshTab lists the tab's folder again. While the tab is going to another
// folder its cwd is still the old one: listing that would cancel the
// navigation and take the tab back, so the refresh waits for it instead.
function refreshTab(t) {
  if (t.navTo != null && t.navTo !== t.cwd) { t.refreshAfter = true; return; }
  return navigateTab(t, t.cwd);
}

// refreshFolder lists dir again in the site's tabs that show it.
function refreshFolder(siteId, dir) {
  for (const t of S.tabs) {
    if (t.site?.id !== siteId || t.cwd !== dir) continue;
    if (t === S.cur) refreshTab(t); else t.stale = true;
  }
}

const navigate = (path, fallback) => navigateTab(S.cur, path, fallback);
const refresh = () => refreshTab(S.cur);

function renderTabs() {
  const bar = $('#tabbar');
  if (!S.tabs.length) { bar.innerHTML = '<div class="app-title">FTPort</div>'; return; }
  bar.innerHTML = S.tabs.map((t) => {
    const s = t.site;
    const live = S.connected.has(s.id) && !t.error;
    return `<div class="ttab ${t === S.cur ? 'on' : ''}" data-k="${t.key}" title="${esc(s.path)} — ${esc((s.user ? s.user + '@' : '') + s.host)}">
      <span class="tdot ${live ? 'live' : ''}"></span><span class="tname">${esc(s.name)}</span>
      <span class="tclose" data-close="1" title="Chiudi (⌘W)">${icon('close', 'sm')}</span></div>`;
  }).join('');
}

$('#tabbar').addEventListener('mousedown', (e) => {
  const el = e.target.closest('.ttab');
  if (!el) return;
  const t = S.tabs.find((x) => x.key === el.dataset.k);
  if (!t) return;
  if (e.target.closest('[data-close]') || e.button === 1) { e.preventDefault(); closeTab(t); return; }
  if (t !== S.cur) activate(t);
});

// ---------------------------------------------------------------- top + toolbar
function renderTop() {
  const s = S.site;
  $('#sub').textContent = s ? `${(s.user ? s.user + '@' : '') + s.host}${s.port ? ':' + s.port : ''} · ${protoLabel(s.protocol)}` : '';
  let st = '';
  if (s) {
    if (s.readOnly) st += '<span class="badge ro">sola lettura</span> ';
    else if (s.noDelete) st += '<span class="badge ro">no eliminazioni</span> ';
    st += S.connected.has(s.id) ? '<span class="badge ok"><i class="live"></i>connesso</span>' : '<span class="badge">non connesso</span>';
  }
  $('#status').innerHTML = st;
}

function renderToolbar() {
  const s = S.site;
  const tb = $('#toolbar');
  if (!s) { tb.innerHTML = '<div class="crumbs"><span class="muted">Fai doppio clic su un sito nella barra laterale</span></div>'; return; }
  const one = S.sel.size === 1 ? S.entries.find((e) => S.sel.has(e.path)) : null;
  let crumbs;
  if (S.editingPath) {
    crumbs = `<input id="pathInput" value="${esc(S.cwd)}" spellcheck="false">`;
  } else {
    const parts = S.cwd.split('/').filter(Boolean);
    let acc = '';
    crumbs = `<span class="c" data-path="/">/</span>` + parts.map((p) => { acc += '/' + p; return `<span class="sep">›</span><span class="c" data-path="${esc(acc)}">${esc(p)}</span>`; }).join('');
  }
  tb.innerHTML = `
    <button class="btn icon" data-a="up" title="Cartella superiore (⌘↑)" ${S.cwd === '/' ? 'disabled' : ''}>${icon('up')}</button>
    <button class="btn icon" data-a="home" title="Cartella iniziale">${icon('home')}</button>
    <button class="btn icon" data-a="refresh" title="Aggiorna (⌘R)">${icon('refresh')}</button>
    <div class="crumbs" id="crumbs" title="Doppio clic per scrivere il percorso">${crumbs}</div>
    <button class="btn" data-a="upload" title="Carica file">${icon('upload')}<span>Carica</span></button>
    <button class="btn" data-a="download" title="Scarica nella cartella predefinita" ${S.sel.size ? '' : 'disabled'}>${icon('download')}<span>Scarica</span></button>
    <button class="btn" data-a="edit" title="Modifica con l'editor (si ricarica al salvataggio)" ${one && !one.isDir ? '' : 'disabled'}>${icon('edit')}<span>Modifica</span></button>
    <button class="btn" data-a="sync" title="Sincronizza una cartella locale con il server">${icon('sync')}<span>Sincronizza</span></button>
    <button class="btn icon" data-a="history" title="Cronologia delle versioni (del file selezionato o della cartella)">${icon('history')}</button>
    <span class="sep-v"></span>
    <button class="btn icon" data-a="mkdir" title="Nuova cartella">${icon('folderPlus')}</button>
    <button class="btn icon danger" data-a="delete" title="Elimina (⌫)" ${S.sel.size ? '' : 'disabled'}>${icon('trash')}</button>`;
  const pi = $('#pathInput');
  if (pi) {
    pi.focus(); pi.select();
    pi.onkeydown = (e) => {
      if (e.key === 'Enter') { S.editingPath = false; navigate(pi.value.trim() || '/'); }
      if (e.key === 'Escape') { S.editingPath = false; renderToolbar(); }
    };
    pi.onblur = () => { S.editingPath = false; renderToolbar(); };
  }
}

$('#toolbar').addEventListener('click', (e) => {
  const c = e.target.closest('[data-path]');
  if (c) return navigate(c.dataset.path);
  const a = e.target.closest('[data-a]')?.dataset.a;
  if (a) action(a);
});
$('#toolbar').addEventListener('dblclick', (e) => {
  if (e.target.closest('#crumbs') && !e.target.closest('[data-path]')) { S.editingPath = true; renderToolbar(); }
});

function selected() { return S.entries.filter((e) => S.sel.has(e.path)); }

async function action(a, arg) {
  const s = S.site;
  if (!s) return;
  const sel = selected();
  // the folder is taken now: a dialog or a picker may stay open while the
  // user switches tab, and its action is still for this site and folder
  const dir = S.cwd;
  try {
    switch (a) {
      case 'up': return navigate(parentOf(S.cwd));
      case 'home': return navigate(S.root);
      case 'refresh': return refresh();
      case 'open': {
        const e = arg || sel[0];
        if (!e) return;
        return e.isDir ? navigate(e.path) : action('edit', e);
      }
      case 'upload': { const p = await Go.PickUpload(false); if (p.length) await queueUpload(s, p, dir); return; }
      case 'uploadFolder': { const p = await Go.PickUpload(true); if (p.length) await queueUpload(s, p, dir); return; }
      case 'download': if (sel.length) await queueDownload(s, sel.map((e) => e.path), ''); return;
      case 'downloadTo': {
        if (!sel.length) return;
        const dir = await Go.PickDir();
        if (dir) await queueDownload(s, sel.map((e) => e.path), dir);
        return;
      }
      case 'sync': return syncDialog(s);
      case 'history': {
        const e = arg || (sel.length === 1 ? sel[0] : null);
        if (e && !e.isDir) return historyDialog(s, e.path);
        return siteHistoryDialog(s, e?.isDir ? e.path : S.cwd);
      }
      case 'edit': {
        const e = arg || sel[0];
        if (!e || e.isDir) return;
        return await openEdit(s.id, e.path);
      }
      case 'mkdir':
        return promptDialog('Nuova cartella', 'Nome', '', async (v) => { await Go.Mkdir(s.id, joinPath(dir, v)); refreshFolder(s.id, dir); });
      case 'newfile':
        return promptDialog('Nuovo file', 'Nome', '', async (v) => { await Go.NewFile(s.id, joinPath(dir, v)); refreshFolder(s.id, dir); });
      case 'rename': {
        const e = sel[0];
        if (!e) return;
        return promptDialog('Rinomina', 'Nuovo nome', e.name, async (v) => { await Go.Rename(s.id, e.path, joinPath(parentOf(e.path), v)); refreshFolder(s.id, dir); });
      }
      case 'chmod': {
        const e = sel[0];
        if (!e) return;
        return promptDialog('Permessi', 'Ottale (es. 644, 755)', '', async (v) => { await Go.Chmod(s.id, e.path, v); refreshFolder(s.id, dir); });
      }
      case 'copyPath': {
        await navigator.clipboard.writeText(sel.map((e) => e.path).join('\n'));
        return toast('Percorso copiato');
      }
      case 'delete': {
        if (!sel.length) return;
        const what = sel.length === 1 ? `“${sel[0].name}”` : `${sel.length} elementi`;
        const dirs = sel.some((e) => e.isDir);
        return confirmDialog(`Eliminare ${what}?`, dirs ? 'Le cartelle verranno eliminate con tutto il loro contenuto. Non si può annullare.' : 'Non si può annullare.', 'Elimina', async () => {
          await Go.Delete(s.id, sel.map((e) => e.path));
          refreshFolder(s.id, dir);
        });
      }
    }
  } catch (e) { toast(errMsg(e), true); }
}

// ---------------------------------------------------------------- remote editing
// openEdit opens a remote file in the editor. When the local copy already
// exists with changes of its own (e.g. the site's local folder is the project
// folder) the server refuses to overwrite it and we ask which version to use.
async function openEdit(siteId, remote, mode = '') {
  try {
    await Go.Edit(siteId, remote, mode);
  } catch (e) {
    const raw = rawErr(e);
    const i = raw.indexOf('LOCAL_DIFFERS:');
    if (i < 0) throw e;
    let d;
    try { d = JSON.parse(raw.slice(i + 14)); } catch (_) { throw e; }
    return localDiffersDialog(siteId, remote, d);
  }
  toast(`Aperto ${baseName(remote)}: ogni salvataggio viene caricato sul server`);
  switchPanel('edits');
}

function localDiffersDialog(siteId, remote, d) {
  const when = (x) => (x && !x.startsWith('0001') ? fmtDate(x) : '—');
  dialog(`“${baseName(remote)}” è diverso in locale`, `
    <p>La copia locale non coincide con quella sul server. Scegli quale aprire: l'altra non viene toccata.</p>
    <div class="form" style="grid-template-columns:110px 1fr">
      <label>In locale</label><div>${fmtSize(d.localSize)} · modificato ${when(d.localMod)}</div>
      <label>Sul server</label><div>${fmtSize(d.remoteSize)} · modificato ${when(d.remoteMod)}</div>
      <label>File locale</label><div class="hint" style="word-break:break-all;-webkit-user-select:text;user-select:text">${esc(d.local)}</div>
    </div>
    <p class="hint" style="margin-top:12px">La copia locale viene caricata sul server solo quando la salvi. Usare quella del server sostituisce il file locale.</p>`, [
    { label: 'Annulla' },
    { label: 'Usa quella del server', cls: 'danger', fn: () => openEdit(siteId, remote, 'server') },
    { label: 'Apri la copia locale', cls: 'primary', fn: () => openEdit(siteId, remote, 'local') },
  ]);
}

// ---------------------------------------------------------------- transfers
// Ask what to do when some items already exist at the destination.
function askPolicy(names, where) {
  return new Promise((resolve) => {
    const list = names.slice(0, 8).map((n) => `<li>${esc(n)}</li>`).join('') + (names.length > 8 ? `<li class="muted">e altri ${names.length - 8}…</li>` : '');
    const o = dialog(names.length === 1 ? `“${names[0]}” esiste già` : `${names.length} elementi esistono già`, `
      <p>Esistono già ${esc(where)}:</p><ul class="names">${list}</ul>
      <p class="hint">Per le cartelle la scelta vale per ogni file al loro interno.</p>`, [
      { label: 'Annulla', fn: () => resolve(null) },
      { label: 'Salta esistenti', fn: () => resolve('skip') },
      { label: 'Solo se diversi', fn: () => resolve('changed') },
      { label: 'Sostituisci', cls: 'primary', fn: () => resolve('overwrite') },
    ]);
    new MutationObserver((_, obs) => { if (!o.isConnected) { obs.disconnect(); resolve(null); } }).observe(document.body, { childList: true });
  });
}

async function queueUpload(site, paths, target) {
  let policy = 'overwrite';
  const conflicts = await Go.UploadConflicts(site.id, paths, target);
  if (conflicts.length) {
    policy = await askPolicy(conflicts, `in ${target}`);
    if (!policy) return;
  }
  await Go.Upload(site.id, paths, target, policy);
  switchPanel('queue');
  toast(`${paths.length === 1 ? baseName(paths[0]) : paths.length + ' elementi'} in coda verso ${target}`);
}

async function queueDownload(site, remotes, dir) {
  let policy = 'overwrite';
  const conflicts = await Go.DownloadConflicts(remotes, dir);
  if (conflicts.length) {
    policy = await askPolicy(conflicts, dir ? `in ${dir}` : 'nella cartella dei download');
    if (!policy) return;
  }
  await Go.Download(site.id, remotes, dir, policy);
  switchPanel('queue');
}

// ---------------------------------------------------------------- sync
// localFor maps a remote folder to the site's local folder, which mirrors the
// site's remote path (or / without one), as the copies of edited files do.
// Empty when the folder is outside that tree or there is no local folder.
function localFor(site, remote) {
  if (!site.localPath) return '';
  const base = ('/' + (site.remotePath || '').replace(/^\/+/, '')).replace(/\/+$/, '') || '/';
  const r = remote.replace(/\/+$/, '') || '/';
  const local = site.localPath.replace(/\/+$/, '');
  if (r === base) return local;
  const pre = base === '/' ? '/' : base + '/';
  return r.startsWith(pre) ? local + '/' + r.slice(pre.length) : '';
}

async function syncDialog(site) {
  const ex = (await Go.DefaultExcludes()).join(', ');
  let planned = null;
  const o = dialog(`Sincronizza ${site.name}`, `
    <div class="form">
      <label>Cartella locale</label><div class="row2"><input type="text" id="y_local" value="${esc(localFor(site, S.cwd))}" placeholder="/Users/…/progetto" spellcheck="false" style="flex:1"><button class="btn" id="y_pick">Scegli…</button></div>
      <label>Cartella remota</label><input type="text" id="y_remote" value="${esc(S.cwd)}" spellcheck="false">
      <label>Direzione</label><div class="seg">
        <label><input type="radio" name="y_dir" value="up" checked> ${icon('upload')} Locale → server</label>
        <label><input type="radio" name="y_dir" value="down"> ${icon('download')} Server → locale</label></div>
      <span></span><label class="chk"><input type="checkbox" id="y_del"> Elimina i file che non esistono nell'origine</label>
      <label>Escludi</label><input type="text" id="y_ex" value="${esc(ex)}" spellcheck="false">
      <span></span><div class="hint">Vengono copiati solo i file nuovi o diversi (dimensione o data). Nomi separati da virgola, sono ammessi * e ?.</div>
    </div>
    <div id="y_res"></div>`, [
    { label: 'Annulla' },
    { label: 'Anteprima', fn: async (o) => { await preview(o); return true; } },
    { label: 'Sincronizza', cls: 'primary', fn: async (o) => {
      const r = req(o);
      if (!planned || JSON.stringify(planned) !== JSON.stringify(r)) { await preview(o); return true; }
      await Go.SyncStart(r);
      switchPanel('queue');
      toast('Sincronizzazione in coda');
    } },
  ]);
  const req = (o) => ({
    siteId: site.id, local: $('#y_local', o).value.trim(), remote: $('#y_remote', o).value.trim(),
    direction: o.querySelector('input[name=y_dir]:checked').value, delete: $('#y_del', o).checked,
    exclude: $('#y_ex', o).value.split(',').map((x) => x.trim()).filter(Boolean),
  });
  const syncDel = () => {
    const up = o.querySelector('input[name=y_dir]:checked').value === 'up';
    const blocked = up && (site.noDelete || site.readOnly);
    $('#y_del', o).disabled = blocked;
    if (blocked) $('#y_del', o).checked = false;
    planned = null; $('#y_res', o).innerHTML = '';
  };
  o.querySelectorAll('input').forEach((i) => i.addEventListener('input', () => { planned = null; $('#y_res', o).innerHTML = ''; }));
  o.querySelectorAll('input[name=y_dir]').forEach((i) => i.addEventListener('change', syncDel));
  syncDel();
  $('#y_pick', o).onclick = async () => { const d = await Go.PickDir(); if (d) { $('#y_local', o).value = d; planned = null; } };

  async function preview(o) {
    const r = req(o);
    planned = null;
    $('#y_res', o).innerHTML = '<div class="nothing">Confronto in corso…</div>';
    let p;
    try {
      p = await Go.SyncPlan(r);
    } catch (e) {
      $('#y_res', o).innerHTML = ''; // the error is shown by the dialog
      throw e;
    }
    planned = r;
    const verb = { upload: ['upload', 'carica'], download: ['download', 'scarica'], 'delete-remote': ['trash', 'elimina dal server'], 'delete-local': ['trash', 'elimina in locale'], 'mkdir-remote': ['folderPlus', 'crea cartella'], 'mkdir-local': ['folderPlus', 'crea cartella'] };
    // every deletion is listed, first: the sync deletes only what was shown
    const dels = p.items.filter((i) => i.action.startsWith('delete'));
    const copies = p.items.filter((i) => i.action === 'upload' || i.action === 'download');
    // folders renamed on the server changing only the case take the new name
    const renames = p.items.filter((i) => i.action === 'mkdir-local' && i.reason);
    const row = (i) => `
      <div class="pl ${i.action.startsWith('delete') ? 'del' : ''}">${icon(verb[i.action][0], 'sm')}<span class="pr">${esc(i.rel)}</span><span class="muted">${esc(i.reason || '')}${i.size ? ' · ' + fmtSize(i.size) : ''}</span></div>`;
    const rows = dels.map(row).join('') + renames.map(row).join('') + copies.slice(0, 300).map(row).join('')
      + (copies.length > 300 ? `<div class="pl muted">… e altri ${copies.length - 300} file da ${r.direction === 'up' ? 'caricare' : 'scaricare'}</div>` : '');
    $('#y_res', o).innerHTML = p.transfers + p.deletes + renames.length === 0
      ? '<div class="plan-sum ok">Già sincronizzato: nessuna differenza.</div>'
      : `<div class="plan-sum">${p.transfers} file da ${r.direction === 'up' ? 'caricare' : 'scaricare'} (${fmtSize(p.bytes)})${renames.length ? ` · ${renames.length} ${renames.length === 1 ? 'cartella da rinominare' : 'cartelle da rinominare'}` : ''}${p.deletes ? ` · <b class="danger-t">${p.deletes} da eliminare</b>` : ''}</div><div class="plan">${rows}</div>`;
  }
}

// ---------------------------------------------------------------- file list
function sorted() {
  const { key, dir } = S.sort;
  return [...S.entries]
    .filter((e) => S.settings.showHidden !== false || !e.name.startsWith('.'))
    .sort((a, b) => {
      if (a.isDir !== b.isDir) return a.isDir ? -1 : 1;
      let r = 0;
      if (key === 'size') r = a.size - b.size;
      else if (key === 'modTime') r = new Date(a.modTime) - new Date(b.modTime);
      else r = a.name.localeCompare(b.name, 'it', { numeric: true, sensitivity: 'base' });
      return r * dir;
    });
}

function renderFiles(error) {
  error = error ?? S.cur.error;
  const el = $('#files');
  if (!S.site) {
    el.innerHTML = `<div class="empty"><h2>FTPort</h2>Fai doppio clic su un sito per collegarti, oppure aggiungine uno.
      <div class="btns"><button class="btn primary" data-e="new">Nuovo sito</button><button class="btn" data-e="fz">Importa da FileZilla</button><button class="btn" data-e="tr">Importa da Transmit</button></div></div>`;
    return;
  }
  if (error) {
    el.innerHTML = `<div class="empty"><h2>Connessione non riuscita</h2>${esc(error)}<div class="btns"><button class="btn primary" data-e="retry">Riprova</button><button class="btn" data-e="editsite">Modifica sito</button></div></div>`;
    return;
  }
  const arrow = (k) => (S.sort.key === k ? icon(S.sort.dir > 0 ? 'chevronUp' : 'chevronDown', 'sort') : '');
  const rows = sorted().map((e) => `
    <tr class="row ${S.sel.has(e.path) ? 'sel' : ''}" data-p="${esc(e.path)}">
      <td><div class="name"><span class="fi ${e.isDir ? 'folder-ic' : ''}">${icon(fileIconName(e))}</span><span class="fname">${esc(e.name)}</span>${e.isLink ? `<span class="muted" title="Collegamento">${icon('link', 'sm')}</span>` : ''}</div></td>
      <td class="num muted">${e.isDir ? '—' : fmtSize(e.size)}</td>
      <td class="muted">${fmtDate(e.modTime)}</td>
      <td class="muted" style="font-family:var(--mono);font-size:11.5px">${esc(e.mode || '')}</td>
    </tr>`).join('');
  el.innerHTML = `<table class="list"><colgroup><col><col style="width:90px"><col style="width:140px"><col style="width:100px"></colgroup>
    <thead><tr><th class="sortable" data-k="name">Nome${arrow('name')}</th><th class="sortable num" data-k="size">Dimensione${arrow('size')}</th><th class="sortable" data-k="modTime">Modificato${arrow('modTime')}</th><th>Permessi</th></tr></thead>
    <tbody>${S.cwd !== '/' ? `<tr class="row up" data-up="1" title="Cartella superiore"><td><div class="name"><span class="fi">${icon('parent')}</span><span class="fname">..</span></div></td><td class="num muted">—</td><td></td><td></td></tr>` : ''}${rows}</tbody></table>
    ${!S.entries.length && !S.loading ? '<div class="empty">Cartella vuota · trascina qui i file dal Finder per caricarli</div>' : ''}
    ${S.loading ? '<div class="loading">Caricamento…</div>' : ''}`;
}

$('#files').addEventListener('click', (e) => {
  const b = e.target.closest('[data-e]')?.dataset.e;
  if (b === 'new') return editSiteDialog({});
  if (b === 'fz') return doImport('filezilla');
  if (b === 'tr') return doImport('transmit');
  if (b === 'retry') return openSite(S.site.id, '', false, true);
  if (b === 'editsite') return editSiteDialog(S.site);
  const th = e.target.closest('th[data-k]');
  if (th) {
    const k = th.dataset.k;
    S.sort = { key: k, dir: S.sort.key === k ? -S.sort.dir : 1 };
    return renderFiles();
  }
  const tr = e.target.closest('tr.row');
  if (!tr || tr.dataset.up) {
    S.sel.clear(); paintSelection(); renderToolbar();
    if (tr && e.detail >= 2) action('up');
    return;
  }
  if (e.detail >= 2 && !e.metaKey && !e.shiftKey) {
    const en = S.entries.find((x) => x.path === tr.dataset.p);
    if (en) return action('open', en);
  }
  selectRow(tr.dataset.p, e);
});

// selectRow selects like the Finder. With Shift the range goes from the anchor,
// which stays put, to p; the cursor always moves to p, and the arrow keys
// start from it.
function selectRow(p, e) {
  const list = sorted().map((x) => x.path);
  if (e.shiftKey && S.anchor && list.includes(S.anchor)) {
    const [a, b] = [list.indexOf(S.anchor), list.indexOf(p)].sort((x, y) => x - y);
    if (!e.metaKey) S.sel.clear();
    list.slice(a, b + 1).forEach((x) => S.sel.add(x));
  } else if (e.metaKey) {
    S.sel.has(p) ? S.sel.delete(p) : S.sel.add(p);
    S.anchor = p;
  } else {
    S.sel = new Set([p]);
    S.anchor = p;
  }
  S.cursor = p;
  paintSelection(); renderToolbar();
}

// update highlight in place: re-rendering the table would break double-click
function paintSelection() {
  document.querySelectorAll('#files tr.row').forEach((tr) => tr.classList.toggle('sel', S.sel.has(tr.dataset.p)));
}


$('#files').addEventListener('contextmenu', (e) => {
  e.preventDefault();
  if (!S.site || !S.connected.has(S.site.id)) return;
  let tr = e.target.closest('tr.row');
  if (tr?.dataset.up) { tr = null; S.sel.clear(); paintSelection(); renderToolbar(); }
  if (tr && !S.sel.has(tr.dataset.p)) { S.sel = new Set([tr.dataset.p]); S.anchor = S.cursor = tr.dataset.p; paintSelection(); renderToolbar(); }
  const sel = selected();
  const one = sel.length === 1 ? sel[0] : null;
  const ro = S.site.readOnly;
  const items = sel.length ? [
    one?.isDir ? ['Apri', () => action('open', one), '', '↵'] : null,
    one && !one.isDir ? ['Modifica nell\'editor', () => action('edit', one), '', '↵'] : null,
    ['Scarica', () => action('download')],
    ['Scarica in…', () => action('downloadTo')],
    '-',
    ['Cronologia…', () => action('history', one), one ? '' : 'dis'],
    '-',
    ['Rinomina…', () => action('rename'), one && !ro ? '' : 'dis'],
    ['Permessi…', () => action('chmod'), one && !ro ? '' : 'dis'],
    ['Copia percorso', () => action('copyPath')],
    '-',
    ['Elimina…', () => action('delete'), ro || S.site.noDelete ? 'dis' : 'danger', '⌫'],
  ] : [
    ['Carica file…', () => action('upload'), ro ? 'dis' : ''],
    ['Carica cartella…', () => action('uploadFolder'), ro ? 'dis' : ''],
    '-',
    ['Nuova cartella…', () => action('mkdir'), ro ? 'dis' : ''],
    ['Nuovo file…', () => action('newfile'), ro ? 'dis' : ''],
    '-',
    ['Cronologia della cartella…', () => siteHistoryDialog(S.site, S.cwd)],
    ['Aggiorna', refresh, '', '⌘R'],
  ];
  menu(e, items);
});

// keyboard
addEventListener('keydown', (e) => {
  if (!document.querySelector('.overlay') && e.metaKey && !e.shiftKey && !e.altKey) {
    if (e.key === 'w' && S.tabs.length) { e.preventDefault(); return closeTab(S.cur); }
    if (/^[1-9]$/.test(e.key) && S.tabs[+e.key - 1]) { e.preventDefault(); return activate(S.tabs[+e.key - 1]); }
  }
  if (e.ctrlKey && e.key === 'Tab' && S.tabs.length > 1 && !document.querySelector('.overlay')) {
    e.preventDefault();
    const i = S.tabs.indexOf(S.cur);
    return activate(S.tabs[(i + (e.shiftKey ? -1 : 1) + S.tabs.length) % S.tabs.length]);
  }
  if (document.querySelector('.overlay') || ['INPUT', 'TEXTAREA', 'SELECT'].includes(document.activeElement?.tagName)) return;
  if (!S.site) return;
  const list = sorted();
  if (e.key === 'Enter' && S.sel.size === 1) { e.preventDefault(); action('open'); }
  else if ((e.key === 'Backspace' && e.metaKey) || e.key === 'Delete') { e.preventDefault(); action('delete'); }
  else if (e.key === 'ArrowUp' && e.metaKey) { e.preventDefault(); action('up'); }
  else if (e.key === 'ArrowDown' && e.metaKey) { e.preventDefault(); action('open'); }
  else if (e.key === 'r' && e.metaKey) { e.preventDefault(); refresh(); }
  else if (e.key === 'a' && e.metaKey) { e.preventDefault(); S.sel = new Set(list.map((x) => x.path)); paintSelection(); renderToolbar(); }
  else if (e.key === 'l' && e.metaKey) { e.preventDefault(); S.editingPath = true; renderToolbar(); }
  else if (e.key === 'ArrowDown' || e.key === 'ArrowUp') {
    e.preventDefault();
    if (!list.length) return;
    let i = list.findIndex((x) => x.path === (S.cursor ?? S.anchor));
    i = e.key === 'ArrowDown' ? Math.min(list.length - 1, i + 1) : Math.max(0, i - 1);
    selectRow(list[i].path, { shiftKey: e.shiftKey });
    document.querySelector(`#files tr.row[data-p="${CSS.escape(list[i].path)}"]`)?.scrollIntoView({ block: 'nearest' });
  } else if (e.key === 'Backspace') { e.preventDefault(); action('up'); }
});

// drop from Finder. Wails reports every drop in the window, wherever it lands:
// only one on the file list, with no dialog open, is an upload. A key dragged
// onto "Chiave privata", a folder onto a dialog's path field or a file onto
// the sidebar must not end up on the server.
const canDropHere = (el) => !!(el?.closest('#files') && !document.querySelector('.overlay') && S.site && S.connected.has(S.site.id));
// dropRow is the row of the folder (or "..") a drop at el goes into; null for
// the folder shown
function dropRow(el) {
  const row = el?.closest('tr.row');
  if (!row) return null;
  if (row.dataset.up) return row;
  return S.entries.find((e) => e.path === row.dataset.p)?.isDir ? row : null;
}
const clearDropMarks = () => { $('#files').classList.remove('dropping'); document.querySelectorAll('#files tr.row.drop').forEach((x) => x.classList.remove('drop')); };

OnFileDrop((x, y, paths) => {
  clearDropMarks();
  const el = document.elementFromPoint(x, y);
  // in-page drags come here too, with an empty path: a site moved in the sidebar
  const files = (paths || []).filter((p) => p && p !== '/');
  if (!files.length) { siteDropped(el); return; }
  if (!canDropHere(el)) return;
  const row = dropRow(el);
  const target = !row ? S.cwd : row.dataset.up ? parentOf(S.cwd) : row.dataset.p;
  queueUpload(S.site, files, target).catch((e) => toast(errMsg(e), true));
}, false);
addEventListener('dragover', (e) => {
  if (!e.dataTransfer?.types?.includes('Files')) return;
  const ok = canDropHere(e.target);
  $('#files').classList.toggle('dropping', ok);
  const row = ok ? dropRow(e.target) : null;
  document.querySelectorAll('#files tr.row.drop').forEach((x) => { if (x !== row) x.classList.remove('drop'); });
  row?.classList.add('drop');
});
addEventListener('dragleave', (e) => { if (!e.relatedTarget) clearDropMarks(); });

// ---------------------------------------------------------------- bottom panel
function switchPanel(t) { S.tab = t; renderBottom(); }

const queueLabel = () => {
  const active = [...S.jobs.values()].filter((j) => j.status === 'queued' || j.status === 'running').length;
  return 'Coda' + (active ? ` (${active})` : '');
};
const editsLabel = () => 'File in modifica' + (S.edits.size ? ` (${S.edits.size})` : '');

// bottomCounts updates the counters of the panel tabs in place, for a change
// to the list that is not shown: rebuilding the panel would swallow clicks on
// it ("Smetti di sincronizzare", "Riapri", the tabs themselves).
function bottomCounts() {
  const q = $('#tabs [data-t="queue"]'), ed = $('#tabs [data-t="edits"]');
  if (!q || !ed) return renderBottom();
  if (q.textContent !== queueLabel()) q.textContent = queueLabel();
  if (ed.textContent !== editsLabel()) ed.textContent = editsLabel();
}

function renderBottom() {
  const jobs = [...S.jobs.values()];
  const edits = [...S.edits.values()];
  $('#tabs').innerHTML = `
    <span class="tab ${S.tab === 'queue' ? 'on' : ''}" data-t="queue">${queueLabel()}</span>
    <span class="tab ${S.tab === 'edits' ? 'on' : ''}" data-t="edits">${editsLabel()}</span>
    <span class="spacer"></span>
    ${S.tab === 'queue' && jobs.some((j) => !['queued', 'running'].includes(j.status)) ? '<button class="btn ghost" data-b="clear">Pulisci completati</button>' : ''}`;
  const p = $('#panel');
  if (S.tab === 'queue') {
    if (!jobs.length) { p.innerHTML = '<div class="nothing">Nessun trasferimento. Trascina file dal Finder sull\'elenco per caricarli.</div>'; return; }
    p.innerHTML = jobs.slice().reverse().map((j) => {
      const pct = j.total ? Math.round((j.bytes / j.total) * 100) : (j.status === 'done' ? 100 : 0);
      const st = { queued: 'In attesa', running: `${pct}% · ${fmtSize(j.bytes)} / ${fmtSize(j.total)}`, done: `Completato · ${fmtSize(j.total)}`, failed: 'Errore', cancelled: 'Annullato' }[j.status];
      const sync = j.direction.startsWith('sync');
      const src = sync ? `Sincronizza ${baseName(j.direction === 'sync-up' ? j.local : j.remote)}` : j.direction === 'upload' ? baseName(j.local) : baseName(j.remote);
      const dst = (j.direction === 'upload' || j.direction === 'sync-up') ? `${j.siteName}:${j.remote}` : j.local;
      const err = j.error ? errMsg(j.error) : '';
      return `<div class="job ${j.status}" data-j="${j.id}" title="${esc(err)}">
        <span class="jic">${icon(j.direction.startsWith('sync') ? 'sync' : j.direction === 'upload' ? 'upload' : 'download')}</span>
        <div class="what"><div>${esc(src)}${j.totalFiles > 1 ? ` <span class="muted">· ${j.files}/${j.totalFiles} file</span>` : ''}</div>
          <div class="small">${j.status === 'failed' ? esc(err) : '→ ' + esc(dst)}</div></div>
        <div class="bar"><i style="width:${pct}%"></i></div>
        <div class="st">${st}</div>
        <div class="acts">
          ${['queued', 'running'].includes(j.status) ? `<button class="btn ghost icon" data-b="cancel" title="Annulla">${icon('close')}</button>` : ''}
          ${['failed', 'cancelled'].includes(j.status) ? `<button class="btn ghost icon" data-b="retry" title="Riprova">${icon('refresh')}</button>` : ''}
          ${j.status === 'done' && j.direction === 'download' ? `<button class="btn ghost icon" data-b="reveal" title="Mostra nel Finder">${icon('search')}</button>` : ''}
        </div></div>`;
    }).join('');
  } else {
    if (!edits.length) { p.innerHTML = '<div class="nothing">Nessun file in modifica. Doppio clic su un file per aprirlo nell\'editor: ogni salvataggio viene caricato automaticamente.</div>'; return; }
    p.innerHTML = edits.map((s) => {
      const st = s.state === 'uploading' ? 'Caricamento…' : s.state === 'error' ? 'Errore: ' + esc(errMsg(s.error)) : s.uploads ? `Caricato ${s.uploads}× · ultimo ${new Date(s.lastUpload).toLocaleTimeString('it-IT')}` : 'In attesa di salvataggi';
      return `<div class="job ${s.state === 'error' ? 'failed' : ''}" data-ed="${s.id}">
        <span class="jic">${icon('edit')}</span>
        <div class="what"><div>${esc(baseName(s.remote))}</div><div class="small">${esc(s.siteName)}:${esc(s.remote)}</div></div>
        <div></div>
        <div class="st" style="grid-column: span 1">${st}</div>
        <div class="acts"><button class="btn ghost icon" data-b="edreveal" title="Mostra nel Finder">${icon('folderOpen')}</button><button class="btn ghost icon" data-b="reopen" title="Riapri">${icon('external')}</button><button class="btn ghost icon" data-b="stop" title="Smetti di sincronizzare">${icon('close')}</button></div>
      </div>`;
    }).join('');
  }
}

$('#tabs').addEventListener('click', async (e) => {
  const t = e.target.closest('[data-t]')?.dataset.t;
  if (t) return switchPanel(t);
  if (e.target.closest('[data-b="clear"]')) {
    await Go.ClearFinishedJobs();
    for (const [k, j] of S.jobs) if (!['queued', 'running'].includes(j.status)) S.jobs.delete(k);
    renderBottom();
  }
});
$('#panel').addEventListener('click', async (e) => {
  const b = e.target.closest('[data-b]')?.dataset.b;
  if (!b) return;
  const j = S.jobs.get(e.target.closest('[data-j]')?.dataset.j);
  const ed = S.edits.get(e.target.closest('[data-ed]')?.dataset.ed);
  if (b === 'cancel') Go.CancelJob(j.id);
  if (b === 'retry') Go.RetryJob(j.id);
  if (b === 'reveal') Go.RevealLocal(j.local + '/' + baseName(j.remote)).catch((err) => toast(errMsg(err), true));
  if (b === 'edreveal') Go.RevealLocal(ed.local).catch((err) => toast(errMsg(err), true));
  if (b === 'reopen') openEdit(ed.siteId, ed.remote).catch((err) => toast(errMsg(err), true));
  if (b === 'stop') {
    const kept = await Go.CloseEdit(ed.id);
    S.edits.delete(ed.id); renderBottom();
    if (kept) {
      dialog('Modifiche non caricate', `
        <p>Le ultime modifiche a <b>${esc(baseName(ed.remote))}</b> non sono sul server, quindi la copia locale non è stata cancellata:</p>
        <div class="hint" style="word-break:break-all;-webkit-user-select:text;user-select:text">${esc(kept)}</div>`, [
        { label: 'OK' },
        { label: 'Mostra nel Finder', cls: 'primary', fn: () => Go.RevealLocal(kept) },
      ]);
    }
  }
});

let lastRefresh = 0;
// a version that could not be recorded; said once in a while, not per file
let histErrAt = 0;
EventsOn('historyError', (m) => {
  if (Date.now() - histErrAt < 15000) return;
  histErrAt = Date.now();
  toast(`Storico non aggiornato: ${m}`, true);
});

let refreshTimer = 0;
// refreshCurrent lists the current folder again after a transfer, at most
// every 500 ms; the last request in a burst is delayed, not dropped
function refreshCurrent(t) {
  const wait = 500 - (Date.now() - lastRefresh);
  clearTimeout(refreshTimer);
  const go = () => { lastRefresh = Date.now(); if (S.tabs.includes(t)) refreshTab(t); };
  if (wait <= 0) go(); else refreshTimer = setTimeout(go, wait);
}

// progressRow updates a running job's row in place: rebuilding the panel at
// every tick would swallow clicks on its buttons (Annulla)
function progressRow(j) {
  const row = S.tab === 'queue' && $(`#panel .job[data-j="${j.id}"]`);
  if (!row) return false;
  const pct = j.total ? Math.round((j.bytes / j.total) * 100) : 0;
  row.querySelector('.bar i').style.width = pct + '%';
  row.querySelector('.st').textContent = `${pct}% · ${fmtSize(j.bytes)} / ${fmtSize(j.total)}`;
  const n = row.querySelector('.what .muted');
  if (n) n.textContent = `· ${j.files}/${j.totalFiles} file`;
  return true;
}

EventsOn('job', (j) => {
  const prev = S.jobs.get(j.id);
  S.jobs.set(j.id, j);
  const progress = prev?.status === 'running' && j.status === 'running' && (j.totalFiles > 1) === (prev.totalFiles > 1);
  if (S.tab !== 'queue') bottomCounts();
  else if (!progress || !progressRow(j)) renderBottom();
  if (j.status === 'done' && prev?.status !== 'done' && (j.direction === 'upload' || j.direction === 'sync-up')) {
    for (const t of S.tabs) {
      if (t.site?.id !== j.siteId) continue;
      if (t === S.cur) refreshCurrent(t); else t.stale = true;
    }
  }
  if (j.status === 'failed' && prev?.status !== 'failed') toast(`Trasferimento fallito: ${errMsg(j.error)}`, true);
});
EventsOn('edit', (s) => {
  const prev = S.edits.get(s.id);
  S.edits.set(s.id, s);
  if (S.tab === 'edits') renderBottom(); else bottomCounts();
  if (s.uploads > (prev?.uploads || 0)) toast(`${baseName(s.remote)} caricato sul server`);
  if (s.state === 'error' && prev?.state !== 'error') toast(`Errore caricando ${baseName(s.remote)}: ${errMsg(s.error)}`, true);
});

// ---------------------------------------------------------------- menus & dialogs
function menu(e, items) {
  document.querySelector('.menu')?.remove();
  const m = document.createElement('div');
  m.className = 'menu';
  const fns = [];
  m.innerHTML = items.filter(Boolean).map((it) => {
    if (it === '-') return '<hr>';
    fns.push(it[1]);
    return `<div class="i ${it[2] || ''}" data-i="${fns.length - 1}"><span>${esc(it[0])}</span>${it[3] ? `<kbd>${it[3]}</kbd>` : ''}</div>`;
  }).join('');
  document.body.appendChild(m);
  const r = m.getBoundingClientRect();
  m.style.left = Math.min(e.clientX, innerWidth - r.width - 6) + 'px';
  m.style.top = Math.min(e.clientY, innerHeight - r.height - 6) + 'px';
  m.onclick = (ev) => {
    const i = ev.target.closest('[data-i]')?.dataset.i;
    if (i == null) return;
    m.remove();
    // an item that fails (Duplica…) says so instead of doing nothing
    const fail = (err) => toast(errMsg(err), true);
    try { fns[i]()?.catch?.(fail); } catch (err) { fail(err); }
  };
  setTimeout(() => addEventListener('mousedown', function close(ev) { if (!m.contains(ev.target)) { m.remove(); removeEventListener('mousedown', close); } }));
}

function dialog(title, bodyHtml, buttons, onMount) {
  const o = document.createElement('div');
  o.className = 'overlay';
  o.innerHTML = `<div class="dialog"><h3>${esc(title)}</h3><div class="body">${bodyHtml}<div class="err" id="dlgErr"></div></div>
    <div class="foot">${buttons.map((b, i) => `<button class="btn ${b.cls || ''}" data-i="${i}">${esc(b.label)}</button>`).join('')}</div></div>`;
  document.body.appendChild(o);
  const close = () => o.remove();
  let busy = false; // a double click or a repeated Enter must not run an action twice
  const run = async (b) => {
    if (busy) return;
    if (!b.fn) return close();
    busy = true;
    o.querySelectorAll('.foot .btn').forEach((x) => (x.disabled = true));
    $('#dlgErr', o).textContent = ''; // an error of an earlier try is old news
    try {
      const keep = await b.fn(o);
      if (keep !== true) close();
    } catch (err) { $('#dlgErr', o).textContent = errMsg(err); }
    busy = false;
    o.querySelectorAll('.foot .btn').forEach((x) => (x.disabled = false));
  };
  o.querySelector('.foot').onclick = (e) => { const i = e.target.closest('[data-i]')?.dataset.i; if (i != null) run(buttons[i]); };
  o.addEventListener('keydown', (e) => {
    if (e.key === 'Escape') close();
    // a focused button (Annulla, reached with Tab) answers Enter itself
    if (e.key === 'Enter' && e.target.tagName !== 'TEXTAREA' && e.target.tagName !== 'BUTTON') { e.preventDefault(); run(buttons.find((b) => b.cls?.includes('primary')) || buttons[0]); }
  });
  o.addEventListener('mousedown', (e) => { if (e.target === o) close(); });
  onMount?.(o);
  (o.querySelector('input:not([type=checkbox]), select') || o.querySelector('.btn.primary'))?.focus();
  return o;
}

function promptDialog(title, label, value, fn) {
  dialog(title, `<p>${esc(label)}</p><input class="plain" id="pv" value="${esc(value)}" spellcheck="false">`, [
    { label: 'Annulla' },
    { label: 'OK', cls: 'primary', fn: async (o) => { const v = $('#pv', o).value.trim(); if (!v) return true; await fn(v); } },
  ], (o) => { const i = $('#pv', o); setTimeout(() => { i.focus(); const dot = i.value.lastIndexOf('.'); i.setSelectionRange(0, dot > 0 ? dot : i.value.length); }); });
}

function confirmDialog(title, text, okLabel, fn) {
  dialog(title, `<p>${esc(text)}</p>`, [{ label: 'Annulla' }, { label: okLabel, cls: 'primary', fn }]);
}

function passwordDialog(site, reason) {
  dialog(`Password per ${site.name}`, `
    <p>${reason ? esc(reason) : `Nessuna password salvata per ${esc(site.user || '')}@${esc(site.host)}.`}</p>
    <input class="plain" type="password" id="pw" placeholder="Password">
    ${site.auth === 'ask' ? '' : '<label style="display:flex;gap:6px;margin-top:10px;align-items:center"><input type="checkbox" id="rem" checked> Salva nel Portachiavi</label>'}`, [
    { label: 'Annulla' },
    { label: 'Connetti', cls: 'primary', fn: (o) => { openSite(site.id, $('#pw', o).value, !!$('#rem', o)?.checked, true); } },
  ]);
}

function certDialog(site, c) {
  const fp = c.fingerprint.match(/.{2}/g).join(':').toUpperCase();
  const d = (x) => (x && !x.startsWith('0001') ? new Date(x).toLocaleDateString('it-IT') : '—');
  dialog('Certificato non verificato', `
    <p>${esc(c.reason)}.</p>
    <div class="form" style="grid-template-columns:110px 1fr">
      <label>Server</label><div>${esc(c.host)}</div>
      <label>Intestato a</label><div>${esc(c.subject || '—')}</div>
      <label>Nomi validi</label><div class="hint" style="-webkit-user-select:text;user-select:text">${esc((c.names || []).slice(0, 6).join(', '))}${(c.names || []).length > 6 ? ' …' : ''}</div>
      <label>Emesso da</label><div>${esc(c.issuer || '—')}</div>
      <label>Validità</label><div>${d(c.notBefore)} – ${d(c.notAfter)}</div>
      <label>SHA-256</label><div class="hint" style="font-family:var(--mono);word-break:break-all;-webkit-user-select:text;user-select:text">${esc(fp)}</div>
    </div>
    <p style="margin-top:12px">Succede spesso sugli hosting condivisi (il certificato è del server, non del dominio). Se ti fidi, FTPort ricorderà questo certificato per il sito e ti avviserà se cambia.</p>`, [
    { label: 'Annulla' },
    { label: 'Accetta e connetti', cls: 'primary', fn: async () => { await Go.TrustCert(site.id, c.fingerprint); openSite(site.id, '', false, true); } },
  ]);
}

// hostKeyDialog asks before trusting an SFTP server's key, the first time or
// when it changed. Enter does not accept a changed key.
function hostKeyDialog(site, k) {
  dialog(k.changed ? 'La chiave del server è cambiata' : 'Chiave del server da verificare', `
    <p${k.changed ? ' class="danger-t"' : ''}>${esc(k.reason)}.</p>
    <div class="form" style="grid-template-columns:110px 1fr">
      <label>Server</label><div>${esc(k.host)}</div>
      <label>Tipo</label><div>${esc(k.keyType)}</div>
      <label>Impronta</label><div class="hint" style="font-family:var(--mono);word-break:break-all;-webkit-user-select:text;user-select:text">${esc(k.fingerprint)}</div>
    </div>
    <p style="margin-top:12px">Se puoi, confronta l'impronta con quella indicata dal tuo hosting. Se la accetti, FTPort la ricorda per questo sito e ti avvisa se cambia.</p>`, [
    { label: 'Annulla' },
    { label: k.changed ? 'Accetta comunque' : 'Accetta e connetti', cls: k.changed ? 'danger' : 'primary', fn: async () => { await Go.TrustHostKey(site.id, k.keyType + ' ' + k.fingerprint); openSite(site.id, '', false, true); } },
  ]);
}

function moveSiteDialog(site) {
  const opts = ['', ...S.store.folders].map((f) => `<option value="${esc(f)}" ${f === (site.folder || '') ? 'selected' : ''}>${f ? esc(f) : '— nessuna cartella —'}</option>`).join('');
  dialog(`Sposta “${site.name}”`, `<select class="plain" id="mf" style="width:100%">${opts}</select>`, [
    { label: 'Annulla' },
    { label: 'Sposta', cls: 'primary', fn: async (o) => { await Go.MoveSite(site.id, $('#mf', o).value); loadStore(); } },
  ]);
}

async function editSiteDialog(site) {
  let s = { protocol: 'sftp', auth: 'password', ...site };
  if (s.id) { try { s = await Go.GetSite(s.id); } catch (e) { /* new */ } }
  const isNew = !s.id;
  const folders = S.store.folders.map((f) => `<option value="${esc(f)}">`).join('');
  const o = dialog(isNew ? 'Nuovo sito' : `Modifica ${s.name}`, `
    <div class="form">
      <label>Nome</label><input type="text" id="f_name" value="${esc(s.name)}">
      <label>Cartella</label><input type="text" id="f_folder" value="${esc(s.folder)}" list="fl" placeholder="es. Clienti/Farmerbit"><datalist id="fl">${folders}</datalist>
      <h4>Connessione</h4>
      <label>Protocollo</label><select id="f_protocol">
        <option value="sftp">SFTP (SSH)</option><option value="ftp">FTP</option>
        <option value="ftps">FTPS esplicito (FTPES)</option><option value="ftps-implicit">FTPS implicito</option></select>
      <label>Host</label><div class="row2"><input type="text" id="f_host" value="${esc(s.host)}" spellcheck="false" style="flex:1"><input type="number" id="f_port" value="${s.port || ''}" placeholder="porta" style="width:80px"></div>
      <label>Autenticazione</label><select id="f_auth">
        <option value="password">Password</option><option value="key">Chiave SSH</option><option value="agent">Agente SSH</option>
        <option value="ask">Chiedi ogni volta</option><option value="anonymous">Anonimo</option></select>
      <label>Utente</label><input type="text" id="f_user" value="${esc(s.user)}" spellcheck="false">
      <label>Password</label><input type="password" id="f_pw" placeholder="${s.hasPassword ? '•••••••• (salvata, lascia vuoto per non cambiarla)' : 'salvata nel Portachiavi'}">
      <label class="keyrow">Chiave privata</label><div class="row2 keyrow"><input type="text" id="f_keyFile" value="${esc(s.keyFile)}" style="flex:1" placeholder="~/.ssh/id_ed25519"><button class="btn" id="pickKey">Scegli…</button></div>
      <h4>Percorsi</h4>
      <label>Cartella remota</label><input type="text" id="f_remotePath" value="${esc(s.remotePath)}" placeholder="es. /public_html" spellcheck="false">
      <label>Cartella locale</label><div class="row2"><input type="text" id="f_localPath" value="${esc(s.localPath)}" spellcheck="false" style="flex:1"><button class="btn" type="button" id="f_pickLocal">Scegli…</button></div>
      <span></span><div class="hint">Se impostata, i file che apri in modifica vengono salvati qui (con lo stesso percorso che hanno sotto la cartella remota) e restano anche dopo la chiusura.</div>
      <label class="chk"><input type="checkbox" id="f_history" ${s.noHistory ? '' : 'checked'}> Registra lo storico delle versioni</label>
      <h4>Sicurezza</h4>
      <span></span><div class="checks">
        <label><input type="checkbox" id="f_readOnly" ${s.readOnly ? 'checked' : ''}> Sola lettura</label>
        <label><input type="checkbox" id="f_noDelete" ${s.noDelete ? 'checked' : ''}> Vieta eliminazioni</label>
        <label class="ftprow"><input type="checkbox" id="f_insecureTLS" ${s.insecureTLS ? 'checked' : ''}> Accetta certificati non validi</label>
        <label class="ftprow"><input type="checkbox" id="f_disableEPSV" ${s.disableEPSV ? 'checked' : ''}> Disattiva EPSV</label>
      </div>
      <span></span><div class="hint">Sola lettura e Vieta eliminazioni valgono anche per la CLI usata da Claude.</div>
      <label>Note</label><textarea id="f_notes" rows="2">${esc(s.notes)}</textarea>
    </div>`, [
    ...(isNew ? [] : [{ label: 'Elimina', cls: 'danger left', fn: () => confirmDialog(`Eliminare “${s.name}”?`, 'Verrà rimossa anche la password dal Portachiavi.', 'Elimina', async () => { await Go.DeleteSite(s.id); const t = tabFor(s.id); if (t) closeTab(t); loadStore(); }) }]),
    { label: 'Annulla' },
    { label: 'Salva', cls: 'primary', fn: (o) => save(o, false) },
    { label: 'Salva e connetti', cls: 'primary', fn: (o) => save(o, true) },
  ]);
  $('#f_protocol', o).value = s.protocol;
  $('#f_auth', o).value = s.auth || 'password';
  const sync = () => {
    const sftp = $('#f_protocol', o).value === 'sftp';
    // SSH key and agent are for SFTP only: on FTP the key's passphrase would
    // be sent as the password
    o.querySelectorAll('#f_auth option[value="key"], #f_auth option[value="agent"]').forEach((x) => { x.disabled = !sftp; x.hidden = !sftp; });
    if (!sftp && ['key', 'agent'].includes($('#f_auth', o).value)) $('#f_auth', o).value = 'password';
    const auth = $('#f_auth', o).value;
    o.querySelectorAll('.keyrow').forEach((x) => (x.style.display = sftp && auth === 'key' ? '' : 'none'));
    o.querySelectorAll('.ftprow').forEach((x) => (x.style.display = sftp ? 'none' : ''));
    $('#f_pw', o).disabled = auth === 'anonymous' || auth === 'agent' || auth === 'ask';
  };
  $('#f_protocol', o).onchange = sync; $('#f_auth', o).onchange = sync; sync();
  $('#f_pickLocal', o).onclick = async () => {
    const cur = $('#f_localPath', o).value.trim();
    const d = await Go.PickDirFrom(cur || (s.id ? await Go.DefaultBackupDir(s.id) : ''));
    if (d) $('#f_localPath', o).value = d;
  };
  $('#pickKey', o).onclick = async () => { const f = await Go.PickKeyFile(); if (f) $('#f_keyFile', o).value = f; };
  setTimeout(() => $(isNew ? '#f_name' : '#f_host', o).focus());

  async function save(o, connect) {
    const v = (k) => $('#f_' + k, o).value.trim();
    const c = (k) => $('#f_' + k, o).checked;
    const out = {
      ...s, name: v('name'), folder: v('folder'), protocol: v('protocol'), host: v('host'), port: parseInt(v('port')) || 0,
      auth: v('auth'), user: v('user'), keyFile: v('keyFile'), remotePath: v('remotePath'), localPath: v('localPath'),
      notes: $('#f_notes', o).value, readOnly: c('readOnly'), noDelete: c('noDelete'), insecureTLS: c('insecureTLS'), disableEPSV: c('disableEPSV'),
      noHistory: !c('history'),
    };
    delete out.path; delete out.hasPassword;
    // the local folder may have been set while the dialog was open (the
    // first-connect prompt, a sync): unless it was changed here, the one
    // saved now stays. The other fields the dialog does not show are kept by
    // SaveSite.
    if (s.id && out.localPath === (s.localPath || '')) {
      try { out.localPath = (await Go.GetSite(s.id)).localPath || ''; } catch (_) { /* gone: SaveSite adds it back as is */ }
    }
    const saved = await Go.SaveSite(out, $('#f_pw', o).value);
    if (out.folder) { S.open.add(out.folder.split('/')[0]); localStorage.setItem('openFolders', JSON.stringify([...S.open])); }
    await loadStore();
    if (connect || tabFor(saved.id)) openSite(saved.id, '', false, true);
  }
}

// ---------------------------------------------------------------- history
const histOff = (site) => S.settings.history === false || site.noHistory;
const histEmpty = (site) => (histOff(site)
  ? 'Lo storico delle versioni è spento per questo sito (Modifica… o Impostazioni).'
  : 'Nessuna versione registrata. FTPort ne registra una quando scarichi, carichi, sincronizzi o salvi il file in modifica.');

function diffHtml(d, v) {
  const head = `<div class="hd-head"><span>${esc(v.summary)}</span>${d.binary ? '' : `<span class="add">+${d.added}</span><span class="del">−${d.removed}</span>`}</div>`;
  if (d.binary) return head + '<div class="nothing">File binario: differenze non mostrate. Usa “Apri questa versione”.</div>';
  if (!d.lines.length) return head + '<div class="nothing">Nessuna differenza di contenuto rispetto alla versione precedente.</div>';
  const note = !d.prev && !v.deleted ? '<div class="nothing">Prima versione registrata: tutto il contenuto è nuovo.</div>' : '';
  const cls = { '+': 'add', '-': 'del', '@': 'hunk', ' ': '' };
  const lines = d.lines.map((l) => `<div class="dl ${cls[l.k]}">${l.k === '@' ? esc(l.t) : esc(l.k + l.t)}</div>`).join('');
  return head + note + `<div class="dlines">${lines}</div>` + (d.truncated ? '<div class="nothing">Differenze troppo lunghe: mostrate solo le prime righe.</div>' : '');
}

// historyDialog shows the versions of one remote file, the differences of
// each from the one before, and restores one on the server.
function historyDialog(site, remote) {
  let versions = [];
  let cur = null;
  const o = dialog(`Cronologia di “${baseName(remote)}”`, `
    <p class="hist-path">${esc(remote)}</p>
    <div class="hist"><div class="hist-list" id="hl" tabindex="0"></div><div class="hist-diff" id="hd"></div></div>`, [
    { label: 'Cronologia della cartella', cls: 'left', fn: () => { siteHistoryDialog(site, parentOf(remote)); return true; } },
    { label: 'Apri questa versione', fn: async () => {
      if (!cur) return true;
      if (cur.deleted) throw new Error('In questa versione il file era stato eliminato: scegline una precedente.');
      await Go.HistoryOpen(site.id, remote, cur.rev);
      return true;
    } },
    { label: 'Ripristina sul server…', fn: () => { restore(); return true; } },
    { label: 'Chiudi', cls: 'primary' },
  ]);
  o.querySelector('.dialog').classList.add('wide');

  const render = () => {
    const hl = $('#hl', o);
    if (!versions.length) {
      hl.innerHTML = '';
      $('#hd', o).innerHTML = `<div class="nothing">${esc(histEmpty(site))}</div>`;
      return;
    }
    hl.innerHTML = versions.map((v, i) => `<div class="hv ${v === cur ? 'on' : ''}" data-v="${i}">
      <div class="hv-t">${esc(fmtDateSec(v.time))}</div>
      <div class="hv-l">${esc(v.label)}${v.deleted ? '' : ' · ' + fmtSize(v.size)}</div></div>`).join('');
    hl.querySelector('.hv.on')?.scrollIntoView({ block: 'nearest' });
  };
  async function select(v) {
    if (!v) return;
    cur = v;
    render();
    const hd = $('#hd', o);
    hd.innerHTML = '<div class="nothing">Caricamento…</div>';
    try {
      const d = await Go.HistoryDiff(site.id, remote, v.rev);
      if (cur === v) { hd.innerHTML = diffHtml(d, v); hd.scrollTop = 0; }
    } catch (e) { if (cur === v) hd.innerHTML = `<div class="nothing">${esc(errMsg(e))}</div>`; }
  }
  async function load() {
    versions = (await Go.HistoryVersions(site.id, remote)) || [];
    cur = null;
    if (versions.length) select(versions[0]); else render();
  }
  function restore() {
    if (!cur) return;
    if (cur.deleted) throw new Error('In questa versione il file era stato eliminato: scegline una precedente.');
    if (site.readOnly) throw new Error('Il sito è in sola lettura.');
    const v = cur;
    confirmDialog(`Ripristinare la versione del ${fmtDateSec(v.time)}?`, `${remote} sul server verrà sostituito con questa versione. Il contenuto attuale resta nella cronologia.`, 'Ripristina', async () => {
      await Go.HistoryRestore(site.id, remote, v.rev);
      toast(`${baseName(remote)} ripristinato sul server`);
      await load();
      refreshFolder(site.id, parentOf(remote));
    });
  }
  $('#hl', o).onclick = (e) => { const el = e.target.closest('[data-v]'); if (el) select(versions[+el.dataset.v]); };
  $('#hl', o).onkeydown = (e) => {
    if (e.key !== 'ArrowDown' && e.key !== 'ArrowUp') return;
    e.preventDefault();
    const i = versions.indexOf(cur) + (e.key === 'ArrowDown' ? 1 : -1);
    if (versions[i]) select(versions[i]);
  };
  load().catch((e) => { $('#dlgErr', o).textContent = errMsg(e); });
}

// siteHistoryDialog lists the latest recorded operations of a site, or of
// one remote folder; a click on a file opens its history.
async function siteHistoryDialog(site, under = '') {
  const inFolder = under && under !== '/';
  const o = dialog(inFolder ? `Cronologia di ${under}` : `Cronologia di ${site.name}`, `
    <div class="hist-log" id="hlog"><div class="nothing">Caricamento…</div></div>`, [
    { label: 'Mostra il repository nel Finder', cls: 'left', fn: async () => { await Go.HistoryReveal(site.id); return true; } },
    { label: 'Chiudi', cls: 'primary' },
  ]);
  o.querySelector('.dialog').classList.add('wide');
  try {
    const log = (await Go.HistoryLog(site.id, inFolder ? under : '')) || [];
    const el = $('#hlog', o);
    if (!log.length) { el.innerHTML = `<div class="nothing">${esc(histEmpty(site))}</div>`; return; }
    el.innerHTML = log.map((c) => {
      const files = c.files.slice(0, 12);
      const more = c.files.length - files.length + (c.more || 0);
      return `<div class="hc"><div class="hc-h"><span class="hc-t">${esc(fmtDateSec(c.time))}</span><span class="hc-s" title="${esc(c.summary)}">${esc(c.summary)}</span></div>
        ${files.map((f) => `<div class="hf ${f.action}" data-f="${esc(f.path)}" title="Cronologia di ${esc(f.path)}">${icon(f.action === 'deleted' ? 'trash' : 'file', 'sm')}<span>${esc(f.path)}</span></div>`).join('')}
        ${more > 0 ? `<div class="hf more">e altri ${more}</div>` : ''}</div>`;
    }).join('');
    el.onclick = (e) => { const f = e.target.closest('[data-f]')?.dataset.f; if (f) historyDialog(site, f); };
  } catch (e) { $('#dlgErr', o).textContent = errMsg(e); }
}

async function settingsDialog() {
  const s = await Go.GetSettings();
  dialog('Impostazioni', `
    <div class="form">
      <label>Editor</label><div class="row2"><input type="text" id="s_editor" value="${esc(s.editorApp)}" placeholder="App predefinita di macOS" style="flex:1"><button class="btn" id="pickApp">Scegli…</button></div>
      <span></span><div class="hint">Es. Visual Studio Code, Cursor, Sublime Text, Nova. Vuoto = app predefinita per il tipo di file.</div>
      <label>Scarica in</label><div class="row2"><input type="text" id="s_dl" value="${esc(s.downloadDir)}" style="flex:1"><button class="btn" id="pickDl">Scegli…</button></div>
      <label>Trasferimenti</label><select id="s_workers">${[1, 2, 3, 4, 5, 6, 8].map((n) => `<option ${n === s.workers ? 'selected' : ''}>${n}</option>`).join('')}</select>
      <span></span><div class="hint">Numero di trasferimenti in parallelo.</div>
      <span></span><label style="display:flex;gap:6px;align-items:center;color:var(--text)"><input type="checkbox" id="s_hidden" ${s.showHidden ? 'checked' : ''}> Mostra file nascosti</label>
      <span></span><label style="display:flex;gap:6px;align-items:center;color:var(--text)"><input type="checkbox" id="s_atomic" ${s.atomicUploads ? 'checked' : ''}> Caricamento sicuro</label>
      <span></span><div class="hint">Carica in un file temporaneo e lo rinomina solo a fine trasferimento: il sito non vede mai file a metà. I file sostituiti mantengono i loro permessi; sui server FTP che non permettono di leggerli o cambiarli vengono sovrascritti direttamente.</div>
      <h4>Storico versioni</h4>
      <span></span><label style="display:flex;gap:6px;align-items:center;color:var(--text)"><input type="checkbox" id="s_hist" ${s.history ? 'checked' : ''}> Registra lo storico delle versioni</label>
      <span></span><div class="hint">Ogni file scaricato, caricato, sincronizzato o salvato in modifica viene registrato in un repository git per sito, fuori dalla cartella locale. Da “Cronologia…” vedi le differenze e ripristini una versione. Si può spegnere anche per un solo sito.</div>
      <label>Dimensione max</label><div class="row2"><input type="number" id="s_histMax" value="${s.historyMaxMB ?? 5}" min="0" style="width:80px"><span class="hint" style="align-self:center">MB per file (0 = nessun limite)</span></div>
      <label>Escludi</label><textarea id="s_histEx" rows="2" spellcheck="false">${esc((s.historyExclude || []).join(', '))}</textarea>
      <span></span><div class="hint">Tipi di file da non registrare, separati da virgole (es. *.jpg, *.zip).</div>
    </div>`, [
    { label: 'Annulla' },
    { label: 'Salva', cls: 'primary', fn: async (o) => {
      const n = {
        ...s, editorApp: $('#s_editor', o).value.trim(), downloadDir: $('#s_dl', o).value.trim(), workers: parseInt($('#s_workers', o).value), showHidden: $('#s_hidden', o).checked, atomicUploads: $('#s_atomic', o).checked,
        history: $('#s_hist', o).checked, historyMaxMB: Math.max(0, parseInt($('#s_histMax', o).value) || 0),
        historyExclude: $('#s_histEx', o).value.split(/[,\n]/).map((x) => x.trim()).filter(Boolean),
      };
      await Go.SaveSettings(n);
      S.settings = n;
      renderFiles();
    } },
  ], (o) => {
    $('#pickApp', o).onclick = async () => { const f = await Go.PickApp(); if (f) $('#s_editor', o).value = f; };
    $('#pickDl', o).onclick = async () => { const f = await Go.PickDir(); if (f) $('#s_dl', o).value = f; };
  });
}

// ---------------------------------------------------------------- boot
(async function boot() {
  S.settings = await Go.GetSettings();
  for (const j of await Go.Jobs()) S.jobs.set(j.id, j);
  for (const e of await Go.EditSessions()) S.edits.set(e.id, e);
  await loadStore();
  renderTabs(); renderToolbar(); renderFiles(); renderBottom();
})();
