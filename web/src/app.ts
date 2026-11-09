import { Terminal } from '@xterm/xterm';
import { FitAddon } from '@xterm/addon-fit';
import { ImageAddon } from '@xterm/addon-image';
import { SearchAddon } from '@xterm/addon-search';
import { Unicode11Addon } from '@xterm/addon-unicode11';
import { WebglAddon } from '@xterm/addon-webgl';
import { WebLinksAddon } from '@xterm/addon-web-links';
import { appearanceKey, defaults, fontFamily, loadFonts, parseAppearance, readAppearance, themes, validFont, type Appearance } from './appearance';
import './style.css';

interface Workspace { workspaceId: string; name?: string; paneCount: number }
interface PaneInfo { paneId: number; title?: string; cols?: number; rows?: number; totalSeq?: number; clientRef?: string }
interface Message extends Partial<PaneInfo> {
  type: string; cid?: number; workspaceId?: string; name?: string; workspaces?: Workspace[];
  panes?: PaneInfo[]; layout?: string; theme?: Appearance['theme']; error?: string; targetKind?: string; ticket?: string;
  uploadId?: string; uploadData?: string; uploadSize?: number; uploadPath?: string;
  closeStatus?: string; busyCount?: number; unknownCount?: number;
}
interface Pane { info: PaneInfo; root: HTMLElement; host: HTMLElement; term: Terminal; fit: FitAddon; search: SearchAddon; replay: number; replayParsing: number; pending: number; observer: ResizeObserver; disposeRendering: () => void }
interface LocalFontData { family: string; fullName: string; style: string }
declare global { interface Window { queryLocalFonts?: () => Promise<LocalFontData[]> } }
const el = <T extends HTMLElement = HTMLElement>(id: string) => document.getElementById(id) as T;
const panes = new Map<number, Pane>();
const pending = new Map<number, { resolve: (m: Message) => void; reject: (e: Error) => void; timer: number }>();
let socket: WebSocket | undefined, cid = 0, attached = '', requested = '', workspaces: Workspace[] = [];
let active = 0, maximized = 0, layout = 'tabs', reconnectTimer = 0, retry = 0, connectGeneration = 0;
let appearance = readAppearance();
document.documentElement.dataset.theme = appearance.theme;
let creatorRef = '', ownSize = new Set<number>(), messageTimer = 0, appearanceGeneration = 0;
const encoder = new TextEncoder();
const mobile = matchMedia('(max-width:700px)');
const workspaceKey = 'term-relay.workspace';

function readLastWorkspace() {
  try { return localStorage.getItem(workspaceKey)?.trim() || ''; } catch { return ''; }
}
function saveLastWorkspace(workspace: string) {
  try { localStorage.setItem(workspaceKey, workspace); } catch { /* The URL still preserves the current workspace. */ }
}

