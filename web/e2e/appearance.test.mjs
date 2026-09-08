import { test } from 'node:test';
import assert from 'node:assert/strict';
import { defaults, parseAppearance, validFont, fontFamily, themes } from '../src/appearance.ts';

test('appearance defaults survive corrupt or missing saved preferences', () => {
  for(const value of [null,undefined,42,'oops',[],{}, {font:'url(https://evil.test)',size:999,theme:'evil'}, {font:'',size:NaN}, {size:14.5}]) {
    assert.deepEqual(parseAppearance(value),defaults);
  }
});
test('appearance validates bounds, trims names, and accepts only known themes', () => {
  for(const size of [8,14,32]) assert.deepEqual(parseAppearance({font:' DejaVu Sans Mono ',size,theme:'ayu-light'}),{font:'DejaVu Sans Mono',size,theme:'ayu-light'});
  for(const size of [-1,0,7,33,Infinity,'18']) assert.equal(parseAppearance({size}).size,14);
});
test('font names cannot inject CSS, HTML, declarations, or URLs', () => {
  for(const value of ['Hack Nerd Font Mono','JetBrains Mono','monospace','ＭＳ ゴシック']) assert.equal(validFont(value),true);
  for(const value of ['','   ','a'.repeat(101),'x; color:red','url(x)','"Hack"','x,y','<img src=x>','x\ny',null]) assert.equal(validFont(value),false);
  assert.equal(fontFamily('monospace'),'monospace');
  assert.equal(fontFamily('Hack Nerd Font Mono'),'"Hack Nerd Font Mono", "Hack Nerd Font Mono", monospace');
});
test('both themes explicitly define all 16 ANSI colors', () => {
  for(const theme of Object.values(themes)) {
    for(const color of ['black','red','green','yellow','blue','magenta','cyan','white']) {
      assert.match(theme[color],/^#[0-9a-f]{6}$/);
      assert.match(theme['bright'+color[0].toUpperCase()+color.slice(1)],/^#[0-9a-f]{6}$/);
    }
  }
  assert.equal(themes['kitty-dark'].background,'#101418');
  assert.equal(themes['ayu-light'].background,'#f8f9fa');
});
