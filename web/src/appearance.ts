import type { ITheme } from '@xterm/xterm';

export interface Appearance { font: string; size: number; theme: 'kitty-dark' | 'ayu-light' }
export const appearanceKey = 'term-relay.appearance';
export const defaults: Appearance = {font:'Hack Nerd Font Mono',size:14,theme:'ayu-light'};
export function validFont(value: unknown): value is string {
  // A family name, never CSS, a URL, or a comma-separated declaration.
  return typeof value === 'string' && /^[\p{L}\p{N} _.-]{1,100}$/u.test(value) && value.trim().length > 0;
}
export function parseAppearance(value: unknown): Appearance {
  const saved = value && typeof value === 'object' ? value as Partial<Appearance> : {};
  return {
    font:validFont(saved.font) ? saved.font.trim() : defaults.font,
    size:typeof saved.size === 'number' && Number.isInteger(saved.size) && saved.size >= 8 && saved.size <= 32 ? saved.size : defaults.size,
    theme:saved.theme === 'ayu-light' || saved.theme === 'kitty-dark' ? saved.theme : defaults.theme,
  };
}
export function readAppearance(): Appearance {
  try { return parseAppearance(JSON.parse(localStorage.getItem(appearanceKey) || 'null')); }
  catch { return {...defaults}; }
}
export function fontFamily(font: string): string {
  return font === 'monospace' ? 'monospace' : `${JSON.stringify(font)}, "Hack Nerd Font Mono", monospace`;
}
export async function loadFonts(font: string) {
  // Load all four real faces before xterm measures its character grid.
  await Promise.allSettled(['400','700','italic 400','italic 700'].map(style =>
    document.fonts.load(`${style} 14px "Hack Nerd Font Mono"`)));
  if (font !== defaults.font) await document.fonts.load(`14px ${fontFamily(font)}`).catch(() => {});
}
export const themes: Record<Appearance['theme'], ITheme> = {
  // A Kitty dark theme, including its complete ANSI palette.
  'kitty-dark': {
    background:'#101418',foreground:'#e0e2e8',cursor:'#e0e2e8',cursorAccent:'#c2c7cf',
    selectionBackground:'#b9c8da',selectionForeground:'#243240',
    black:'#101418',red:'#d75a59',green:'#8ed88c',yellow:'#e0d99d',
    blue:'#4087bc',magenta:'#839fbc',cyan:'#9dcbfb',white:'#abb2bf',
    brightBlack:'#5c6370',brightRed:'#e57e7e',brightGreen:'#a2e5a0',brightYellow:'#efe9b3',
    brightBlue:'#a7d9ff',brightMagenta:'#3d8197',brightCyan:'#5c7ba3',brightWhite:'#ffffff',
  },
  // ayu-theme/vscode-ayu, ayu-light.json (444ef92911cb75c3933c8003e3a7c79b6b6c914f).
  // Use terminal.* colors; VS Code falls back to terminal foreground/background
  // for the cursor and editor.selectionBackground for selection (half when inactive).
  'ayu-light': {
    background:'#f8f9fa',foreground:'#5c6166',cursor:'#5c6166',cursorAccent:'#f8f9fa',
    selectionBackground:'#035bd626',selectionInactiveBackground:'#035bd613',
    black:'#000000',red:'#f06b6c',green:'#6cbf43',yellow:'#e7a100',
    blue:'#21a1e2',magenta:'#a176cb',cyan:'#4abc96',white:'#c7c7c7',
    brightBlack:'#686868',brightRed:'#f07171',brightGreen:'#86b300',brightYellow:'#eba400',
    brightBlue:'#22a4e6',brightMagenta:'#a37acc',brightCyan:'#4cbf99',brightWhite:'#d1d1d1',
  },
};
