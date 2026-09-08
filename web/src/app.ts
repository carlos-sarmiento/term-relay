import { Terminal } from '@xterm/xterm';
import { FitAddon } from '@xterm/addon-fit';
import { appearanceKey, defaults, fontFamily, loadFonts, parseAppearance, readAppearance, themes, validFont, type Appearance } from './appearance';
import './style.css';

interface Workspace { workspaceId: string; name?: string; paneCount: number }
interface PaneInfo { paneId: number; title?: string; cols?: number; rows?: number; totalSeq?: number; clientRef?: string }
interface Message extends Partial<PaneInfo> {
  type: string; cid?: number; workspaceId?: string; name?: string; workspaces?: Workspace[];
  panes?: PaneInfo[]; layout?: string; error?: string; targetKind?: string; ticket?: string;
  closeStatus?: string; busyCount?: number; unknownCount?: number;
}
interface Pane { info: PaneInfo; root: HTMLElement; host: HTMLElement; term: Terminal; fit: FitAddon; replay: number; pending: number; observer: ResizeObserver }
const el = <T extends HTMLElement = HTMLElement>(id: string) => document.getElementById(id) as T;
const panes = new Map<number, Pane>();
const pending = new Map<number, { resolve: (m: Message) => void; reject: (e: Error) => void; timer: number }>();
let socket: WebSocket | undefined, cid = 0, attached = '', requested = '', workspaces: Workspace[] = [];
let active = 0, maximized = 0, layout = 'tabs', reconnectTimer = 0, retry = 0;
let appearance = readAppearance();
document.documentElement.dataset.theme = appearance.theme;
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
  el('connection').textContent = text; el('connection').dataset.state = state; el('connection').title = text;
  document.body.classList.toggle('disconnected', state !== 'online');
  updateControls(); renderWorkspaces(); renderTabs();
}
function updateControls() {
  for (const id of ['new-workspace','new-pane','first-pane']) el<HTMLButtonElement>(id).disabled = !online();
  el<HTMLSelectElement>('layout').disabled = !online() || !attached;
  for (const id of ['rename-pane','expand-pane']) el<HTMLButtonElement>(id).disabled = !online() || !panes.has(active);
  el('expand-pane').setAttribute('aria-pressed', String(maximized !== 0));
}
function connect() {
  clearTimeout(reconnectTimer); status('Connecting…', 'offline');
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
    status('Reconnecting…', 'offline');
    el('reconnect').hidden = false; el('sign-in').hidden = false;
    if (retry < 5) reconnectTimer = window.setTimeout(connect, Math.min(1000 * 2 ** retry++, 15000));
    else status('Sign in to reconnect', 'offline');
  };
}

