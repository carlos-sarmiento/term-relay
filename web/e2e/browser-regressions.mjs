import { chromium } from '@playwright/test';
import { createServer } from 'vite';
import assert from 'node:assert/strict';

// Test-only module instrumentation: production exposes no terminal/debug API.
const server = await createServer({server:{host:'127.0.0.1',port:0,hmr:false},plugins:[{
  name:'browser-regression-access', enforce:'pre',
  transform(code,id) {
    if (id.endsWith('/src/app.ts')) return code + '\nObject.assign(window,{testApp:{panes,pending,receive,connect,recoverConnection,request,pasteClipboard,activate,removePane,WebglAddon,ImageAddon,Terminal}});';
  }
}]});
let browser;
try {
  await server.listen();
  browser = await chromium.launch({headless:true});
  const page = await browser.newPage({serviceWorkers:'block'});
  const errors=[]; page.on('pageerror',error=>errors.push(String(error)));
  await page.addInitScript(() => {
    window.queryLocalFonts=undefined;
    window.connections=[];window.sessionRequests=0;
    // There is no backend: answer the CSRF token request the UI makes before
    // each WebSocket, and record that the socket URL carries that token.
    const fetchBackend=window.fetch.bind(window);
    window.fetch=(input,init)=>{
      if(String(input)==='/api/session'){window.sessionRequests++;return Promise.resolve(new Response(JSON.stringify({token:'test-token',expiresAt:0}),{headers:{'Content-Type':'application/json'}}));}
      return fetchBackend(input,init);
    };
    window.WebSocket=class {
      static OPEN=1; readyState=0; sent=[]; closes=0;
      constructor(url,protocols){const u=new URL(url);if(u.pathname==='/ws'){this.search=u.search;this.protocols=protocols;window.connections.push(this);}}
      send(data){this.sent.push(data);}
      close(){this.closes++;this.readyState=3;this.onclose?.({});}
    };
    Object.defineProperty(navigator,'clipboard',{value:{readText:async()=>window.clipboardText||'',writeText:async text=>{window.copied=text;}}});
  });
  await page.goto(server.resolvedUrls.local[0]);
  await page.waitForFunction(()=>window.connections.length>=1 && window.testApp).catch(async error=>{console.error('Startup diagnostics',errors,await page.evaluate(()=>({connections:window.connections?.length,app:!!window.testApp})));throw error;});
  const results = await page.evaluate(async () => {
    const a=window.testApp, checks=[];
    const check=(condition,name)=>{if(!condition)throw new Error(name);checks.push(name);};
    const tick=()=>new Promise(resolve=>requestAnimationFrame(()=>setTimeout(resolve,0)));
    const write=(p,text)=>new Promise(resolve=>p.term.write(text,resolve));
    const ws=window.connections[0]; ws.readyState=1; ws.onopen();
    check(window.sessionRequests===1&&ws.search===''&&JSON.stringify(ws.protocols)===JSON.stringify(['term-relay.v1','csrf.test-token']),'websocket offers the CSRF token fetched just before it as a subprotocol, not in the URL');
    ws.onmessage({data:JSON.stringify({type:'workspace-list',workspaces:[],cid:1})});
    const composition=(panes)=>a.receive({type:'composition',workspaceId:'w1',panes});
    composition([{paneId:1}]);
    a.receive({type:'pane-added',workspaceId:'w1',paneId:2});
    check([...a.panes.values()].every(p=>p.term.unicode.activeVersion==='11'&&p.term.element),'browser-01 new and restored Unicode 11 panes');
    const p=a.panes.get(1); a.activate(1,true);
    const inputs=()=>ws.sent.filter(x=>x instanceof Uint8Array).map(x=>({id:new DataView(x.buffer).getUint32(0,true),text:new TextDecoder().decode(x.subarray(4))}));
    window.clipboardText='one\ntwo\r\nthree'; ws.sent=[];
    await a.pasteClipboard(); check(inputs().at(-1).text==='one\rtwo\rthree','browser-02 normal paste normalizes line endings');
    await write(p,'\x1b[?2004h'); ws.sent=[]; await a.pasteClipboard();
    check(inputs().at(-1).text==='\x1b[200~one\rtwo\rthree\x1b[201~','browser-02 bracketed paste');
    let finish; navigator.clipboard.readText=()=>new Promise(resolve=>finish=resolve);
    const paste=a.pasteClipboard(); a.activate(2,true); finish('captured'); await paste;
    check(inputs().at(-1).id===1,'browser-02 pending paste retains target');
    a.activate(1,true); const removed=a.pasteClipboard(); a.removePane(1); const count=inputs().length; finish('discard'); await removed;
    check(inputs().length===count,'browser-02 removed target drops paste');
    navigator.clipboard.readText=async()=>window.clipboardText;
    a.activate(2,true);
    const key=(element,code,extra={})=>{const event=new KeyboardEvent('keydown',{bubbles:true,cancelable:true,metaKey:true,code,...extra});element.dispatchEvent(event);return event.defaultPrevented;};
    const current=a.panes.get(2), field=document.querySelector('#dialog-input');
    document.querySelector('[aria-label="Rename Terminal 2"]').click();
    check(!key(field,'KeyV'),'browser-03 rename paste remains native');
    document.querySelector('#dialog').close(); await tick();
    document.querySelector('#appearance-open').click(); await tick();
    const size=document.querySelector('#appearance-size');size.value='23';
    check(!key(size,'KeyV'),'browser-03 settings paste remains native');
    a.receive({type:'workspace-list',workspaces:[{workspaceId:'w1',name:'default',paneCount:1}]});
    const saved=localStorage.getItem('term-relay.appearance');document.querySelector('.danger-action').click();
    document.querySelector('#dialog').close('cancel');await tick();
    check(document.querySelector('#appearance-dialog').open&&size.value==='23'&&localStorage.getItem('term-relay.appearance')===saved&&!ws.sent.some(x=>typeof x==='string'&&JSON.parse(x).type==='set-workspace-theme'),'browser-05 destroy cancellation preserves unsaved settings');
    document.querySelector('#appearance-dialog').close();await tick();current.term.focus();
    check(key(current.term.textarea,'KeyV',{metaKey:false,ctrlKey:true}),'browser-03 Ctrl+V intercepted');await tick();
    check(key(current.term.textarea,'KeyV',{metaKey:false,ctrlKey:true,shiftKey:true}),'browser-03 Ctrl+Shift+V intercepted');await tick();
    check(key(current.term.textarea,'KeyV',{metaKey:false,altKey:true}),'browser-03 Alt+V intercepted');await tick();
    ws.sent=[];check(key(current.term.textarea,'KeyV'),'browser-03 Cmd+V retained');await tick();check(inputs().at(-1).text==='one\rtwo\rthree','browser-03 terminal shortcut uses paste API');
    current.term.select(0,0,1);
    check(key(current.term.textarea,'KeyC'),'browser-03 Cmd+C retained');
    check(key(current.term.textarea,'KeyC',{metaKey:false,ctrlKey:true,shiftKey:true}),'browser-03 Ctrl+Shift+C retained');
    let searched=[];current.search.findNext=query=>{searched.push(query);return true;};
    key(current.term.textarea,'KeyF');check(!field.hidden,'browser-04 query field visible');field.value='needle';
    field.dispatchEvent(new KeyboardEvent('keydown',{key:'Enter',bubbles:true,cancelable:true}));await tick();
    check(searched.join()==='needle','browser-04 Enter searches');
    key(current.term.textarea,'KeyF');document.querySelector('#dialog').close('cancel');await tick();
    check(searched.length===1,'browser-04 cancel does not search');
    ws.sent=[]; await write(current,'\x1b[?1;1S\x1b[?1;2S\x1b[?1;3;256S\x1b[?2;1S\x1b[c\x1b[6n');
    check(inputs().length===0,'browser-08 live graphics and device queries suppressed');
    const probes='\x1b[?1;1S\x1b[?2;1S';composition([{paneId:6,totalSeq:probes.length}]);
    const replayProbe=a.panes.get(6),originalWrite=replayProbe.term.write.bind(replayProbe.term);
    let complete;let parsed;const parsing=new Promise(resolve=>parsed=resolve);
    replayProbe.term.write=(data,callback)=>originalWrite(data,()=>{complete=callback;parsed();});
    const probeFrame=new Uint8Array(probes.length+4);new DataView(probeFrame.buffer).setUint32(0,6,true);probeFrame.set(new TextEncoder().encode(probes),4);
    ws.sent=[];ws.onmessage({data:probeFrame.buffer});await parsing;replayProbe.term.paste('parser reply');
    check(inputs().length===0&&replayProbe.replayParsing===1,'browser-08 real replay probes and delayed final callback emit no input');
    complete();replayProbe.term.paste('after replay');check(inputs().at(-1).text==='after replay','browser-08 input resumes after final parsing completion');
    const modes='\x1b[?1h\x1b[?2004h';composition([{paneId:7,totalSeq:modes.length}]);const restored=a.panes.get(7);
    const modeFrame=new Uint8Array(modes.length+4);new DataView(modeFrame.buffer).setUint32(0,7,true);modeFrame.set(new TextEncoder().encode(modes),4);ws.onmessage({data:modeFrame.buffer});
    await write(restored,'');check(restored.term.modes.applicationCursorKeysMode&&restored.term.modes.bracketedPasteMode,'replay restores real xterm cursor and bracketed paste mode properties');
    a.activate(7,true);ws.sent=[];restored.term.textarea.dispatchEvent(new KeyboardEvent('keydown',{key:'ArrowUp',code:'ArrowUp',keyCode:38,bubbles:true,cancelable:true}));restored.term.paste('one\ntwo');
    check(inputs().map(x=>x.text).join('')==='\x1bOA\x1b[200~one\rtwo\x1b[201~','fresh xterm replay generates application Up and bracketed paste bytes');
    composition([{paneId:3,totalSeq:3}]);const replay=a.panes.get(3), queued=[];
    replay.term.write=(data,callback)=>queued.push(callback);
    const frame=text=>{const data=new TextEncoder().encode(text),buffer=new Uint8Array(data.length+4);new DataView(buffer.buffer).setUint32(0,3,true);buffer.set(data,4);ws.onmessage({data:buffer.buffer});};
    frame('abcLIVE');ws.sent=[];replay.term.paste('reply');
    check(replay.replay===0&&replay.replayParsing===1&&inputs().length===0,'browser-08 final replay remains suppressed until parsing completes');
    queued.shift()();replay.term.paste('live');check(inputs().at(-1).text==='live'&&replay.pending===1,'browser-08 queued live output does not prolong replay');
    composition([{paneId:3,totalSeq:2}]);queued.shift()();check(a.panes.get(3).replay===2&&a.panes.get(3).replayParsing===0,'browser-08 old callbacks cannot affect replacement replay');
    const proto=a.WebglAddon.prototype, originalActivate=proto.activate, originalDispose=proto.dispose;
    let addon,disposals=0;proto.activate=function(term){addon=this;return originalActivate.call(this,term);};
    proto.dispose=function(){disposals++;return originalDispose.call(this);};
    composition([{paneId:4}]);const rendered=a.panes.get(4);check(!!addon._renderer&&disposals===0,'browser-07 real WebGL renderer initialized');addon._onContextLoss.fire();addon._onContextLoss.fire();
    await write(rendered,'fallback output');await tick();check(disposals===1&&rendered.root.querySelector('.xterm-rows')?.textContent.includes('fallback output'),'browser-07 permanent loss disposes once and fallback renders output');
    a.removePane(4);check(disposals===1,'browser-07 teardown does not double-dispose');
    proto.activate=function(){throw new Error('simulated WebGL failure');};
    const imageActivate=a.ImageAddon.prototype.activate;a.ImageAddon.prototype.activate=function(){throw new Error('simulated image failure');};
    composition([{paneId:5}]);await write(a.panes.get(5),'usable');check(a.panes.get(5).term.buffer.active.getLine(0).translateToString().includes('usable'),'browser-01/07 optional addon failures preserve terminal');
    proto.activate=originalActivate;proto.dispose=originalDispose;a.ImageAddon.prototype.activate=imageActivate;
    let rejected=false;const pending=a.request({type:'test'}).catch(()=>{rejected=true;});
    const firstConnect=a.connect();await pending;await firstConnect;const connecting=window.connections.at(-1);const oldOpen=connecting.onopen,oldMessage=connecting.onmessage,oldClose=connecting.onclose;
    await a.connect();const newest=window.connections.at(-1);oldOpen();oldMessage({data:JSON.stringify({type:'composition',workspaceId:'stale',panes:[]})});oldClose();
    check(rejected&&ws.closes===1&&connecting.closes===1&&newest.sent.length===0&&a.panes.has(5)&&document.querySelector('#connection').dataset.state==='offline','browser-06 replacement rejects requests, closes sockets and ignores stale callbacks');
    newest.readyState=1;newest.onopen();let settled=false;
    const req=a.request({type:'test'}).then(()=>{settled=true;});const id=JSON.parse(newest.sent.at(-1)).cid;
    oldMessage({data:JSON.stringify({type:'ok',cid:id})});await tick();check(!settled,'browser-06 stale response cannot settle current request');
    newest.onmessage({data:JSON.stringify({type:'ok',cid:id})});await req;
    const open=a.Terminal.prototype.open;a.Terminal.prototype.open=function(){throw new Error('simulated initialization failure');};
    let failed=false;const initialization=a.request({type:'create-pane'}).catch(()=>{failed=true;});const initId=JSON.parse(newest.sent.at(-1)).cid;
    newest.onmessage({data:JSON.stringify({type:'pane-added',workspaceId:'w1',paneId:9,cid:initId})});await initialization;a.Terminal.prototype.open=open;
    check(failed&&!a.panes.has(9)&&!document.querySelector('#pane-9')&&document.querySelector('#message').textContent.includes('initialization failure'),'browser-01 initialization failures are visible, cleaned up and reject request');
    const originalFetch=window.fetch, originalTimeout=window.setTimeout;
    const scheduled=[];
    window.setTimeout=(callback,delay)=>{scheduled.push({callback,delay});return 0;};
    newest.readyState=3;
    window.fetch=async()=>({status:200,type:'basic'});
    for(let i=0;i<8;i++) await a.recoverConnection(newest);
    check(scheduled.length===8&&scheduled.at(-1).delay===15000&&document.querySelector('#sign-in').hidden,'reconnect keeps retrying beyond five failures without claiming login expired');
    window.fetch=async()=>{throw new TypeError('offline');};
    await a.recoverConnection(newest);
    check(document.querySelector('#sign-in').hidden,'network failure does not show sign in');
    for(const response of [{status:401},{status:403},{status:0,type:'opaqueredirect'}]) {
      window.fetch=async()=>response;await a.recoverConnection(newest);
      check(!document.querySelector('#sign-in').hidden,`auth response ${response.status}/${response.type} offers sign in`);
    }
    let resolveProbe;window.fetch=input=>input==='/api/health'?new Promise(resolve=>resolveProbe=resolve):originalFetch(input);
    const staleProbe=a.recoverConnection(newest);const replacing=a.connect();const scheduledBefore=scheduled.filter(x=>x.delay===15000).length;
    resolveProbe({status:401});await staleProbe;await replacing;
    check(document.querySelector('#sign-in').hidden&&scheduled.filter(x=>x.delay===15000).length===scheduledBefore,'stale auth probe cannot change new connection or schedule retry');
    for(const [name,response,login] of [['expired login',{status:401},true],['redirect to login',{status:0,type:'opaqueredirect'},true],['server failure',{status:503,ok:false},false],['malformed token',{status:200,ok:true,json:async()=>({token:'bad token'})},false]]) {
      const count=window.connections.length,before=scheduled.length;window.fetch=async()=>response;await a.connect();
      check(window.connections.length===count&&scheduled.length===before+1&&document.querySelector('#sign-in').hidden===!login,`token ${name} opens no socket and ${login?'offers sign in':'retries'}`);
    }
    window.fetch=async()=>{throw new TypeError('offline');};const offlineCount=window.connections.length;await a.connect();
    check(window.connections.length===offlineCount&&document.querySelector('#sign-in').hidden,'token network failure opens no socket and retries');
    window.fetch=originalFetch;window.setTimeout=originalTimeout;await a.connect();
    composition([{paneId:10},{paneId:11}]);a.activate(11,true);
    composition([{paneId:10},{paneId:11}]);
    check(a.panes.get(11).root.classList.contains('active')&&a.panes.get(11).root.contains(document.activeElement),'reconnect composition preserves active terminal and keyboard focus');
    return checks;
  });
  await page.evaluate(() => {
    const ws=window.connections.at(-1);ws.readyState=1;ws.onopen();
    window.testApp.receive({type:'composition',workspaceId:'w1',panes:[{paneId:12}]});
    window.testApp.activate(12,true);ws.sent=[];
  });
  await page.keyboard.press('Shift+Enter');
  const shiftEnter = await page.evaluate(() => window.connections.at(-1).sent.filter(x=>x instanceof Uint8Array).map(x=>new TextDecoder().decode(x.subarray(4))).join(''));
  assert.equal(shiftEnter,'\x1b[13;2u','real Shift+Enter sends exactly one modified Enter, without a plain Enter');
  await page.evaluate(() => {
    const ws=window.connections.at(-1);
    const press=(target,code,extra={})=>{
      const event=new KeyboardEvent('keydown',{bubbles:true,cancelable:true,metaKey:true,code,...extra});
      target.dispatchEvent(event);return event.defaultPrevented;
    };
    const last=()=>JSON.parse(ws.sent.at(-1));
    const settle=()=>ws.onmessage({data:JSON.stringify({type:'ok',cid:last().cid})});
    for(const code of ['KeyW','KeyT']) {
      if(!press(document.body,code)||last().type!=='create-pane') throw new Error(`${code} must create from body focus`);
      settle();
    }
    if(!press(document.body,'KeyW',{shiftKey:true})||last().type!=='close-intent') throw new Error('app-wide close must retain close validation');
    settle();
    if(press(document.body,'KeyT',{metaKey:false,ctrlKey:true})) throw new Error('Ctrl+T must remain native');
    const field=document.querySelector('#dialog-input');
    if(press(field,'KeyT')) throw new Error('text fields must retain native shortcuts');
    const dialog=document.querySelector('#dialog');dialog.showModal();
    if(press(document.body,'KeyW')) throw new Error('dialogs must retain native shortcuts');
    dialog.close();
    window.testApp.removePane(12);
    if(!press(document.body,'KeyT')||last().type!=='create-pane') throw new Error('creation must work without a terminal');
    settle();
  });
  assert.deepEqual(errors,[]);
  for(const result of results) console.log(`PASS: ${result}`);
  console.log(`PASS: ${results.length} browser regression assertions; no page errors`);
} finally { await browser?.close(); await server.close(); }
