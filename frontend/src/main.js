import './style.css';
import * as Go from '../wailsjs/go/main/App';
import { EventsOn, OnFileDrop } from '../wailsjs/runtime/runtime';
import { icon, fileIconName } from './icons';

// ---------------------------------------------------------------- state
const S = {
  store: { folders: [], sites: [] },
  open: new Set(JSON.parse(localStorage.getItem('openFolders') || '[]')),
  filter: '',
  site: null,        // active site object
  connected: new Set(),
  root: '/',
  cwd: '/',
  entries: [],
  sel: new Set(),
  anchor: null,
  sort: { key: 'name', dir: 1 },
  loading: false,
  editingPath: false,
  jobs: new Map(),
  edits: new Map(),
  tab: 'queue',
  history: JSON.parse(localStorage.getItem('lastPaths') || '{}'),
  settings: {},
};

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
const errMsg = (e) => rawErr(e).replace(/^NEED_PASSWORD:?\s*/, '') || 'Errore sconosciuto';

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
    <div class="topbar"><div class="title" id="title">Ponte</div><div class="sub" id="sub"></div><div class="spacer"></div><span id="status"></span></div>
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
  if (S.site) S.site = S.store.sites.find((s) => s.id === S.site.id) || null;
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
  return `<div class="tree-row site ${active ? 'active' : ''}" draggable="true" data-site="${esc(s.id)}" style="padding-left:${20 + depth * 14}px" title="${esc((s.user ? s.user + '@' : '') + s.host)}">
    <span class="ico">${icon('server')}</span><span class="label">${esc(showFolder ? s.path : s.name)}</span>
    ${S.connected.has(s.id) ? '<span class="dot"></span>' : ''}<span class="proto">${protoLabel(s.protocol)}</span></div>`;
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
  const s = e.target.closest('.site');
  if (s) openSite(s.dataset.site);
});
$('#tree').addEventListener('dblclick', (e) => {
  const s = e.target.closest('.site');
  if (s) editSiteDialog(S.store.sites.find((x) => x.id === s.dataset.site));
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
      S.connected.has(site.id) ? ['Disconnetti', () => disconnect(site.id)] : null,
      '-',
      ['Elimina sito…', () => confirmDialog(`Eliminare “${site.name}”?`, 'Verrà rimossa anche la password dal Portachiavi.', 'Elimina', async () => {
        await Go.DeleteSite(site.id);
        if (S.site?.id === site.id) { S.site = null; renderFiles(); renderToolbar(); }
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

// drag sites onto folders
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
$('#tree').addEventListener('dragend', () => { dragSite = null; document.querySelectorAll('.drop').forEach((x) => x.classList.remove('drop')); });
$('#tree').addEventListener('drop', async (e) => {
  e.preventDefault();
  const f = e.target.closest('.folder');
  const id = dragSite; dragSite = null;
  document.querySelectorAll('.drop').forEach((x) => x.classList.remove('drop'));
  if (!id) return;
  await Go.MoveSite(id, f ? f.dataset.folder : '');
  loadStore();
});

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

// ---------------------------------------------------------------- connection
async function openSite(id, password = '', remember = false) {
  const site = S.store.sites.find((s) => s.id === id);
  if (!site) return;
  S.site = site;
  S.entries = []; S.sel.clear();
  S.loading = true;
  renderTree(); renderTop(); renderToolbar(); renderFiles();
  try {
    S.root = await Go.Connect(id, password, remember);
    S.connected.add(id);
    const last = S.history[id];
    await navigate(last || S.root, true);
    if (password && remember) loadStore();
  } catch (e) {
    S.loading = false;
    renderFiles();
    const raw = rawErr(e);
    const ci = raw.indexOf('CERT_UNTRUSTED:');
    if (ci >= 0) {
      let info = null;
      try { info = JSON.parse(raw.slice(ci + 15)); } catch (_) { /* fall through */ }
      if (info) { renderFiles('Certificato non verificato'); certDialog(site, info); renderTree(); renderTop(); return; }
    }
    if (needsPassword(e)) {
      passwordDialog(site, rawErr(e).includes(':') ? errMsg(e) : '');
    } else {
      renderFiles(errMsg(e));
    }
  }
  renderTree(); renderTop();
}

async function disconnect(id) {
  await Go.Disconnect(id);
  S.connected.delete(id);
  if (S.site?.id === id) { S.entries = []; S.site = null; renderFiles(); renderToolbar(); }
  renderTree(); renderTop();
}

async function navigate(path, fallback = false) {
  if (!S.site) return;
  const id = S.site.id;
  S.loading = true; renderFiles();
  try {
    const list = await Go.List(id, path);
    if (S.site?.id !== id) return;
    S.cwd = path; S.entries = list; S.sel.clear(); S.anchor = null;
    S.history[id] = path; localStorage.setItem('lastPaths', JSON.stringify(S.history));
  } catch (e) {
    if (fallback && path !== S.root) return navigate(S.root);
    toast(errMsg(e), true);
  }
  S.loading = false;
  renderToolbar(); renderFiles();
}
const refresh = () => navigate(S.cwd);

// ---------------------------------------------------------------- top + toolbar
function renderTop() {
  const s = S.site;
  $('#title').textContent = s ? s.name : 'Ponte';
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
  if (!s) { tb.innerHTML = '<div class="crumbs"><span class="muted">Scegli un sito dalla barra laterale</span></div>'; return; }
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
      case 'upload': return Go.UploadPick(s.id, S.cwd, false);
      case 'uploadFolder': return Go.UploadPick(s.id, S.cwd, true);
      case 'download': if (sel.length) { await Go.Download(s.id, sel.map((e) => e.path), ''); switchTab('queue'); } return;
      case 'downloadTo': if (sel.length) { await Go.DownloadTo(s.id, sel.map((e) => e.path)); switchTab('queue'); } return;
      case 'edit': {
        const e = arg || sel[0];
        if (!e || e.isDir) return;
        await Go.Edit(s.id, e.path);
        toast(`Aperto ${e.name}: ogni salvataggio viene caricato sul server`);
        switchTab('edits');
        return;
      }
      case 'mkdir':
        return promptDialog('Nuova cartella', 'Nome', '', async (v) => { await Go.Mkdir(s.id, joinPath(S.cwd, v)); refresh(); });
      case 'newfile':
        return promptDialog('Nuovo file', 'Nome', '', async (v) => { await Go.NewFile(s.id, joinPath(S.cwd, v)); await refresh(); });
      case 'rename': {
        const e = sel[0];
        if (!e) return;
        return promptDialog('Rinomina', 'Nuovo nome', e.name, async (v) => { await Go.Rename(s.id, e.path, joinPath(parentOf(e.path), v)); refresh(); });
      }
      case 'chmod': {
        const e = sel[0];
        return promptDialog('Permessi', 'Ottale (es. 644, 755)', '', async (v) => { await Go.Chmod(s.id, e.path, v); refresh(); });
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
          refresh();
        });
      }
    }
  } catch (e) { toast(errMsg(e), true); }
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
  const el = $('#files');
  if (!S.site) {
    el.innerHTML = `<div class="empty"><h2>Ponte</h2>Seleziona un sito per collegarti, oppure aggiungine uno.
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
  if (b === 'retry') return openSite(S.site.id);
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

function selectRow(p, e) {
  const list = sorted().map((x) => x.path);
  if (e.shiftKey && S.anchor) {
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
  if (tr && !S.sel.has(tr.dataset.p)) { S.sel = new Set([tr.dataset.p]); S.anchor = tr.dataset.p; paintSelection(); renderToolbar(); }
  const sel = selected();
  const one = sel.length === 1 ? sel[0] : null;
  const ro = S.site.readOnly;
  const items = sel.length ? [
    one?.isDir ? ['Apri', () => action('open', one), '', '↵'] : null,
    one && !one.isDir ? ['Modifica nell\'editor', () => action('edit', one), '', '↵'] : null,
    ['Scarica', () => action('download')],
    ['Scarica in…', () => action('downloadTo')],
    '-',
    ['Rinomina…', () => action('rename'), one && !ro ? '' : 'dis'],
    S.site.protocol === 'sftp' ? ['Permessi…', () => action('chmod'), one && !ro ? '' : 'dis'] : null,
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
    ['Aggiorna', refresh, '', '⌘R'],
  ];
  menu(e, items);
});

// keyboard
addEventListener('keydown', (e) => {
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
    let i = list.findIndex((x) => x.path === S.anchor);
    i = e.key === 'ArrowDown' ? Math.min(list.length - 1, i + 1) : Math.max(0, i - 1);
    selectRow(list[i].path, { shiftKey: e.shiftKey });
    document.querySelector('tr.row.sel')?.scrollIntoView({ block: 'nearest' });
  } else if (e.key === 'Backspace') { e.preventDefault(); action('up'); }
});

// drop from Finder
OnFileDrop((x, y, paths) => {
  $('#files').classList.remove('dropping');
  if (!S.site || !S.connected.has(S.site.id) || !paths?.length) return;
  let target = S.cwd;
  const row = document.elementFromPoint(x, y)?.closest('tr.row');
  if (row?.dataset.up) target = parentOf(S.cwd);
  else if (row) {
    const en = S.entries.find((e) => e.path === row.dataset.p);
    if (en?.isDir) target = en.path;
  }
  Go.Upload(S.site.id, paths, target).then(() => { switchTab('queue'); toast(`${paths.length} elementi in coda verso ${target}`); }).catch((e) => toast(errMsg(e), true));
}, false);
addEventListener('dragenter', (e) => { if (e.dataTransfer?.types?.includes('Files')) $('#files').classList.add('dropping'); });
addEventListener('dragleave', (e) => { if (!e.relatedTarget) $('#files').classList.remove('dropping'); });

// ---------------------------------------------------------------- bottom panel
function switchTab(t) { S.tab = t; renderBottom(); }

function renderBottom() {
  const jobs = [...S.jobs.values()];
  const active = jobs.filter((j) => j.status === 'queued' || j.status === 'running').length;
  const edits = [...S.edits.values()];
  $('#tabs').innerHTML = `
    <span class="tab ${S.tab === 'queue' ? 'on' : ''}" data-t="queue">Coda${active ? ` (${active})` : ''}</span>
    <span class="tab ${S.tab === 'edits' ? 'on' : ''}" data-t="edits">File in modifica${edits.length ? ` (${edits.length})` : ''}</span>
    <span class="spacer"></span>
    ${S.tab === 'queue' && jobs.some((j) => !['queued', 'running'].includes(j.status)) ? '<button class="btn ghost" data-b="clear">Pulisci completati</button>' : ''}`;
  const p = $('#panel');
  if (S.tab === 'queue') {
    if (!jobs.length) { p.innerHTML = '<div class="nothing">Nessun trasferimento. Trascina file dal Finder sull\'elenco per caricarli.</div>'; return; }
    p.innerHTML = jobs.slice().reverse().map((j) => {
      const pct = j.total ? Math.round((j.bytes / j.total) * 100) : (j.status === 'done' ? 100 : 0);
      const st = { queued: 'In attesa', running: `${pct}% · ${fmtSize(j.bytes)} / ${fmtSize(j.total)}`, done: `Completato · ${fmtSize(j.total)}`, failed: 'Errore', cancelled: 'Annullato' }[j.status];
      const src = j.direction === 'upload' ? j.local : j.remote;
      const dst = j.direction === 'upload' ? `${j.siteName}:${j.remote}` : j.local;
      return `<div class="job ${j.status}" data-j="${j.id}" title="${esc(j.error || '')}">
        <span class="jic">${icon(j.direction === 'upload' ? 'upload' : 'download')}</span>
        <div class="what"><div>${esc(baseName(src))}${j.totalFiles > 1 ? ` <span class="muted">· ${j.files}/${j.totalFiles} file</span>` : ''}</div>
          <div class="small">${j.status === 'failed' ? esc(j.error) : '→ ' + esc(dst)}</div></div>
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
      const st = s.state === 'uploading' ? 'Caricamento…' : s.state === 'error' ? 'Errore: ' + esc(s.error) : s.uploads ? `Caricato ${s.uploads}× · ultimo ${new Date(s.lastUpload).toLocaleTimeString('it-IT')}` : 'In attesa di salvataggi';
      return `<div class="job ${s.state === 'error' ? 'failed' : ''}" data-ed="${s.id}">
        <span class="jic">${icon('edit')}</span>
        <div class="what"><div>${esc(baseName(s.remote))}</div><div class="small">${esc(s.siteName)}:${esc(s.remote)}</div></div>
        <div></div>
        <div class="st" style="grid-column: span 1">${st}</div>
        <div class="acts"><button class="btn ghost icon" data-b="reopen" title="Riapri">${icon('external')}</button><button class="btn ghost icon" data-b="stop" title="Smetti di sincronizzare">${icon('close')}</button></div>
      </div>`;
    }).join('');
  }
}

