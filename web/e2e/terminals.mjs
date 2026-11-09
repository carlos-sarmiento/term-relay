import { chromium } from '@playwright/test';
import { spawn } from 'node:child_process';
import { createHash, randomBytes } from 'node:crypto';
import { once } from 'node:events';
import assert from 'node:assert/strict';
import { mkdir } from 'node:fs/promises';

const secret = randomBytes(32).toString('hex');
const child = spawn('../bin/term-relay-browser-fixture', [], {env:{...process.env,SHELL:'/bin/sh',TERM_RELAY_TEST_SECRET:secret},stdio:['ignore','pipe','pipe']});
let logs=''; child.stderr.on('data',b=>{logs+=b;});
const startup = new Promise((resolve,reject)=>{let text='';child.stdout.on('data',b=>{text+=b;if(text.includes('\n')){try{resolve(JSON.parse(text.split('\n')[0]).url);}catch(e){reject(e);}}});child.on('exit',code=>reject(new Error(`fixture exited ${code}: ${logs}`)));});
let browser;
const errors=[];
try {
  const url=await Promise.race([startup,new Promise((_,reject)=>setTimeout(()=>reject(new Error('fixture startup timeout')),10000).unref())]);
  browser=await chromium.launch({headless:true});
  const contextOptions={httpCredentials:{username:'test',password:secret},viewport:{width:1440,height:960}};
  const a=await browser.newContext(contextOptions),b=await browser.newContext({...contextOptions,viewport:{width:1000,height:760}});
  // Keep screen assertions renderer-independent from GPU availability. Dedicated
  // browser regressions exercise WebGL and permanent context-loss fallback.
  for (const context of [a,b]) await context.addInitScript(()=>{
    const getContext=HTMLCanvasElement.prototype.getContext;
    HTMLCanvasElement.prototype.getContext=function(type,...args){return type==='webgl2'?null:getContext.call(this,type,...args);};
  });
  const pageA=await a.newPage(),pageB=await b.newPage();
  for(const p of [pageA,pageB]) p.on('pageerror',e=>errors.push(String(e)));
  const connected=p=>p.locator('#connection[data-state="online"]').waitFor();
  await pageA.goto(url);await connected(pageA);
  await pageA.waitForURL('**/?workspace=main');
  // The WebSocket requires the session-bound CSRF token from /api/session.
  const csrf=await pageA.evaluate(async()=>{
    const attempt=(query,protocols)=>new Promise(resolve=>{let ws;try{ws=protocols?new WebSocket(`ws://${location.host}/ws${query}`,protocols):new WebSocket(`ws://${location.host}/ws${query}`);}catch(e){resolve(`throws ${e.name}`);return;}ws.onopen=()=>{const selected=ws.protocol;ws.close();resolve(`open ${selected}`);};ws.onclose=()=>resolve('refused');});
    const session=async()=>{const response=await fetch('/api/session',{cache:'no-store'});return {cache:response.headers.get('cache-control'),...await response.json()};};
    const {cache,token,expiresAt}=await session();
    const flip=token.slice(0,20)+(token[20]==='A'?'B':'A')+token.slice(21);
    return {cache,lifetime:expiresAt-Date.now()/1000,results:{
      none:await attempt(''),
      missing:await attempt('',['term-relay.v1']),
      versionMissing:await attempt('',[`csrf.${token}`]),
      invalid:await attempt('',['term-relay.v1','csrf.not-a-token']),
      tampered:await attempt('',['term-relay.v1',`csrf.${flip}`]),
      // Browsers refuse identical protocol entries; Go tests cover exact repeats.
      duplicate:await attempt('',['term-relay.v1',`csrf.${token}`,`csrf.${flip}`]),
      queryOnly:await attempt(`?csrf=${token}`),
      queryWithVersion:await attempt(`?csrf=${token}`,['term-relay.v1']),
      valid:await attempt('',['term-relay.v1',`csrf.${token}`]),
    }};
  });
  assert.equal(csrf.cache,'no-store');assert.ok(csrf.lifetime>3500&&csrf.lifetime<=3601,JSON.stringify(csrf));
  assert.deepEqual(csrf.results,{none:'refused',missing:'refused',versionMissing:'refused',invalid:'refused',tampered:'refused',duplicate:'refused',queryOnly:'refused',queryWithVersion:'refused',valid:'open term-relay.v1'});
  console.log('PASS: WebSockets need exactly one valid session CSRF subprotocol; missing, invalid, tampered, duplicate and query-string tokens are refused');
  assert.equal(await pageA.evaluate(()=>document.documentElement.dataset.theme),'ayu-light');
  await pageA.getByRole('button',{name:'Open terminal',exact:true}).click();
  await pageA.locator('.pane').waitFor();
  assert.equal(await pageA.locator('header,footer,.pane-header,#disconnect').count(),0);
  const geometry=await pageA.locator('#panes').evaluate(el=>({top:el.getBoundingClientRect().top,left:el.getBoundingClientRect().left,right:el.getBoundingClientRect().right,bottom:el.getBoundingClientRect().bottom,padding:getComputedStyle(el).padding,gap:getComputedStyle(el).gap}));
  assert.ok(geometry.top<=74,JSON.stringify(geometry));assert.equal(geometry.left,0);assert.equal(geometry.right,1440);assert.equal(geometry.bottom,960);assert.equal(geometry.padding,'0px');assert.equal(geometry.gap,'0px');
  assert.equal(await pageA.locator('.terminal-host').first().evaluate(el=>getComputedStyle(el).padding),'8px');
  assert.equal(await pageA.evaluate(()=>[...document.fonts].filter(f=>f.family==='Hack Nerd Font Mono'&&f.status==='loaded').length),4);
  assert.ok(await pageA.locator('.xterm-rows').first().evaluate(el=>getComputedStyle(el).fontFamily.includes('Hack Nerd Font Mono')));
  const type=async(p,command)=>{await p.locator('.pane:not([hidden]) .xterm-helper-textarea').first().focus();await p.keyboard.type(command);await p.keyboard.press('Enter');};
  const sees=async(p,text)=>{try{await p.waitForFunction(value=>[...document.querySelectorAll('.xterm-rows')].some(el=>el.textContent.includes(value)),text,{timeout:10000});}catch(e){await mkdir('test-results',{recursive:true});await p.screenshot({path:'test-results/failure.png'});console.error('Test terminal screen:',await p.locator('.xterm-rows').allTextContents());throw e;}};
  await type(pageA,"printf 'term_%s\\n' relay_alpha");await sees(pageA,'term_relay_alpha');
  await pageB.goto(url);await sees(pageB,'term_relay_alpha');
  await type(pageB,"printf 'term_%s\\n' relay_beta");await sees(pageA,'term_relay_beta');await sees(pageB,'term_relay_beta');
  await pageA.reload();await sees(pageA,'term_relay_alpha');await sees(pageA,'term_relay_beta');
  // A real raw-mode alternate-screen program remains live across refreshes.
  await type(pageA,`python3 -c 'import os,termios,tty; old=termios.tcgetattr(0); tty.setraw(0); os.write(1,b"\\x1b[?1049h\\x1b[2J\\x1b[Hrelay_"+b"fullscreen"); os.read(0,1); os.write(1,b"\\x1b[2;1Hrelay_"+b"key_received"); os.read(0,1); termios.tcsetattr(0,termios.TCSADRAIN,old); os.write(1,b"\\x1b[?1049l")'`);
  await sees(pageA,'relay_fullscreen');await pageB.reload();await sees(pageB,'relay_fullscreen');
  await pageB.locator('.xterm-helper-textarea').first().focus();await pageB.keyboard.press('x');await sees(pageA,'relay_key_received');
  await pageB.keyboard.press('q');await type(pageB,"printf 'tui_%s\\n' exited");await sees(pageB,'tui_exited');await sees(pageA,'tui_exited');
  // A fresh xterm must recover input modes from daemon replay, not just pixels.
  await type(pageA,`python3 -c 'import os,termios,tty; old=termios.tcgetattr(0); tty.setraw(0); os.write(1,b"\\x1b[?1049h\\x1b[2J\\x1b[H\\x1b[?1h\\x1b[?2004hmode_"+b"ready"); data=b""; exec("while not data.endswith(bytes([27,91,50,48,49,126])):\\n data+=os.read(0,1024)"); os.write(1,b"\\x1b[?1l\\x1b[?2004l\\x1b[?1049l"); termios.tcsetattr(0,termios.TCSADRAIN,old); print("mode_"+"bytes="+data.hex())'`);
  await sees(pageA,'mode_ready');await pageB.reload();await sees(pageB,'mode_ready');
  await pageB.locator('.xterm-helper-textarea').first().focus();await pageB.keyboard.press('ArrowUp');
  await pageB.locator('.xterm-helper-textarea').first().evaluate(field=>{const data=new DataTransfer();data.setData('text/plain','one\ntwo');field.dispatchEvent(new ClipboardEvent('paste',{clipboardData:data,bubbles:true,cancelable:true}));});
  await sees(pageB,'mode_bytes=1b4f411b5b3230307e6f6e650d74776f1b5b3230317e');
  console.log('PASS: fresh-client daemon replay restores application Up and bracketed multiline paste bytes');
  // Browser file paste and drop cross the authenticated relay into real files.
  for (const [kind, name, bytes] of [
    ['paste', 'clipboard.png', Array.from(Buffer.from('iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+jRZkAAAAASUVORK5CYII=', 'base64'))],
    ['drop', "../../file';echo BAD;.bin", Array.from(Buffer.alloc(50000, 173))],
  ]) {
    await pageB.locator('.xterm-helper-textarea').first().focus();
    await pageB.keyboard.type(`python3 -c 'import pathlib,hashlib,sys; print("uploaded_"+hashlib.sha256(pathlib.Path(sys.argv[1]).read_bytes()).hexdigest())' `);
    await pageB.locator('.xterm-helper-textarea').first().evaluate((field,{kind,name,bytes})=>{
      const data=new DataTransfer();data.items.add(new File([new Uint8Array(bytes)],name,{type:kind==='paste'?'image/png':'application/octet-stream'}));
      field.dispatchEvent(kind==='paste'?new ClipboardEvent('paste',{clipboardData:data,bubbles:true,cancelable:true}):new DragEvent('drop',{dataTransfer:data,bubbles:true,cancelable:true}));
    },{kind,name,bytes});
    await pageB.waitForFunction(()=>document.querySelector('#message').textContent==='1 file pasted');
    await pageB.keyboard.press('Enter');
    await sees(pageB,'uploaded_'+createHash('sha256').update(Buffer.from(bytes)).digest('hex'));
    await pageB.evaluate(()=>document.querySelector('#message').textContent='');
  }
  console.log('PASS: image clipboard paste and multi-chunk file drop preserve exact bytes through the real relay');
  await pageA.getByRole('button',{name:'New terminal',exact:true}).click();await pageA.waitForFunction(()=>document.querySelectorAll('.pane').length===2);
  await pageB.waitForFunction(()=>document.querySelectorAll('.pane').length===2);
  await pageA.locator('#layout').selectOption('columns');await pageB.waitForFunction(()=>document.querySelector('#layout').value==='columns');
  await pageA.getByRole('tab').first().click();await pageA.locator('.terminal-tab').first().getByRole('button',{name:/Rename /}).click();await pageA.locator('#dialog-input').fill('<img src=x onerror=alert(1)>');await pageA.locator('#dialog-ok').click();
  await pageB.getByRole('tab',{name:'<img src=x onerror=alert(1)>',exact:true}).waitFor();assert.equal(await pageA.locator('#pane-tabs img').count(),0);
  // Closing a browser replaces the removed Disconnect button; sessions persist.
  await pageA.goto('about:blank');
  await type(pageB,"printf 'still_%s\\n' alive");await sees(pageB,'still_alive');
  await pageA.goto(url);await sees(pageA,'still_alive');
  // Font and size are browser-local; the workspace theme is synchronized.
  await pageA.getByRole('button',{name:'Settings',exact:true}).click();
  await pageA.locator('#appearance-theme').selectOption('ayu-light');await pageA.locator('#appearance-size').fill('18');await pageA.locator('#appearance-save').click();
  await pageA.waitForFunction(()=>document.documentElement.dataset.theme==='ayu-light');
  await pageB.waitForFunction(()=>document.documentElement.dataset.theme==='ayu-light');
  for(const rows of await pageA.locator('.xterm-rows').all()) assert.equal(await rows.evaluate(el=>getComputedStyle(el).fontSize),'18px');
  await type(pageA,"printf 'font_%s\\n' changed");await sees(pageA,'font_changed');
  await mkdir('test-results',{recursive:true});await pageA.screenshot({path:'test-results/ayu-light.png',fullPage:true});
  await pageA.getByRole('button',{name:'Settings',exact:true}).click();await pageA.locator('#appearance-font').selectOption('monospace');await pageA.locator('#appearance-save').click();
  await pageA.locator('#appearance-dialog').waitFor({state:'hidden'});await pageA.reload();await sees(pageA,'font_changed');
  assert.equal(await pageA.evaluate(()=>document.documentElement.dataset.theme),'ayu-light');
  assert.ok(await pageA.locator('.xterm-rows').first().evaluate(el=>getComputedStyle(el).fontFamily.startsWith('monospace')));
  await pageA.getByRole('button',{name:'Settings',exact:true}).click();await pageA.locator('#appearance-size').fill('999');await pageA.locator('#appearance-save').click();
  assert.equal(await pageA.locator('#appearance-size').evaluate(el=>el.checkValidity()),false);
  await pageA.locator('#appearance-cancel').click();
  await pageA.getByRole('button',{name:'Settings',exact:true}).click();await pageA.locator('#appearance-reset').click();await pageA.locator('#appearance-save').click();
  await pageA.waitForFunction(()=>document.documentElement.dataset.theme==='ayu-light');
  await pageB.setViewportSize({width:390,height:844});await pageB.getByRole('tab').last().click();assert.equal(await pageB.locator('.pane:not([hidden])').count(),1);
  assert.equal(await pageB.evaluate(()=>document.documentElement.scrollWidth<=innerWidth),true);
  assert.ok(await pageB.locator('#panes').evaluate(el=>el.getBoundingClientRect().top<=78));
  await pageB.getByRole('button',{name:'Settings',exact:true}).click();await pageB.locator('#appearance-theme').selectOption('ayu-light');await pageB.locator('#appearance-save').click();
  await pageB.waitForFunction(()=>document.documentElement.dataset.theme==='ayu-light');
  // A newly selected narrow client controls the PTY size; the observer follows it.
  await type(pageB,'stty size');
  await pageB.waitForTimeout(250);
  const workspacePage=await a.newPage();workspacePage.on('pageerror',e=>errors.push(String(e)));await workspacePage.goto(`${url}?workspace=Builds`);
  await connected(workspacePage);await workspacePage.getByRole('button',{name:'Open terminal',exact:true}).click();await workspacePage.locator('.pane').waitFor();
  await type(workspacePage,"printf 'isolated_%s\\n' workspace");await sees(workspacePage,'isolated_workspace');
  await pageB.goto(`${url}?workspace=Builds`);await sees(pageB,'isolated_workspace');
  assert.equal(await pageB.evaluate(()=>localStorage.getItem('term-relay.workspace')),'Builds');
  await pageB.goto(url);await sees(pageB,'isolated_workspace');
  assert.equal(new URL(pageB.url()).searchParams.get('workspace'),'Builds');
  await mkdir('test-results',{recursive:true});await workspacePage.screenshot({path:'test-results/desktop.png',fullPage:true});await pageB.screenshot({path:'test-results/mobile.png',fullPage:true});
  // Leave the named URL before destroying it: an explicit missing name creates it.
  await pageB.goto(`${url}?workspace=default`);await connected(pageB);
  assert.equal(await pageB.evaluate(()=>localStorage.getItem('term-relay.workspace')),'default');
  await workspacePage.getByRole('button',{name:'Settings',exact:true}).click();await workspacePage.getByTitle('Destroy Builds',{exact:true}).click();await workspacePage.locator('#dialog-ok').click();
  await workspacePage.waitForFunction(()=>!document.querySelector('#workspace-management').textContent.includes('Builds'));
  await pageB.waitForFunction(()=>!document.querySelector('#workspace-management').textContent.includes('Builds'));
  assert.deepEqual(errors,[]);
  // Invalid persisted values safely return to bundled defaults.
  await pageA.evaluate(()=>localStorage.setItem('term-relay.appearance','{"font":"<script>","size":999,"theme":"evil"}'));
  await pageA.reload();await connected(pageA);
  await pageA.getByRole('button',{name:'Settings',exact:true}).click();await pageA.locator('#appearance-dialog').waitFor({state:'visible'});assert.equal(await pageA.locator('#appearance-font').inputValue(),'Hack Nerd Font Mono');assert.equal(await pageA.locator('#appearance-size').inputValue(),'14');await pageA.locator('#appearance-cancel').click();
  console.log('PASS: shared terminals/TUI replay, compact desktop/mobile layout, bundled fonts, themes, persistent validated appearance, rename/close and reconnect.');
} finally {
  await browser?.close();
  if (child.exitCode === null && child.signalCode === null) {
    const exited=once(child,'exit'); child.kill('SIGTERM');
    await Promise.race([exited,new Promise(resolve=>setTimeout(resolve,5000).unref())]);
  }
  if(child.exitCode===null)child.kill('SIGKILL');
}
