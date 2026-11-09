// Run from the repository root: node docker/validate-debug.mjs IMAGE
import {execFileSync, spawnSync} from 'node:child_process';
import {mkdtempSync, writeFileSync, chmodSync, rmSync} from 'node:fs';
import {tmpdir} from 'node:os';
import {resolve, join} from 'node:path';
import {randomInt} from 'node:crypto';
import {request} from 'node:http';
import assert from 'node:assert/strict';
import {chromium} from '../web/node_modules/@playwright/test/index.mjs';

const image=process.argv[2];
assert.ok(image,'provide the built validation image');
const prefix=`term-relay-delivery-test-${process.pid}`;
const created=[];
const temp=mkdtempSync(join(tmpdir(),'term-relay-delivery-'));
chmodSync(temp,0o755);
const docker=(...args)=>{
  if(args[0]==='logs') {
    const result=spawnSync('docker',args,{encoding:'utf8',timeout:20000});
    assert.equal(result.status,0,result.stderr);
    return result.stdout+result.stderr;
  }
  return execFileSync('docker',args,{encoding:'utf8',timeout:20000}).trim();
};
const pause=ms=>new Promise(resolve=>setTimeout(resolve,ms));
async function until(fn,timeout=10000) {
  const start=Date.now();
  while(Date.now()-start<timeout){if(await fn())return;await pause(100);}
  throw new Error('timed out waiting for validation condition');
}
async function exited(name){await until(()=>docker('inspect','-f','{{.State.Running}}',name)==='false');return Number(docker('inspect','-f','{{.State.ExitCode}}',name));}
// Every WebSocket needs a session CSRF token, also in development mode.
async function handshake(url,origin,token) {
  if(token===undefined)token=(await (await fetch(`${url}/api/session`)).json()).token;
  return new Promise((resolve,reject)=>{
    const headers={Origin:origin,Connection:'Upgrade',Upgrade:'websocket','Sec-WebSocket-Version':'13','Sec-WebSocket-Key':'MDEyMzQ1Njc4OWFiY2RlZg=='};
    if(token)headers['Sec-WebSocket-Protocol']=`term-relay.v1, csrf.${token}`;
    const req=request(`${url}/ws`,{headers},res=>{res.resume();resolve(res.statusCode);});
    req.on('upgrade',(res,socket)=>{socket.destroy();resolve(res.statusCode);});
    req.on('error',reject);req.setTimeout(3000,()=>req.destroy(new Error('handshake timeout')));req.end();
  });
}
let browser;
try {
  // Observe the supervisor as a child so its process table survives its exit.
  // This distinguishes explicit reaping from the kernel destroying a namespace.
  for(const mode of ['fail-sessiond','fail-serve','term','stubborn']) {
    const name=`${prefix}-${mode}`;
    const args=['--mount',`type=bind,src=${resolve('docker/validation-child.sh')},dst=/usr/local/bin/term-relay,readonly`];
    if(mode.startsWith('fail-'))args.push('-e',`FAIL_CHILD=${mode.slice(5)}`);
    if(mode==='stubborn')args.push('-e','IGNORE_CHILD=serve');
    args.push('--entrypoint','/bin/sh');
    docker('run','-d','--name',name,...args,image,'-c',
      '/usr/local/bin/debug-entrypoint.sh & supervisor=$!; echo "$supervisor" > /tmp/supervisor; wait "$supervisor"; status=$?; echo "supervisor-status=$status"; ps -o pid,ppid,stat,args; exit "$status"');
    created.push(name);
    await until(()=>docker('logs',name).includes('serve ready')&&docker('logs',name).includes('sessiond ready'));
    const start=Date.now();
    if(!mode.startsWith('fail-'))docker('exec',name,'sh','-c','kill -TERM "$(cat /tmp/supervisor)"');
    const code=await exited(name),elapsed=Date.now()-start,logs=docker('logs',name);
    assert.equal(code,mode.startsWith('fail-')?7:143,logs);
    if(mode==='term')assert.ok(logs.includes('serve TERM')&&logs.includes('sessiond TERM'),logs);
    if(mode.startsWith('fail-'))assert.ok(logs.includes(`${mode==='fail-sessiond'?'serve':'sessiond'} TERM`),logs);
    const processTable=logs.split('supervisor-status=')[1];
    assert.ok(!/\bZ\b|\/bin\/sh \/usr\/local\/bin\/term-relay|^\s*\d+\s+\d+\s+\S+\s+sleep /m.test(processTable),logs);
    assert.ok(elapsed<(mode==='stubborn'?7500:2500),`${mode}: shutdown took ${elapsed}ms`);
    console.log(`PASS supervision ${mode}: exit=${code}, ${elapsed}ms, children reaped, no watchdog/sleep orphan`);
    docker('rm',name);created.splice(created.indexOf(name),1);
  }

  browser=await chromium.launch({headless:true});
  for(const identity of ['1000:1000',`${randomInt(20001,60000)}:${randomInt(20001,60000)}`]) {
    const name=`${prefix}-uid-${identity.split(':')[0]}`;
    const config=join(temp,`${name}.yaml`);
    writeFileSync(config,'# waiting for ephemeral port\n');
    // The arbitrary-UID identity must read this bind mount whatever the host umask.
    chmodSync(config,0o644);
    const args=['-p','127.0.0.1::8321','--mount',`type=bind,src=${config},dst=/etc/term-relay/debug.yaml,readonly`,'--entrypoint','/bin/sh'];
    if(identity!=='1000:1000')args.push('--user',identity);
    // Docker may choose a new ephemeral port on every start. A test-only gate
    // waits for the exact config, then execs the real entrypoint as PID 1.
    docker('create','--name',name,...args,image,'-c','until grep -q "^# ready" /etc/term-relay/debug.yaml; do sleep 0.1; done; exec /usr/local/bin/debug-entrypoint.sh');created.push(name);
    let url;
    const startImage=async()=>{
      writeFileSync(config,'# waiting for ephemeral port\n');
      docker('start',name);
      const port=docker('port',name,'8321/tcp').split(':').at(-1);
      url=`http://127.0.0.1:${port}`;
      writeFileSync(config,`listen: 0.0.0.0:8321\npublic_origin: ${url}\ndev_origins: [http://localhost:18321, http://127.0.0.1:18321, http://term-relay-debug.localhost:18321, http://term-relay-debug.localhost]\nsession_socket: /tmp/term-relay/sessiond.sock\n# ready\n`);
      await until(async()=>{try{return (await fetch(`${url}/api/health`)).ok;}catch{return false;}});
    };
    await startImage();
    for(const origin of [url,'http://localhost:18321','http://127.0.0.1:18321','http://term-relay-debug.localhost:18321','http://term-relay-debug.localhost'])assert.equal(await handshake(url,origin),101,origin);
    for(const origin of ['http://evil.test','https://localhost:18321','http://localhost:18322','null',['http://localhost:18321','http://evil.test']])assert.equal(await handshake(url,origin),403,String(origin));
    for(const token of ['','not-a-token'])assert.equal(await handshake(url,url,token),403,`token ${token||'missing'}`);
    console.log(`PASS ${identity}: direct/proxy exact origins upgrade to 101; arbitrary, wrong scheme/port, null, duplicate origins and missing or invalid CSRF tokens reject with 403`);
    assert.equal(docker('exec',name,'id','-u'),identity.split(':')[0]);
    assert.equal(docker('exec',name,'id','-g'),identity.split(':')[1]);
    const context=await browser.newContext({serviceWorkers:'block'});
    await context.addInitScript(()=>{const original=HTMLCanvasElement.prototype.getContext;HTMLCanvasElement.prototype.getContext=function(type,...args){return type==='webgl2'?null:original.call(this,type,...args);};});
    const page=await context.newPage();const errors=[];page.on('pageerror',e=>errors.push(String(e)));
    await page.goto(url);await page.locator('#connection[data-state="online"]').waitFor();
    await page.getByRole('button',{name:'Open terminal',exact:true}).click();await page.locator('.pane').waitFor();
    const input=page.locator('.xterm-helper-textarea').first();
    const command=async text=>{await input.focus();await page.keyboard.type(text);await page.keyboard.press('Enter');};
    const sees=text=>page.waitForFunction(text=>[...document.querySelectorAll('.xterm-rows')].some(el=>el.textContent.includes(text)),text);
    await command("printf 'runtime-write-ok\\n' > /var/lib/term-relay/terminal-write; printf 'terminal_%s\\n' ready");await sees('terminal_ready');
    assert.equal(docker('exec',name,'cat','/var/lib/term-relay/terminal-write'),'runtime-write-ok');
    await command("stty raw -echo; printf '\\033[?1h\\033[?2004hmode_ready'; dd bs=1 count=22 of=/var/lib/term-relay/mode-input 2>/dev/null; printf '\\033[?1l\\033[?2004l'; stty sane; printf 'mode_%s\\n' done");
    await sees('mode_ready');await page.reload();await sees('mode_ready');
    await input.focus();await page.keyboard.press('ArrowUp');
    await input.evaluate(field=>{const data=new DataTransfer();data.setData('text/plain','one\ntwo');field.dispatchEvent(new ClipboardEvent('paste',{clipboardData:data,bubbles:true,cancelable:true}));});
    await sees('mode_done');
    assert.equal(docker('exec',name,'sh','-c','od -An -tx1 /var/lib/term-relay/mode-input').replace(/\s/g,''),'1b4f411b5b3230307e6f6e650d74776f1b5b3230317e');
    const start=Date.now();docker('stop','-t','8',name);const shutdownMs=Date.now()-start;assert.ok(shutdownMs<2500);
    assert.equal(Number(docker('inspect','-f','{{.State.ExitCode}}',name)),143);
    await startImage();
    await page.goto(url);await page.locator('#connection[data-state="online"]').waitFor();await page.locator('.pane').waitFor();
    const state=JSON.parse(docker('exec',name,'cat','/var/lib/term-relay/recovery.json'));assert.ok(state.workspaces.some(w=>w.panes.length));
    await command("mkdir -p /var/lib/term-relay/recovered-folder; cd /var/lib/term-relay/recovered-folder; printf '\\033]133;D;0\\007'");
    await page.getByRole('tab',{name:'recovered-folder',exact:true}).waitFor();
    assert.deepEqual(errors,[]);
    console.log(`PASS real image ${identity}: endpoint, terminal write, recovery JSON, reconnect cursor/paste bytes, recovered live title, TERM shutdown ${shutdownMs}ms`);
    await context.close();
    assert.ok(!/permission denied|operation not permitted|EACCES/i.test(docker('logs',name)));
    // The real daemon and real web child each failing must end PID 1.
    for(const role of ['sessiond','serve']) {
      docker('exec',name,'sh','-c',`pid=$(ps -o pid,args | awk '$2 == "/usr/local/bin/term-relay" && $3 == "${role}" {print $1}'); test -n "$pid" && kill -KILL "$pid"`);
      assert.notEqual(await exited(name),0);
      console.log(`PASS real image ${identity}: ${role} failure terminates container`);
      if(role==='sessiond')await startImage();
    }
    docker('rm',name);created.splice(created.indexOf(name),1);
  }
} finally {
  await browser?.close();
  for(const name of created){try{console.error(`Cleanup ${name}:\n${docker('logs',name)}`);docker('rm','-f',name);}catch{}}
  rmSync(temp,{recursive:true,force:true});
}