function notice(text: string) { el('message').textContent = text; el('message').hidden = false; clearTimeout(messageTimer); messageTimer = window.setTimeout(() => el('message').hidden = true, 6500); }
function online() { return socket?.readyState === WebSocket.OPEN; }
function send(m: Message) { if (!online()) throw new Error('Connection unavailable'); socket!.send(JSON.stringify(m)); }
function request(m: Message): Promise<Message> {
  return new Promise((resolve, reject) => {
    const id = ++cid;
    const timer = window.setTimeout(() => { pending.delete(id); reject(new Error('Terminal request timed out')); }, 10000);
    pending.set(id, { resolve, reject, timer });
    try { send({ ...m, cid: id }); } catch (e) { clearTimeout(timer); pending.delete(id); reject(e); }
  });
}
function action(fn: () => Promise<unknown> | void) { return () => { try { Promise.resolve(fn()).catch(e => notice(String(e.message ?? e))); } catch (e) { notice(String(e)); } }; }
function status(text: string, state: string) {
  el('connection').dataset.state = state;
  document.body.classList.toggle('disconnected', state !== 'online');
  updateControls(); renderTabs();
}
function updateControls() {
  el<HTMLButtonElement>('first-pane').disabled = !online();
  el<HTMLSelectElement>('layout').disabled = !online() || !attached;
}
function scheduleReconnect(needsLogin: boolean) {
  el('reconnect').hidden = false;
  el('sign-in').hidden = !needsLogin;
  status(needsLogin ? 'Sign in to reconnect' : 'Reconnecting…', 'offline');
  reconnectTimer = window.setTimeout(connect, Math.min(1000 * 2 ** Math.min(retry++, 4), 15000));
}
async function recoverConnection(ws: WebSocket) {
  // WebSocket errors do not expose HTTP status. Probe through the same auth
  // middleware without following redirects to the identity provider.
  let needsLogin = false;
  try {
    const response = await fetch('/api/health', {credentials:'same-origin',cache:'no-store',redirect:'manual',signal:AbortSignal.timeout(5000)});
    needsLogin = response.type === 'opaqueredirect' || response.status === 401 || response.status === 403;
  } catch { /* Network failures are retriable, not evidence of expired login. */ }
  if (socket !== ws || online()) return;
  scheduleReconnect(needsLogin);
}
// Every WebSocket needs a fresh token bound to this login session. The request
// crosses the same authentication as the socket, so it also detects an expired
// login. Resolves null when the browser must sign in again.
async function sessionToken(): Promise<string | null> {
  const response = await fetch('/api/session', {credentials:'same-origin',cache:'no-store',redirect:'manual',signal:AbortSignal.timeout(5000)});
  if (response.type === 'opaqueredirect' || response.status === 401 || response.status === 403) return null;
  if (!response.ok) throw new Error(`Session request failed with ${response.status}`);
  const body: unknown = await response.json();
  const token = (body as {token?: unknown} | null)?.token;
  if (typeof token !== 'string' || !/^[A-Za-z0-9_-]{1,128}$/.test(token)) throw new Error('Invalid session token');
  return token;
}
async function connect() {
  const generation = ++connectGeneration;
  const previous = socket; socket = undefined;
  previous?.close();
  requested = ''; wsAttached = false; ownSize.clear();
  for (const p of pending.values()) { clearTimeout(p.timer); p.reject(new Error('Connection replaced')); } pending.clear();
  clearTimeout(reconnectTimer); status('Connecting…', 'offline');
  el('reconnect').hidden = true; el('sign-in').hidden = true;
  let token: string | null | undefined;
  try { token = await sessionToken(); } catch { /* Network failures are retriable. */ }
  if (generation !== connectGeneration) return;
  if (!token) { scheduleReconnect(token === null); return; }
  // The token travels as a subprotocol, never in the URL, so proxy access
  // logs do not record it. The server selects only 'term-relay.v1'.
  const ws = new WebSocket(`${location.protocol === 'https:' ? 'wss:' : 'ws:'}//${location.host}/ws`, ['term-relay.v1', `csrf.${token}`]);
  socket = ws; ws.binaryType = 'arraybuffer';
  ws.onopen = () => { if (ws !== socket) return; retry = 0; status('Connected', 'online'); action(() => request({type:'list-workspaces'}))(); };
  ws.onmessage = event => {
    if (ws !== socket) return;
    if (event.data instanceof ArrayBuffer) {
      const data = new Uint8Array(event.data); if (data.length < 4) return;
      const pane = panes.get(new DataView(event.data).getUint32(0, true)); if (!pane) return;
      const body = data.subarray(4), replayBytes = Math.min(pane.replay, body.length);
      pane.replay -= replayBytes;
      if (replayBytes) {
        pane.replayParsing++; pane.pending++;
        pane.term.write(body.subarray(0, replayBytes), () => { pane.replayParsing--; pane.pending--; });
      }
      if (replayBytes < body.length) { pane.pending++; pane.term.write(body.subarray(replayBytes), () => { pane.pending--; }); }
      return;
    }
    let m: Message; try { m = JSON.parse(event.data); } catch { return; }
    try { receive(m); } catch (error) {
      notice(`Could not initialize terminal: ${String(error)}`);
      const p = m.cid ? pending.get(m.cid) : undefined;
      if (p) { pending.delete(m.cid!); clearTimeout(p.timer); p.reject(error instanceof Error ? error : new Error(String(error))); }
      return;
    }
    if (m.cid && pending.has(m.cid)) { const p = pending.get(m.cid)!; pending.delete(m.cid); clearTimeout(p.timer); m.type === 'error' ? p.reject(new Error(m.error || 'Request failed')) : p.resolve(m); }
  };
  ws.onclose = () => {
    if (ws !== socket) return;
    requested = ''; wsAttached = false; ownSize.clear();
    for (const p of pending.values()) { clearTimeout(p.timer); p.reject(new Error('Connection interrupted')); } pending.clear();
    status('Reconnecting…', 'offline');
    el('reconnect').hidden = false; el('sign-in').hidden = true;
    void recoverConnection(ws);
  };
}