$('#tabs').addEventListener('click', async (e) => {
  const t = e.target.closest('[data-t]')?.dataset.t;
  if (t) return switchTab(t);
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
  if (b === 'reveal') Go.RevealLocal(j.local + '/' + baseName(j.remote));
  if (b === 'reopen') Go.Edit(ed.siteId, ed.remote).catch((err) => toast(errMsg(err), true));
  if (b === 'stop') { await Go.CloseEdit(ed.id); S.edits.delete(ed.id); renderBottom(); }
});

let lastRefresh = 0;
EventsOn('job', (j) => {
  const prev = S.jobs.get(j.id);
  S.jobs.set(j.id, j);
  renderBottom();
  if (j.status === 'done' && prev?.status !== 'done' && j.direction === 'upload' && S.site?.id === j.siteId && Date.now() - lastRefresh > 500) {
    lastRefresh = Date.now();
    navigate(S.cwd);
  }
  if (j.status === 'failed' && prev?.status !== 'failed') toast(`Trasferimento fallito: ${j.error}`, true);
});
EventsOn('edit', (s) => {
  const prev = S.edits.get(s.id);
  S.edits.set(s.id, s);
  renderBottom();
  if (s.uploads > (prev?.uploads || 0)) toast(`${baseName(s.remote)} caricato sul server`);
  if (s.state === 'error' && prev?.state !== 'error') toast(`Errore caricando ${baseName(s.remote)}: ${s.error}`, true);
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
    if (i != null) { m.remove(); fns[i](); }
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
  const run = async (b) => {
    if (!b.fn) return close();
    try {
      const keep = await b.fn(o);
      if (keep !== true) close();
    } catch (err) { $('#dlgErr', o).textContent = errMsg(err); }
  };
  o.querySelector('.foot').onclick = (e) => { const i = e.target.closest('[data-i]')?.dataset.i; if (i != null) run(buttons[i]); };
  o.addEventListener('keydown', (e) => {
    if (e.key === 'Escape') close();
    if (e.key === 'Enter' && e.target.tagName !== 'TEXTAREA') { e.preventDefault(); run(buttons.find((b) => b.cls?.includes('primary')) || buttons[0]); }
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
    <label style="display:flex;gap:6px;margin-top:10px;align-items:center"><input type="checkbox" id="rem" checked> Salva nel Portachiavi</label>`, [
    { label: 'Annulla' },
    { label: 'Connetti', cls: 'primary', fn: (o) => { openSite(site.id, $('#pw', o).value, $('#rem', o).checked); } },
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
    <p style="margin-top:12px">Succede spesso sugli hosting condivisi (il certificato è del server, non del dominio). Se ti fidi, Ponte ricorderà questo certificato per il sito e ti avviserà se cambia.</p>`, [
    { label: 'Annulla' },
    { label: 'Accetta e connetti', cls: 'primary', fn: async () => { await Go.TrustCert(site.id, c.fingerprint); openSite(site.id); } },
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
      <label>Cartella locale</label><input type="text" id="f_localPath" value="${esc(s.localPath)}" spellcheck="false">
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
    ...(isNew ? [] : [{ label: 'Elimina', cls: 'danger left', fn: () => confirmDialog(`Eliminare “${s.name}”?`, 'Verrà rimossa anche la password dal Portachiavi.', 'Elimina', async () => { await Go.DeleteSite(s.id); if (S.site?.id === s.id) { S.site = null; renderFiles(); renderToolbar(); } loadStore(); }) }]),
    { label: 'Annulla' },
    { label: 'Salva', cls: 'primary', fn: (o) => save(o, false) },
    { label: 'Salva e connetti', cls: 'primary', fn: (o) => save(o, true) },
  ]);
  $('#f_protocol', o).value = s.protocol;
  $('#f_auth', o).value = s.auth || 'password';
  const sync = () => {
    const sftp = $('#f_protocol', o).value === 'sftp';
    const auth = $('#f_auth', o).value;
    o.querySelectorAll('.keyrow').forEach((x) => (x.style.display = sftp && auth === 'key' ? '' : 'none'));
    o.querySelectorAll('.ftprow').forEach((x) => (x.style.display = sftp ? 'none' : ''));
    $('#f_pw', o).disabled = auth === 'anonymous' || auth === 'agent' || auth === 'ask';
  };
  $('#f_protocol', o).onchange = sync; $('#f_auth', o).onchange = sync; sync();
  $('#pickKey', o).onclick = async () => { const f = await Go.PickKeyFile(); if (f) $('#f_keyFile', o).value = f; };
  setTimeout(() => $(isNew ? '#f_name' : '#f_host', o).focus());

  async function save(o, connect) {
    const v = (k) => $('#f_' + k, o).value.trim();
    const c = (k) => $('#f_' + k, o).checked;
    const out = {
      ...s, name: v('name'), folder: v('folder'), protocol: v('protocol'), host: v('host'), port: parseInt(v('port')) || 0,
      auth: v('auth'), user: v('user'), keyFile: v('keyFile'), remotePath: v('remotePath'), localPath: v('localPath'),
      notes: $('#f_notes', o).value, readOnly: c('readOnly'), noDelete: c('noDelete'), insecureTLS: c('insecureTLS'), disableEPSV: c('disableEPSV'),
    };
    delete out.path; delete out.hasPassword;
    const saved = await Go.SaveSite(out, $('#f_pw', o).value);
    if (out.folder) { S.open.add(out.folder.split('/')[0]); localStorage.setItem('openFolders', JSON.stringify([...S.open])); }
    await loadStore();
    if (connect || S.site?.id === saved.id) openSite(saved.id);
  }
}

async function settingsDialog() {
  const s = await Go.GetSettings();
  dialog('Impostazioni', `
    <div class="form">
      <label>Editor</label><div class="row2"><input type="text" id="s_editor" value="${esc(s.editorApp)}" placeholder="App predefinita di macOS" style="flex:1"><button class="btn" id="pickApp">Scegli…</button></div>
      <span></span><div class="hint">Es. Visual Studio Code, Cursor, Sublime Text, Nova. Vuoto = app predefinita per il tipo di file.</div>
      <label>Scarica in</label><div class="row2"><input type="text" id="s_dl" value="${esc(s.downloadDir)}" style="flex:1"><button class="btn" id="pickDl">Scegli…</button></div>
      <label>Trasferimenti</label><select id="s_workers">${[1, 2, 3, 4, 5, 6, 8].map((n) => `<option ${n === s.workers ? 'selected' : ''}>${n}</option>`).join('')}</select>
      <span></span><div class="hint">Numero di trasferimenti in parallelo (effettivo al riavvio).</div>
      <span></span><label style="display:flex;gap:6px;align-items:center;color:var(--text)"><input type="checkbox" id="s_hidden" ${s.showHidden ? 'checked' : ''}> Mostra file nascosti</label>
    </div>`, [
    { label: 'Annulla' },
    { label: 'Salva', cls: 'primary', fn: async (o) => {
      const n = { editorApp: $('#s_editor', o).value.trim(), downloadDir: $('#s_dl', o).value.trim(), workers: parseInt($('#s_workers', o).value), showHidden: $('#s_hidden', o).checked };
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
  renderToolbar(); renderFiles(); renderBottom();
})();
