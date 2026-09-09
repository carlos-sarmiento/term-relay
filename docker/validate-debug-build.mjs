// Builds the real image with a host dependency sentinel present, then inspects
// both build stages. Run from repo root: node docker/validate-debug-build.mjs IMAGE
import {execFileSync} from 'node:child_process';
import {writeFileSync, unlinkSync} from 'node:fs';
import assert from 'node:assert/strict';

const image=process.argv[2];assert.ok(image,'provide a disposable image tag');
const sentinel=`delivery-host-sentinel-${process.pid}`;
const path=`web/node_modules/${sentinel}`;
const stages=[];
const docker=(...args)=>execFileSync('docker',args,{stdio:'inherit'});
writeFileSync(path,'Host dependencies must not enter the build context.\n',{flag:'wx'});
try {
  docker('build','-f','Dockerfile.debug','-t',image,'.');
  for(const stage of ['web','build']) {
    const tag=`term-relay-delivery-${stage}-validation:${process.pid}`;stages.push(tag);
    docker('build','-f','Dockerfile.debug','--target',stage,'-t',tag,'.');
    const name=`term-relay-delivery-context-${stage}-${process.pid}`;
    try {
      docker('run','--name',name,'--entrypoint','sh',tag,'-ec',stage==='web'
        ? `test ! -e /src/web/node_modules/${sentinel}; test -f /src/web/node_modules/@xterm/xterm/package.json; test -f /src/web/dist/index.html`
        : 'test ! -e /src/web/node_modules; test ! -e /src/.git; test ! -e /src/bin; test -f /src/web/package-lock.json; test -f /src/web/dist/index.html');
    } finally {docker('rm','-f',name);}
    console.log(`PASS ${stage}: host sentinel/context exclusions and clean staged output`);
  }
} finally {
  unlinkSync(path);
  for(const tag of stages)docker('image','rm',tag);
}