function receive(m: Message) {
  switch (m.type) {
    case 'workspace-list':
      workspaces = m.workspaces || [];
      renderWorkspaceManagement();
      if (!destroyingWorkspaces && !requested && (!attached || !workspaces.some(w => w.workspaceId === attached))) {
        const params = new URLSearchParams(location.search);
        const explicit = params.has('workspace');
        const query = (explicit ? params.get('workspace')?.trim() : readLastWorkspace()) || 'main';
        const ws = workspaces.find(w => workspaceQuery(w) === query);
        if (ws) action(() => attach(ws.workspaceId, workspaceQuery(ws)))();
        else action(async () => {
          const created = await request({type:'create-workspace', name:query});
          await request({type:'set-workspace-theme', workspaceId:created.workspaceId, theme:appearance.theme});
          await attach(created.workspaceId!, query);
        })();
      }
      // Each new WebSocket must attach, even if the previous one had live panes.
      if (!requested && attached && !wsAttached) {
        const current = workspaces.find(w => w.workspaceId === attached);
        action(() => attach(attached, current ? workspaceQuery(current) : undefined))();
      }
      break;
    case 'composition': {
      const previousActive = m.workspaceId === attached ? active : 0;
      const previousMaximized = m.workspaceId === attached ? maximized : 0;
      const hadFocus = [...panes.values()].some(p => p.root.contains(document.activeElement));
      disposePanes(); attached = m.workspaceId || ''; requested = ''; wsAttached = true; ownSize.clear();
      const currentWorkspace = workspaces.find(w => w.workspaceId === attached);
      if (currentWorkspace) saveLastWorkspace(workspaceQuery(currentWorkspace));
      if (m.theme && m.theme !== appearance.theme) {
        appearanceGeneration++;
        appearance = {...appearance, theme:m.theme};
        document.documentElement.dataset.theme = m.theme;
      }
      loadLayout(m.layout);
      for (const info of m.panes || []) addPane(info);
      active = panes.has(previousActive) ? previousActive : panes.keys().next().value || 0;
      maximized = panes.has(previousMaximized) ? previousMaximized : 0;
      renderPanes();
      if (hadFocus) panes.get(active)?.term.focus();
      break;
    }
    case 'workspace-theme':
      if (m.workspaceId === attached && m.theme && m.theme !== appearance.theme) void applyAppearance({...appearance, theme:m.theme});
      break;
    case 'pane-added':
      if (m.workspaceId !== attached || m.paneId === undefined) break;
      addPane(m as PaneInfo); renderPanes();
      if (m.clientRef === creatorRef) { creatorRef = ''; activate(m.paneId, true); }
      break;
    case 'pane-closed':
      if (m.workspaceId && m.workspaceId !== attached) break;
      if (m.paneId !== undefined) removePane(m.paneId); renderPanes(); break;
    case 'pane-renamed': {
      const p = panes.get(m.paneId!); if (p) { p.info.title = m.name; p.root.setAttribute('aria-label',paneName(p.info)); p.root.querySelector<HTMLElement>('.pane-label')!.textContent = paneName(p.info); renderTabs(); } break;
    }
    case 'pane-resized': {
      const p = panes.get(m.paneId!); if (p && m.cols && m.rows) { ownSize.delete(m.paneId!); p.term.resize(m.cols, m.rows); } break;
    }
    case 'layout-saved': if (m.workspaceId === attached) { loadLayout(m.layout); renderPanes(); } break;
    case 'workspace-closed': if (m.workspaceId === attached) { attached = ''; wsAttached = false; disposePanes(); renderPanes(); } break;
    case 'error': if (!m.cid) notice(m.error || 'Terminal error'); break;
  }
}
let wsAttached = false, destroyingWorkspaces = false;
let contextPaneId = 0;
async function attach(id: string, query?: string) {
  if (requested) return;
  const connection = socket;
  requested = id;
  try {
    await request({type:'attach', workspaceId:id});
    if (connection !== socket) return;
    const workspace = workspaces.find(w => w.workspaceId === id);
    const current = query || (workspace ? workspaceQuery(workspace) : 'default');
    saveLastWorkspace(current);
    const url = new URL(location.href); url.searchParams.set('workspace', current);
    history.replaceState(null, '', url);
  } catch (e) { if (connection === socket) requested = ''; throw e; }
}
function workspaceQuery(workspace: Workspace) {
  return workspace.name?.trim() || 'default';
}
function paneName(p: PaneInfo) { return p.title || `Terminal ${p.paneId}`; }
function button(text: string, fn: () => void, title = text) { const b = document.createElement('button'); b.type = 'button'; b.textContent = text; b.title = title; b.addEventListener('click', fn); return b; }
function hideTabMenu() { el('tab-context-menu').hidden = true; contextPaneId = 0; }
function showTabMenu(event: MouseEvent, paneId: number) {
  event.preventDefault(); event.stopPropagation(); contextPaneId = paneId;
  const menu=el('tab-context-menu'); menu.hidden=false;
  const width=menu.offsetWidth, height=menu.offsetHeight;
  menu.style.left=`${Math.min(event.clientX,innerWidth-width-8)}px`;
  menu.style.top=`${Math.min(event.clientY,innerHeight-height-8)}px`;
}
function renderWorkspaceManagement() {
  const host=el('workspace-management');
  host.replaceChildren(...workspaces.map(workspace=>{
    const row=document.createElement('div'); row.className='workspace-row';
    const name=workspace.name?.trim() || 'default';
    const label=document.createElement('span'); label.textContent=`${name} · ${workspace.paneCount}`;
    const target=new URL(location.href); target.searchParams.set('workspace',workspaceQuery(workspace));
    const go=document.createElement('a'); go.href=target.toString(); go.textContent='Open'; go.title=`Open ${name}`;
    go.className='workspace-open'; if(workspaceQuery(workspace)===new URL(location.href).searchParams.get('workspace')) go.setAttribute('aria-current','page');
    const destroy=button('Destroy',action(()=>destroyWorkspace(workspace.workspaceId)),`Destroy ${name}`);
    destroy.className='danger-action'; destroy.disabled=!online(); row.append(label,go,destroy); return row;
  }));
}
function loadLayout(raw?: string) {
  try { const parsed = JSON.parse(raw || '{}'); layout = ['tabs','columns','grid'].includes(parsed.mode) ? parsed.mode : 'tabs'; } catch { layout = 'tabs'; }
  el<HTMLSelectElement>('layout').value = layout;
}
function renderTabs() {
  const tabs = [...panes.values()].map(p => {
    const group=document.createElement('div');group.className='terminal-tab';
    group.addEventListener('contextmenu', event=>showTabMenu(event,p.info.paneId));
    const b = button(paneName(p.info), () => activate(p.info.paneId, true));
    b.className='terminal-select'; b.disabled=!online();
    b.setAttribute('role','tab'); b.setAttribute('aria-selected', String(active === p.info.paneId)); b.setAttribute('aria-controls', `pane-${p.info.paneId}`);
    const close=button('×',action(()=>closeTarget('pane',p.info.paneId)),`Close ${paneName(p.info)}`);
    close.className='icon-button close';close.setAttribute('aria-label',`Close terminal ${p.info.paneId}`);close.disabled=!online();
    const rename=button('✎',action(async()=>{const name=await ask('Rename terminal','Give this terminal a name.',p.info.title||'');if(name!==null)await request({type:'rename-pane',paneId:p.info.paneId,name});}),'Rename terminal');
    rename.className='icon-button';rename.setAttribute('aria-label',`Rename ${paneName(p.info)}`);rename.disabled=!online();
    group.append(b,rename,close);return group;
  });
  const add = button('+', action(newPane), 'New terminal');
  add.className = 'new-tab'; add.setAttribute('aria-label', 'New terminal'); add.disabled = !online();
  el('pane-tabs').replaceChildren(...tabs, add);
}
function renderPanes() {
  if (!panes.has(active)) active = panes.keys().next().value || 0;
  if (!panes.has(maximized)) maximized = 0;
  const single = mobile.matches || layout === 'tabs' || maximized !== 0;
  el('panes').classList.toggle('single-pane', single);
  el('panes').classList.toggle('split-layout', !single && (layout === 'columns' || layout === 'grid'));
  const count = panes.size, columns = layout === 'columns' ? count : Math.ceil(Math.sqrt(count));
  el('panes').style.gridTemplateColumns = `repeat(${single ? 1 : Math.max(1, columns)},minmax(0,1fr))`;
  el('panes').style.gridTemplateRows = single ? '1fr' : `repeat(${Math.max(1,Math.ceil(count / Math.max(1,columns)))},minmax(120px,1fr))`;
  for (const [id,p] of panes) { p.root.hidden = single && id !== (maximized || active); p.root.classList.toggle('active', id === active); }
  el('empty').hidden = panes.size !== 0; renderTabs(); updateControls();
  requestAnimationFrame(() => { for (const id of ownSize) fitPane(id, false); });
}
function fitPane(id: number, claim: boolean) {
  const p = panes.get(id); if (!p || p.root.hidden || !online() || !wsAttached) return;
  const size = p.fit.proposeDimensions(); if (!size) return;
  const cols = Math.max(2,Math.min(500,size.cols)), rows = Math.max(1,Math.min(200,size.rows));
  if (!claim && p.term.cols === cols && p.term.rows === rows) return;
  p.term.resize(cols, rows); ownSize.add(id);
  send({type:claim ? 'pane-focus' : 'resize', paneId:id, cols, rows});
}
function activate(id: number, focus: boolean) {
  active = id; if (maximized) maximized = id; renderPanes(); fitPane(id,true);
  if (focus) panes.get(id)?.term.focus();
}
function input(id: number, data: Uint8Array) {
  if (!online() || !wsAttached || requested) return;
  if (!ownSize.has(id)) fitPane(id,true);
  for (let offset=0;offset<data.length;offset+=16000) { const chunk=data.subarray(offset,offset+16000); const frame=new Uint8Array(chunk.length+4); new DataView(frame.buffer).setUint32(0,id,true); frame.set(chunk,4); socket!.send(frame); }
}
function base64(data: Uint8Array) {
  let binary = '';
  for (let offset=0; offset<data.length; offset+=0x8000) binary += String.fromCharCode(...data.subarray(offset, offset+0x8000));
  return btoa(binary);
}
const maxUploadSize = 20 * 1024 * 1024;
let pasteQueue: Promise<void> = Promise.resolve();
function pasteTarget(target = panes.get(active)) {
  const connection = socket, workspace = attached;
  return {target, connection, valid: () => !!target && panes.get(target.info.paneId) === target && socket === connection && attached === workspace && !requested && wsAttached && online() && target.replay === 0 && target.replayParsing === 0};
}
function queueFiles(files: File[], context: ReturnType<typeof pasteTarget>) {
  const job = pasteQueue.then(() => uploadFiles(files, context));
  pasteQueue = job.catch(() => {});
  return job;
}
async function uploadFiles(files: File[], {target, connection, valid}: ReturnType<typeof pasteTarget>) {
  if (!target || !valid()) throw new Error('Terminal is unavailable');
  if (files.some(file => file.size > maxUploadSize)) throw new Error('Files must be 20 MiB or smaller');
  const paths: string[] = [];
  for (const file of files) {
    if (!valid()) throw new Error('Upload target changed');
    notice(`Uploading ${file.name}…`);
    let uploadId: string | undefined;
    try {
      const begin = await request({type:'upload-begin', paneId:target.info.paneId, name:file.name.slice(0,200), uploadSize:file.size});
      uploadId = begin.uploadId;
      if (!uploadId) throw new Error('Server did not accept upload');
      for (let offset = 0; offset < file.size; offset += 24 * 1024) {
        if (!valid()) throw new Error('Upload target changed');
        const bytes = new Uint8Array(await file.slice(offset, offset + 24 * 1024).arrayBuffer());
        if (!valid()) throw new Error('Upload target changed');
        await request({type:'upload-chunk',paneId:target.info.paneId,uploadId,uploadData:base64(bytes)});
      }
      if (!valid()) throw new Error('Upload target changed');
      const result = await request({type:'upload-finish',paneId:target.info.paneId,uploadId});
      if (!result.uploadPath) throw new Error('Server did not return an uploaded path');
      paths.push(result.uploadPath);
    } catch (error) {
      if (uploadId && socket === connection && online()) await request({type:'upload-cancel',uploadId}).catch(() => {});
      throw error;
    }
  }
  if (!valid()) throw new Error('Upload finished, but the terminal target changed');
  // One paste event per file lets Codex recognize each image independently.
  // Shell quoting prevents filenames (or runtime directory names) becoming code.
  for (const path of paths) target.term.paste("'" + path.replaceAll("'", "'\\''") + "' ");
  notice(`${paths.length} file${paths.length === 1 ? '' : 's'} pasted`);
}
async function pasteClipboard() {
  const context = pasteTarget();
  if (!context.target || !context.valid()) return;
  if (navigator.clipboard?.read) {
    try {
      const items = await navigator.clipboard.read();
      const files: File[] = [];
      let text = '';
      for (const item of items) {
        const type = item.types.find(value => value.startsWith('image/'));
        if (type) files.push(new File([await item.getType(type)], `clipboard.${type === 'image/jpeg' ? 'jpg' : type.split('/')[1]}`, {type}));
        else if (item.types.includes('text/plain')) text += await (await item.getType('text/plain')).text();
      }
      if (files.length) { await queueFiles(files, context); return; }
      if (text && context.valid()) context.target.term.paste(text);
      return;
    } catch (error) {
      // A read permission failure can still allow text-only clipboard access.
      if (!(error instanceof DOMException && ['NotAllowedError','NotSupportedError'].includes(error.name))) throw error;
    }
  }
  const text = await navigator.clipboard.readText();
  if (text && context.valid()) context.target.term.paste(text);
}
function pasteEvent(event: ClipboardEvent, target: Pane) {
  event.preventDefault(); event.stopImmediatePropagation();
  const context = pasteTarget(target), data = event.clipboardData;
  if (!data || !context.valid()) return;
  const files = Array.from(data.files);
  if (files.length) void queueFiles(files, context).catch(error => notice(`Could not paste files: ${error.message}`));
  else target.term.paste(data.getData('text/plain'));
}
function openTerminalLink(event: MouseEvent, uri: string) {
  if (event.button !== 0) return;
  try {
    const url = new URL(uri);
    if (url.protocol !== 'http:' && url.protocol !== 'https:') return;
    window.open(url.href, '_blank', 'noopener,noreferrer');
  } catch { /* Ignore malformed terminal links. */ }
}
function addPane(info: PaneInfo) {
  if (panes.has(info.paneId)) return;
  const root = document.createElement('section'); root.className='pane'; root.id=`pane-${info.paneId}`;
  root.setAttribute('aria-label',paneName(info));
  const label=document.createElement('span'); label.className='pane-label'; label.textContent=paneName(info); label.title=paneName(info);
  const host=document.createElement('div'); host.className='terminal-host'; root.append(label,host); el('panes').append(root);
  const term = new Terminal({cols:info.cols||80,rows:info.rows||24,fontSize:appearance.size,fontFamily:fontFamily(appearance.font),cursorBlink:false,scrollback:5000,allowProposedApi:true,theme:themes[appearance.theme],linkHandler:{activate:openTerminalLink}});
  try {
  const fit = new FitAddon(); term.loadAddon(fit);
  const unicode = new Unicode11Addon(); term.loadAddon(unicode);
  term.unicode.activeVersion = '11';
  const search = new SearchAddon(); term.loadAddon(search);
  term.loadAddon(new WebLinksAddon(openTerminalLink));
  term.open(host);
  const optionalAddon = (addon: import('@xterm/xterm').ITerminalAddon) => {
    try { term.loadAddon(addon); } catch (error) { addon.dispose(); console.warn('Optional terminal renderer unavailable', error); }
  };
  optionalAddon(new ImageAddon({pixelLimit:16_777_216,storageLimit:64}));
  let webgl: WebglAddon | undefined, contextLoss: { dispose: () => void } | undefined;
  const disposeRendering = () => { contextLoss?.dispose(); contextLoss = undefined; const addon = webgl; webgl = undefined; addon?.dispose(); };
  try {
    webgl = new WebglAddon(); contextLoss = webgl.onContextLoss(disposeRendering); term.loadAddon(webgl);
  } catch (error) { disposeRendering(); console.warn('WebGL unavailable; using default renderer', error); }
  term.attachCustomKeyEventHandler(event => {
    if (event.key === 'Enter' && event.shiftKey && !event.ctrlKey && !event.altKey && !event.metaKey) {
      // Returning false only skips xterm handling; cancel the browser default
      // too, otherwise keypress emits a second, unmodified Enter.
      event.preventDefault();
      if (event.type === 'keydown') input(info.paneId, encoder.encode('\x1b[13;2u'));
      return false;
    }
    return true;
  });
  // The server emulator alone answers terminal queries. Browser replies would
  // duplicate them, potentially becoming stray shell input after a TUI exits.
  for (const prefix of ['', '>', '=']) term.parser.registerCsiHandler({prefix,final:'c'},()=>true);
  for (const prefix of ['', '?']) term.parser.registerCsiHandler({prefix,final:'n'},()=>true);
  for (const prefix of ['', '?']) term.parser.registerCsiHandler({prefix,intermediates:'$',final:'p'},()=>true);
  term.parser.registerCsiHandler({prefix:'?',final:'u'},()=>true);
  term.parser.registerCsiHandler({prefix:'?',final:'S'},()=>true);
  term.parser.registerCsiHandler({final:'t'},params=>[14,16,18,19,20,21].includes(Number(params[0])));
  for (const id of [10,11,12]) term.parser.registerOscHandler(id,data=>data.includes('?'));
  term.parser.registerOscHandler(52,()=>true);
  term.parser.registerDcsHandler({intermediates:'$',final:'q'},()=>true);
  term.parser.registerDcsHandler({intermediates:'+',final:'q'},()=>true);
  const p: Pane={info,root,host,term,fit,search,replay:info.totalSeq||0,replayParsing:0,pending:0,disposeRendering,observer:new ResizeObserver(()=>{if(ownSize.has(info.paneId)) fitPane(info.paneId,false);})};
  panes.set(info.paneId,p); p.observer.observe(host);
  host.addEventListener('pointerdown',()=>activate(info.paneId,false));
  host.addEventListener('paste',event=>pasteEvent(event,p),true);
  host.addEventListener('dragover',event=>{event.preventDefault(); if(event.dataTransfer) event.dataTransfer.dropEffect='copy';});
  host.addEventListener('drop',event=>{
    event.preventDefault(); event.stopPropagation(); activate(info.paneId,true);
    const files = Array.from(event.dataTransfer?.files ?? []);
    if (files.length) void queueFiles(files,pasteTarget(p)).catch(error=>notice(`Could not upload files: ${error.message}`));
    else if (pasteTarget(p).valid()) p.term.paste(event.dataTransfer?.getData('text/plain') ?? '');
  });
  term.onData(data=>{if(panes.get(info.paneId)===p && p.replay===0 && p.replayParsing===0) input(info.paneId,encoder.encode(data));});
  term.onBinary(data=>{if(panes.get(info.paneId)===p && p.replay===0 && p.replayParsing===0) input(info.paneId,Uint8Array.from(data,c=>c.charCodeAt(0)&255));});
  } catch (error) { term.dispose(); root.remove(); throw error; }
}
function removePane(id: number) { const p=panes.get(id); if(p){p.observer.disconnect();p.disposeRendering();p.term.dispose();p.root.remove();panes.delete(id);ownSize.delete(id);} }
function disposePanes() { for(const id of panes.keys()) removePane(id); }
function ask(title: string, description: string, value?: string): Promise<string|null> {
  const dialog=el<HTMLDialogElement>('dialog'), field=el<HTMLInputElement>('dialog-input');
  if(dialog.open) return Promise.resolve(null);
  el('dialog-title').textContent=title;el('dialog-description').textContent=description;field.hidden=value===undefined;field.value=value||'';
  el('dialog-ok').textContent=value===undefined?'Close':'Save';dialog.returnValue='';dialog.showModal();
  field.onkeydown = value===undefined ? null : event => { if(event.key==='Enter'){ event.preventDefault(); dialog.close('ok'); } };
  if(value!==undefined){field.focus();field.select();}
  return new Promise(resolve=>dialog.addEventListener('close',()=>resolve(dialog.returnValue==='ok'?field.value:null),{once:true}));
}
async function newPane() {
  if(!attached) { const m=await request({type:'create-workspace',name:'Workspace'});await attach(m.workspaceId!, 'Workspace'); }
  creatorRef=crypto.randomUUID(); await request({type:'create-pane',clientRef:creatorRef});
}
async function closeTarget(kind: string, paneId?: number) {
  const outcome=await request({type:'close-intent',targetKind:kind,workspaceId:attached,paneId});
  if(outcome.closeStatus==='confirmation-required') {
    const confirmed=await ask(`Close ${kind}?`,'This will end the processes running here. Any unfinished work in the terminal will stop.');
    if(confirmed!==null) {const result=await request({type:'close-confirm',ticket:outcome.ticket});if(result.closeStatus!=='closed') notice('Terminal activity changed. Review it and try closing again.');}
  } else if(outcome.closeStatus==='failed') notice(outcome.error||'Could not close terminal');
}
async function destroyWorkspace(workspaceId: string) {
  const workspace=workspaces.find(item=>item.workspaceId===workspaceId);
  const name=workspace?.name || `Workspace ${workspaceId.slice(1)}`;
  const confirmed=await ask('Destroy workspace',`This will end every process running in ${name}. This cannot be undone.`);
  if(confirmed===null)return;
  const current=workspaceId===attached;
  if(current) {
    destroyingWorkspaces=true;
    const url=new URL(location.href); url.searchParams.delete('workspace'); history.replaceState(null,'',url);
  }
  try {
    await request({type:'close-workspace',workspaceId});
    if(current) {
    await request({type:'list-workspaces'});
    }
  } finally { if(current) destroyingWorkspaces=false; }
  renderWorkspaceManagement();
}
el('first-pane').onclick=action(newPane);
el('tab-menu-rename').onclick=action(async()=>{const p=panes.get(contextPaneId);hideTabMenu();if(!p)return;const name=await ask('Rename terminal','Give this terminal a name.',p.info.title||'');if(name!==null)await request({type:'rename-pane',paneId:p.info.paneId,name});});
el('tab-menu-close').onclick=action(()=>{const id=contextPaneId;hideTabMenu();if(id)closeTarget('pane',id);});
document.addEventListener('pointerdown',event=>{if(!el('tab-context-menu').hidden&&!el('tab-context-menu').contains(event.target as Node))hideTabMenu();});
document.addEventListener('keydown',event=>{if(event.key==='Escape')hideTabMenu();});
el('layout').onchange=action(async()=>{layout=el<HTMLSelectElement>('layout').value;maximized=0;renderPanes();await request({type:'save-layout',workspaceId:attached,layout:JSON.stringify({mode:layout})});});
el('reconnect').onclick=()=>{wsAttached=false;retry=0;void connect();};
el('sign-in').onclick=()=>location.reload();
mobile.addEventListener('change',renderPanes);
window.addEventListener('resize',()=>{for(const id of ownSize) fitPane(id,false);});
window.addEventListener('focus',()=>{if(active&&online()&&wsAttached)fitPane(active,true);});
window.addEventListener('keydown', event => {
  const pane = panes.get(active), target = event.target;
  if (document.querySelector('dialog[open]') || !(target instanceof HTMLElement)) return;
  if (!target.classList.contains('xterm-helper-textarea') && (target.isContentEditable || target.closest('input,textarea,select'))) return;
  if (event.metaKey && !event.ctrlKey && !event.altKey && (event.code === 'KeyW' || event.code === 'KeyT')) {
    event.preventDefault(); event.stopImmediatePropagation();
    if (event.code === 'KeyW' && event.shiftKey) { if (active) action(() => closeTarget('pane', active))(); }
    else action(newPane)();
    return;
  }
  if (!pane?.host.contains(target)) return;
  const ctrlCopy = event.ctrlKey && event.shiftKey && event.code === 'KeyC';
  // Consume every Ctrl/Alt+V variant Codex treats as a native clipboard read.
  if (event.code === 'KeyV' && (event.ctrlKey || event.altKey || event.metaKey)) {
    event.preventDefault(); event.stopImmediatePropagation();
    void pasteClipboard().catch(error => notice(`Could not paste: ${String(error.message ?? error)}. Try the browser's Paste menu.`));
    return;
  }
  if (!event.metaKey && !ctrlCopy) return;
  const terminal = panes.get(active)?.term;
  if (event.code === 'KeyC' && (terminal?.hasSelection() || ctrlCopy)) {
    event.preventDefault(); event.stopImmediatePropagation();
    if (terminal?.hasSelection()) void navigator.clipboard.writeText(terminal.getSelection()).catch(error => notice(`Could not copy terminal selection: ${String(error.message ?? error)}`));
    return;
  }
  if (event.code === 'KeyF') {
    event.preventDefault(); event.stopImmediatePropagation();
    void (async () => { const query=await ask('Search terminal','Find text in the active terminal.', ''); if (query && panes.get(pane.info.paneId) === pane) pane.search.findNext(query); })().catch(error => notice(String(error.message ?? error)));
    return;
  }
  if (event.code === 'KeyR' && event.shiftKey) {
    event.preventDefault(); event.stopImmediatePropagation();
    void navigator.serviceWorker?.getRegistrations().then(registrations => Promise.all(registrations.map(registration => registration.unregister()))).finally(() => location.reload());
    return;
  }
}, {capture:true});
if ('serviceWorker' in navigator) void navigator.serviceWorker.register('/sw.js');

