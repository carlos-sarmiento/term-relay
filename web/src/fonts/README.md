# Bundled terminal font

Hack Nerd Font **Mono**, Nerd Fonts v3.4.0 / Hack 3.003. The Mono variant keeps
Nerd Font icons inside terminal cells. All glyphs are retained in regular,
bold, italic, and bold-italic; these are losslessly compressed WOFF2 files,
not language or icon subsets. No runtime font CDN or installation is needed.

Sources: `https://github.com/ryanoasis/nerd-fonts/tree/v3.4.0/patched-fonts/Hack`.
Each face comes from `<Style>/HackNerdFontMono-<Style>.ttf`, converted with
FontTools 4.64.0 / Brotli 1.2.0:

```sh
python -m fontTools.ttLib.woff2 compress HackNerdFontMono-Regular.ttf -o HackNerdFontMono-Regular.woff2
```

The bundled Hack and Nerd Fonts licenses are also served from
`web/public/assets/licenses/` and included in binary release archives.

SHA256 of the bundled WOFF2 files:

```text
62a807af2b593a28df3dc0a5c92afbca74b7a4bf813efa636ec8da88473ce155  HackNerdFontMono-Regular.woff2
4493d5997789f5f169f328a8686a07aa4706a80aa107b31639cc122ddef0c39e  HackNerdFontMono-Bold.woff2
4bc1b60084ef47c093320c1d73635ae25990d97b12f85cb73f8075282f4981bd  HackNerdFontMono-Italic.woff2
a254da96598db436ad7d16b8cbf9aa74d240e23ef4be5016544ea3961a118cdb  HackNerdFontMono-BoldItalic.woff2
```
