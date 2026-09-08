import { Terminal } from '@xterm/xterm';
import { FitAddon } from '@xterm/addon-fit';
import './style.css';

interface Workspace { workspaceId: string; name?: string; paneCount: number }
interface PaneInfo { paneId: number; title?: string; cols?: number; rows?: number; totalSeq?: number; clientRef?: string }
interface Message extends Partial<PaneInfo> {
  type: string; cid?: number; workspaceId?: string; name?: string; workspaces?: Workspace[];
  panes?: PaneInfo[]; layout?: string; error?: string; targetKind?: string; ticket?: string;
  closeStatus?: string; busyCount?: number; unknownCount?: number;
}
interface Pane { info: PaneInfo; root: HTMLElement; host: HTMLElement; title: HTMLButtonElement; term: Terminal; fit: FitAddon; replay: number; pending: number; observer: ResizeObserver }
const el = <T extends HTMLElement = HTMLElement>(id: string) => document.getElementById(id) as T;
const panes = new Map<number, Pane>();
const pending = new Map<number, { resolve: (m: Message) => void; reject: (e: Error) => void; timer: number }>();
let socket: WebSocket | undefined, cid = 0, attached = '', requested = '', workspaces: Workspace[] = [];
let active = 0, maximized = 0, layout = 'tabs', disconnected = false, reconnectTimer = 0, retry = 0;
let creatorRef = '', ownSize = new Set<number>(), messageTimer = 0;
const encoder = new TextEncoder();
const mobile = matchMedia('(max-width:700px)');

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
  el('connection').textContent = text; el('connection').dataset.state = state;
  document.body.classList.toggle('disconnected', state !== 'online');
  for (const id of ['new-workspace','new-pane','first-pane','rename-workspace','close-workspace','layout']) (el(id) as HTMLButtonElement).disabled = state !== 'online';
}
function connect() {
  clearTimeout(reconnectTimer); disconnected = false; status('Connecting…', 'offline');
  el('reconnect').hidden = true; el('sign-in').hidden = true;
  const ws = new WebSocket(`${location.protocol === 'https:' ? 'wss:' : 'ws:'}//${location.host}/ws`);
  socket = ws; ws.binaryType = 'arraybuffer';
  ws.onopen = () => { retry = 0; status('Connected', 'online'); action(() => request({type:'list-workspaces'}))(); };
  ws.onmessage = event => {
    if (ws !== socket) return;
    if (event.data instanceof ArrayBuffer) {
      const data = new Uint8Array(event.data); if (data.length < 4) return;
      const pane = panes.get(new DataView(event.data).getUint32(0, true)); if (!pane) return;
      const body = data.subarray(4); pane.replay = Math.max(0, pane.replay - body.length); pane.pending++;
      pane.term.write(body, () => { pane.pending--; }); return;
    }
    let m: Message; try { m = JSON.parse(event.data); } catch { return; }
    receive(m);
    if (m.cid && pending.has(m.cid)) { const p = pending.get(m.cid)!; pending.delete(m.cid); clearTimeout(p.timer); m.type === 'error' ? p.reject(new Error(m.error || 'Request failed')) : p.resolve(m); }
  };
  ws.onclose = () => {
    if (ws !== socket) return;
    requested = ''; wsAttached = false; ownSize.clear();
    for (const p of pending.values()) { clearTimeout(p.timer); p.reject(new Error('Connection interrupted')); } pending.clear();
    status(disconnected ? 'Disconnected' : 'Reconnecting…', 'offline');
    el('reconnect').hidden = false; el('sign-in').hidden = disconnected;
    if (!disconnected && retry < 5) reconnectTimer = window.setTimeout(connect, Math.min(1000 * 2 ** retry++, 15000));
    else if (!disconnected) status('Sign in to reconnect', 'offline');
  };
}