function appearanceFields(value: Appearance) {
  const field=el<HTMLSelectElement>('appearance-font');
  if(![...field.options].some(option=>option.value===value.font)) field.add(new Option(value.font,value.font));
  field.value=value.font;
  el<HTMLInputElement>('appearance-size').value=String(value.size);
  el<HTMLSelectElement>('appearance-theme').value=value.theme;
  previewAppearance();
}
function previewAppearance() {
  const field=el<HTMLSelectElement>('appearance-font');
  const candidate=parseAppearance({font:field.value,size:el<HTMLInputElement>('appearance-size').valueAsNumber,theme:el<HTMLSelectElement>('appearance-theme').value});
  const preview=el('appearance-preview');preview.style.fontFamily=fontFamily(candidate.font);preview.style.fontSize=`${candidate.size}px`;
  preview.style.backgroundColor=themes[candidate.theme].background!;preview.style.color=themes[candidate.theme].foreground!;
}
async function applyAppearance(value: Appearance, claim = false) {
  const generation = ++appearanceGeneration;
  await loadFonts(value.font);
  if (generation !== appearanceGeneration) return;
  appearance=value;document.documentElement.dataset.theme=value.theme;
  for(const p of panes.values()) {p.term.options.fontFamily=fontFamily(value.font);p.term.options.fontSize=value.size;p.term.options.theme=themes[value.theme];p.term.refresh(0,p.term.rows-1);}
  requestAnimationFrame(()=>{for(const id of ownSize)fitPane(id,false);if(claim&&active)fitPane(active,true);});
}
async function loadInstalledFonts() {
  const field=el<HTMLSelectElement>('appearance-font');
  if(!window.queryLocalFonts) return;
  try {
    const fonts=await window.queryLocalFonts();
    const canvas=document.createElement('canvas'), context=canvas.getContext('2d');
    if(!context) return;
    const families=[...new Set(fonts.map(font=>font.family).filter(validFont))].sort((a,b)=>a.localeCompare(b));
    for(const family of families) {
      context.font=`16px "${family.replaceAll('"','')}"`;
      const narrow=context.measureText('iiiiiiii').width, wide=context.measureText('WWWWWWWW').width;
      if(Math.abs(narrow-wide)>0.01) continue;
      if(![...field.options].some(option=>option.value===family)) field.add(new Option(family,family));
    }
  } catch { /* Local font access is optional and permission-gated. */ }
}
el('appearance-open').onclick=async()=>{await loadInstalledFonts();renderWorkspaceManagement();appearanceFields(appearance);el<HTMLDialogElement>('appearance-dialog').showModal();};
el('appearance-cancel').onclick=()=>el<HTMLDialogElement>('appearance-dialog').close();
el('appearance-reset').onclick=()=>appearanceFields(defaults);
for(const id of ['appearance-font','appearance-size','appearance-theme'])el(id).addEventListener('input',previewAppearance);
el<HTMLFormElement>('appearance-form').onsubmit=event=>{
  event.preventDefault();
  action(async()=>{
    const value=parseAppearance({font:el<HTMLSelectElement>('appearance-font').value,size:el<HTMLInputElement>('appearance-size').valueAsNumber,theme:el<HTMLSelectElement>('appearance-theme').value});
    const save=el<HTMLButtonElement>('appearance-save');save.disabled=true;
    try {
      await applyAppearance(value,true);
      if (attached) await request({type:'set-workspace-theme', workspaceId:attached, theme:value.theme});
      try {localStorage.setItem(appearanceKey,JSON.stringify(value));}catch{notice('Appearance changed for this visit; browser storage is unavailable.');}
      el<HTMLDialogElement>('appearance-dialog').close();
    } finally {save.disabled=false;}
  })();
};
window.addEventListener('storage',event=>{if(event.key===appearanceKey)action(()=>applyAppearance(readAppearance()))();});
void loadFonts(appearance.font).then(connect);