function receive(m: Message) {
  switch (m.type) {
    case 'workspace-list':
      workspaces = m.workspaces || []; renderWorkspaces();
      if (!requested && (!attached || !workspaces.some(w => w.workspaceId === attached))) {
        let saved: string | null = null; try { saved = localStorage.getItem('term-relay.workspace'); } catch { /* Storage can be disabled. */ }
        const ws = workspaces.find(w => w.workspaceId === attached || w.workspaceId === saved) || workspaces[0];
        if (ws) action(() => attach(ws.workspaceId))();
      }
      // Each new WebSocket must attach, even if the previous one had live panes.
      if (!requested && attached && !wsAttached) action(() => attach(attached))();
      break;
    case 'composition':
      disposePanes(); attached = m.workspaceId || ''; requested = ''; wsAttached = true; ownSize.clear();
      try { localStorage.setItem('term-relay.workspace', attached); } catch { /* Keep working without persistence. */ }
      loadLayout(m.layout);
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
      const p = panes.get(m.paneId!); if (p) { p.info.title = m.name; p.root.setAttribute('aria-label',paneName(p.info)); renderTabs(); } break;
    }
    case 'pane-resized': {
      const p = panes.get(m.paneId!); if (p && m.cols && m.rows) { ownSize.delete(m.paneId!); p.term.resize(m.cols, m.rows); } break;
    }
    case 'layout-saved': if (m.workspaceId === attached) { loadLayout(m.layout); renderPanes(); } break;
    case 'workspace-closed': if (m.workspaceId === attached) { attached = ''; wsAttached = false; disposePanes(); renderPanes(); renderWorkspaces(); } break;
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
    const group = document.createElement('div'); group.className='workspace-tab';
    const b = button(`${name} · ${w.paneCount}`, action(() => attach(w.workspaceId)));
    b.className='workspace-select'; b.disabled=!online(); b.setAttribute('aria-current', String(w.workspaceId === attached)); group.append(b);
    if(w.workspaceId===attached) {
      const actions=document.createElement('div'); actions.className='workspace-actions';
      const rename=button('✎',action(async()=>{const name=await ask('Rename workspace','',w.name||'');if(name!==null)await request({type:'rename-workspace',workspaceId:w.workspaceId,name});}),'Rename workspace');
      rename.setAttribute('aria-label','Rename workspace'); rename.className='icon-button'; rename.disabled=!online();
      const close=button('×',action(()=>closeTarget('workspace')),'Close workspace');
      close.setAttribute('aria-label','Close workspace'); close.className='icon-button close'; close.disabled=!online();
      actions.append(rename,close);group.append(actions);
    }
    return group;
  }));
}
function loadLayout(raw?: string) {
  try { const parsed = JSON.parse(raw || '{}'); layout = ['tabs','columns','grid'].includes(parsed.mode) ? parsed.mode : 'tabs'; } catch { layout = 'tabs'; }
  el<HTMLSelectElement>('layout').value = layout;
}
function renderTabs() {
  el('pane-tabs').replaceChildren(...[...panes.values()].map(p => {
    const group=document.createElement('div');group.className='terminal-tab';
    const b = button(paneName(p.info), () => activate(p.info.paneId, true));
    b.className='terminal-select'; b.disabled=!online();
    b.setAttribute('role','tab'); b.setAttribute('aria-selected', String(active === p.info.paneId)); b.setAttribute('aria-controls', `pane-${p.info.paneId}`);
    const close=button('×',action(()=>closeTarget('pane',p.info.paneId)),`Close ${paneName(p.info)}`);
    close.className='icon-button close';close.setAttribute('aria-label',`Close terminal ${p.info.paneId}`);close.disabled=!online();
    group.append(b,close);return group;
  }));
}
function renderPanes() {
  if (!panes.has(active)) active = panes.keys().next().value || 0;
  if (!panes.has(maximized)) maximized = 0;
  const single = mobile.matches || layout === 'tabs' || maximized !== 0;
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
function addPane(info: PaneInfo) {
  if (panes.has(info.paneId)) return;
  const root = document.createElement('section'); root.className='pane'; root.id=`pane-${info.paneId}`;
  root.setAttribute('aria-label',paneName(info));
  const host=document.createElement('div'); host.className='terminal-host'; root.append(host); el('panes').append(root);
  const term = new Terminal({cols:info.cols||80,rows:info.rows||24,fontSize:appearance.size,fontFamily:fontFamily(appearance.font),cursorBlink:false,scrollback:5000,allowProposedApi:false,theme:themes[appearance.theme]});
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
  const p: Pane={info,root,host,term,fit,replay:info.totalSeq||0,pending:0,observer:new ResizeObserver(()=>{if(ownSize.has(info.paneId)) fitPane(info.paneId,false);})};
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
async function newPane() {
  if(!attached) { const m=await request({type:'create-workspace',name:'Workspace'});await attach(m.workspaceId!); }
  creatorRef=crypto.randomUUID(); await request({type:'create-pane',clientRef:creatorRef});
}
async function closeTarget(kind: string, paneId?: number) {
  const outcome=await request({type:'close-intent',targetKind:kind,workspaceId:attached,paneId});
  if(outcome.closeStatus==='confirmation-required') {
    const confirmed=await ask(`Close ${kind}?`,'This will end the processes running here. Any unfinished work in the terminal will stop.');
    if(confirmed!==null) {const result=await request({type:'close-confirm',ticket:outcome.ticket});if(result.closeStatus!=='closed') notice('Terminal activity changed. Review it and try closing again.');}
  } else if(outcome.closeStatus==='failed') notice(outcome.error||'Could not close terminal');
}
el('new-workspace').onclick=action(async()=>{const name=await ask('New workspace','Group related terminals in a workspace.','');if(name===null)return;const m=await request({type:'create-workspace',name});await attach(m.workspaceId!);await newPane();});
el('new-pane').onclick=el('first-pane').onclick=action(newPane);
el('rename-pane').onclick=action(async()=>{const p=panes.get(active);if(!p)return;const name=await ask('Rename terminal','Give this terminal a name.',p.info.title||'');if(name!==null)await request({type:'rename-pane',paneId:p.info.paneId,name});});
el('expand-pane').onclick=()=>{if(!active)return;maximized=maximized===active?0:active;renderPanes();fitPane(active,true);};
el('layout').onchange=action(async()=>{layout=el<HTMLSelectElement>('layout').value;maximized=0;renderPanes();await request({type:'save-layout',workspaceId:attached,layout:JSON.stringify({mode:layout})});});
el('reconnect').onclick=()=>{wsAttached=false;retry=0;connect();};
el('sign-in').onclick=()=>location.reload();
mobile.addEventListener('change',renderPanes);
window.addEventListener('resize',()=>{for(const id of ownSize) fitPane(id,false);});
window.addEventListener('focus',()=>{if(active&&online()&&wsAttached)fitPane(active,true);});

function appearanceFields(value: Appearance) {
  el<HTMLInputElement>('appearance-font').value=value.font;
  el<HTMLInputElement>('appearance-size').value=String(value.size);
  el<HTMLSelectElement>('appearance-theme').value=value.theme;
  previewAppearance();
}
function previewAppearance() {
  const field=el<HTMLInputElement>('appearance-font');
  field.setCustomValidity(validFont(field.value)?'':'Enter a font family name, not CSS or a URL.');
  const candidate=parseAppearance({font:field.value,size:el<HTMLInputElement>('appearance-size').valueAsNumber,theme:el<HTMLSelectElement>('appearance-theme').value});
  const preview=el('appearance-preview');preview.style.fontFamily=fontFamily(candidate.font);preview.style.fontSize=`${candidate.size}px`;
  preview.style.backgroundColor=themes[candidate.theme].background!;preview.style.color=themes[candidate.theme].foreground!;
}
async function applyAppearance(value: Appearance, claim = false) {
  await loadFonts(value.font);
  appearance=value;document.documentElement.dataset.theme=value.theme;
  for(const p of panes.values()) {p.term.options.fontFamily=fontFamily(value.font);p.term.options.fontSize=value.size;p.term.options.theme=themes[value.theme];p.term.refresh(0,p.term.rows-1);}
  requestAnimationFrame(()=>{for(const id of ownSize)fitPane(id,false);if(claim&&active)fitPane(active,true);});
}
el('appearance-open').onclick=()=>{appearanceFields(appearance);el<HTMLDialogElement>('appearance-dialog').showModal();};
el('appearance-cancel').onclick=()=>el<HTMLDialogElement>('appearance-dialog').close();
el('appearance-reset').onclick=()=>appearanceFields(defaults);
for(const id of ['appearance-font','appearance-size','appearance-theme'])el(id).addEventListener('input',previewAppearance);
el<HTMLFormElement>('appearance-form').onsubmit=event=>{
  event.preventDefault();
  action(async()=>{
    const value=parseAppearance({font:el<HTMLInputElement>('appearance-font').value,size:el<HTMLInputElement>('appearance-size').valueAsNumber,theme:el<HTMLSelectElement>('appearance-theme').value});
    const save=el<HTMLButtonElement>('appearance-save');save.disabled=true;
    try {
      await applyAppearance(value,true);
      try {localStorage.setItem(appearanceKey,JSON.stringify(value));}catch{notice('Appearance changed for this visit; browser storage is unavailable.');}
      el<HTMLDialogElement>('appearance-dialog').close();
    } finally {save.disabled=false;}
  })();
};
window.addEventListener('storage',event=>{if(event.key===appearanceKey)action(()=>applyAppearance(readAppearance()))();});
void loadFonts(appearance.font).then(connect);