function receive(m: Message) {
  switch (m.type) {
    case 'workspace-list':
      workspaces = m.workspaces || []; renderWorkspaces();
      if (!requested && (!attached || !workspaces.some(w => w.workspaceId === attached))) {
        const saved = localStorage.getItem('term-relay.workspace');
        const ws = workspaces.find(w => w.workspaceId === attached || w.workspaceId === saved) || workspaces[0];
        if (ws) action(() => attach(ws.workspaceId))();
      }
      // Each new WebSocket must attach, even if the previous one had live panes.
      if (!requested && attached && !wsAttached) action(() => attach(attached))();
      break;
    case 'composition':
      disposePanes(); attached = m.workspaceId || ''; requested = ''; wsAttached = true; ownSize.clear();
      localStorage.setItem('term-relay.workspace', attached); loadLayout(m.layout);
      for (const info of m.panes || []) addPane(info);
      active = panes.keys().next().value || 0; maximized = 0; renderPanes(); renderWorkspaces(); break;
    case 'pane-added':
      if (m.workspaceId !== attached || m.paneId === undefined) break;
      addPane(m as PaneInfo); renderPanes();
      if (m.clientRef === creatorRef) { creatorRef = ''; activate(m.paneId, true); }
      break;
    case 'pane-closed':
      if (m.workspaceId && m.workspaceId !== attached) break;
      if (m.paneId !== undefined) removePane(m.paneId); renderPanes(); break;
    case 'pane-renamed': {
      const p = panes.get(m.paneId!); if (p) { p.info.title = m.name; p.title.textContent = paneName(p.info); renderTabs(); } break;
    }
    case 'pane-resized': {
      const p = panes.get(m.paneId!); if (p && m.cols && m.rows) { ownSize.delete(m.paneId!); p.term.resize(m.cols, m.rows); } break;
    }
    case 'layout-saved': if (m.workspaceId === attached) { loadLayout(m.layout); renderPanes(); } break;
    case 'workspace-closed': if (m.workspaceId === attached) { attached = ''; wsAttached = false; disposePanes(); } break;
    case 'error': if (!m.cid) notice(m.error || 'Terminal error'); break;
  }
}
let wsAttached = false;
async function attach(id: string) {
  if (requested) return;
  requested = id;
  try { await request({type:'attach', workspaceId:id}); } catch (e) { requested = ''; throw e; }
}
function paneName(p: PaneInfo) { return p.title || `Terminal ${p.paneId}`; }
function button(text: string, fn: () => void, title = text) { const b = document.createElement('button'); b.textContent = text; b.title = title; b.addEventListener('click', fn); return b; }
function renderWorkspaces() {
  el('workspaces').replaceChildren(...workspaces.map(w => {
    const name = w.name || `Workspace ${w.workspaceId.slice(1)}`;
    const b = button(`${name} · ${w.paneCount}`, action(() => attach(w.workspaceId))); b.setAttribute('aria-current', String(w.workspaceId === attached)); return b;
  }));
  el('workspace-name').textContent = workspaces.find(w => w.workspaceId === attached)?.name || 'Terminals';
}
function loadLayout(raw?: string) {
  try { const parsed = JSON.parse(raw || '{}'); layout = ['tabs','columns','grid'].includes(parsed.mode) ? parsed.mode : 'tabs'; } catch { layout = 'tabs'; }
  el<HTMLSelectElement>('layout').value = layout;
}
function renderTabs() {
  el('pane-tabs').replaceChildren(...[...panes.values()].map(p => {
    const b = button(paneName(p.info), () => activate(p.info.paneId, true));
    b.setAttribute('role','tab'); b.setAttribute('aria-selected', String(active === p.info.paneId)); b.setAttribute('aria-controls', `pane-${p.info.paneId}`); return b;
  }));
}
function renderPanes() {
  if (!panes.has(active)) active = panes.keys().next().value || 0;
  if (!panes.has(maximized)) maximized = 0;
  const single = mobile.matches || layout === 'tabs' || maximized !== 0;
  const count = panes.size, columns = layout === 'columns' ? count : Math.ceil(Math.sqrt(count));
  el('panes').style.gridTemplateColumns = `repeat(${single ? 1 : Math.max(1, columns)},minmax(0,1fr))`;
  el('panes').style.gridTemplateRows = single ? '1fr' : `repeat(${Math.ceil(count / Math.max(1,columns))},minmax(180px,1fr))`;
  for (const [id,p] of panes) { p.root.hidden = single && id !== (maximized || active); p.root.classList.toggle('active', id === active); }
  el('empty').hidden = panes.size !== 0; renderTabs();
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
function addPane(info: PaneInfo) {
  if (panes.has(info.paneId)) return;
  const root = document.createElement('section'); root.className='pane'; root.id=`pane-${info.paneId}`;
  const header = document.createElement('div'); header.className='pane-header';
  const title = button(paneName(info), action(async () => {
    const name=await ask('Rename terminal','Give this terminal a name.',info.title || '');
    if (name!==null) await request({type:'rename-pane',paneId:info.paneId,name});
  }), 'Rename terminal'); title.className='pane-title';
  const expand = button('↗', () => { active=info.paneId; maximized=maximized===info.paneId ? 0 : info.paneId; renderPanes(); fitPane(info.paneId,true); }, 'Expand or restore terminal'); expand.className='pane-expand';
  const close = button('×', action(() => closeTarget('pane',info.paneId)), 'Close terminal'); close.className='pane-close'; close.setAttribute('aria-label',`Close terminal ${info.paneId}`);
  header.append(title,expand,close); const host=document.createElement('div'); host.className='terminal-host'; root.append(header,host); el('panes').append(root);
  const term = new Terminal({cols:info.cols||80,rows:info.rows||24,fontSize:14,fontFamily:'ui-monospace, "DejaVu Sans Mono", monospace',cursorBlink:true,scrollback:5000,allowProposedApi:false,theme:{background:'#111816',foreground:'#dce5e3',cursor:'#9de7bd',selectionBackground:'#416d54'}});
  const fit = new FitAddon(); term.loadAddon(fit);
  // The server emulator alone answers terminal queries. Browser replies would
  // duplicate them, potentially becoming stray shell input after a TUI exits.
  for (const prefix of ['', '>', '=']) term.parser.registerCsiHandler({prefix,final:'c'},()=>true);
  for (const prefix of ['', '?']) term.parser.registerCsiHandler({prefix,final:'n'},()=>true);
  for (const prefix of ['', '?']) term.parser.registerCsiHandler({prefix,intermediates:'$',final:'p'},()=>true);
  term.parser.registerCsiHandler({prefix:'?',final:'u'},()=>true);
  term.parser.registerCsiHandler({final:'t'},params=>[14,16,18,19,20,21].includes(Number(params[0])));
  for (const id of [10,11,12]) term.parser.registerOscHandler(id,data=>data.includes('?'));
  term.parser.registerOscHandler(52,()=>true);
  term.parser.registerDcsHandler({intermediates:'$',final:'q'},()=>true);
  term.parser.registerDcsHandler({intermediates:'+',final:'q'},()=>true);
  term.open(host);
  const p: Pane={info,root,host,title,term,fit,replay:info.totalSeq||0,pending:0,observer:new ResizeObserver(()=>{if(ownSize.has(info.paneId)) fitPane(info.paneId,false);})};
  panes.set(info.paneId,p); p.observer.observe(host);
  host.addEventListener('pointerdown',()=>activate(info.paneId,false));
  term.onData(data=>{if(p.replay===0) input(info.paneId,encoder.encode(data));});
  term.onBinary(data=>{if(p.replay===0) input(info.paneId,Uint8Array.from(data,c=>c.charCodeAt(0)&255));});
}
function removePane(id: number) { const p=panes.get(id); if(p){p.observer.disconnect();p.term.dispose();p.root.remove();panes.delete(id);ownSize.delete(id);} }
function disposePanes() { for(const id of panes.keys()) removePane(id); }
function ask(title: string, description: string, value?: string): Promise<string|null> {
  const dialog=el<HTMLDialogElement>('dialog'), field=el<HTMLInputElement>('dialog-input');
  if(dialog.open) return Promise.resolve(null);
  el('dialog-title').textContent=title;el('dialog-description').textContent=description;field.hidden=value===undefined;field.value=value||'';
  el('dialog-ok').textContent=value===undefined?'Close':'Save';dialog.returnValue='';dialog.showModal();
  if(value!==undefined){field.focus();field.select();}
  return new Promise(resolve=>dialog.addEventListener('close',()=>resolve(dialog.returnValue==='ok'?field.value:null),{once:true}));
}
async function newPane() { if(!attached) return; creatorRef=crypto.randomUUID(); await request({type:'create-pane',clientRef:creatorRef}); }
async function closeTarget(kind: string, paneId?: number) {
  const outcome=await request({type:'close-intent',targetKind:kind,workspaceId:attached,paneId});
  if(outcome.closeStatus==='confirmation-required') {
    const confirmed=await ask(`Close ${kind}?`,'This will end the processes running here. Any unfinished work in the terminal will stop.');
    if(confirmed!==null) {const result=await request({type:'close-confirm',ticket:outcome.ticket});if(result.closeStatus!=='closed') notice('Terminal activity changed. Review it and try closing again.');}
  } else if(outcome.closeStatus==='failed') notice(outcome.error||'Could not close terminal');
}
el('new-workspace').onclick=action(async()=>{const name=await ask('New workspace','Group related terminals in a workspace.','');if(name===null)return;const m=await request({type:'create-workspace',name});await attach(m.workspaceId!);await newPane();});
el('new-pane').onclick=el('first-pane').onclick=action(newPane);
el('rename-workspace').onclick=action(async()=>{const name=await ask('Rename workspace','',workspaces.find(w=>w.workspaceId===attached)?.name||'');if(name!==null)await request({type:'rename-workspace',workspaceId:attached,name});});
el('close-workspace').onclick=action(()=>closeTarget('workspace'));
el('layout').onchange=action(async()=>{layout=el<HTMLSelectElement>('layout').value;maximized=0;renderPanes();await request({type:'save-layout',workspaceId:attached,layout:JSON.stringify({mode:layout})});});
el('disconnect').onclick=()=>{disconnected=true;clearTimeout(reconnectTimer);socket?.close();};
el('reconnect').onclick=()=>{wsAttached=false;retry=0;connect();};
el('sign-in').onclick=()=>location.reload();
mobile.addEventListener('change',renderPanes);
window.addEventListener('resize',()=>{for(const id of ownSize) fitPane(id,false);});
window.addEventListener('focus',()=>{if(active&&online()&&wsAttached)fitPane(active,true);});
connect();
