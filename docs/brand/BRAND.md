# margit brand kit

The logo is the **wordmark**.
There's no separate symbol next to it.
The ring at the end of the `g` is a commit node on a branch line.
It is the only ring in the logo and the one motif in the brand.
The **icon** is that `g` on its own.
Use it where the wordmark doesn't fit: avatars, favicons and app icons.

## What to keep

| Path | What it is |
|---|---|
| `source/build_logo.py` | **The master.** Every file in this kit is generated from it. Edit its constants (stroke, radii, spacing, colours) and run it again. |
| `svg/` | Vector masters, outlined (no fonts, no strokes). Import these into Figma, Illustrator or Inkscape. |
| `png/`, `favicon/` | Exports. You can regenerate them at any time. |

The letters are built from straight strokes and circular arcs at one stroke width with round ends, plus oval bowls for the `a` and `g`.
Where a bowl or arch meets a stem, its outer edge narrows on the stem side so the join stays open instead of filling in.
The proportions were measured from the original artwork: x-height, bowl shape, ring size and the angle of the g's tail.
Every outline is an exact line, circle or ellipse, with no approximated curves.
Each stroke is its own sub-path, and the overlapping sub-paths are filled with the nonzero rule.
After importing into Figma, select the path and use *Flatten* (or *Union*) if you want one merged outline.

Requirements for rebuilding: Python 3, `rsvg-convert` (librsvg) and Pillow.

## Colours

| Name | Hex | Use | Contrast |
|---|---|---|---|
| Navy | `#152544` | Logo on light backgrounds | 15.2 : 1 on white |
| Light | `#EEF2F8` | Logo on dark backgrounds | 16.8 : 1 on `#0D1117` |

Navy on GitHub's dark canvas `#0D1117` is only 1.2 : 1.
Never put the navy files on a dark background.
Use the `light` files there.

## Files

**Wordmark**: `svg/margit-wordmark-navy.svg` and `svg/margit-wordmark-light.svg`.
PNGs are 64, 128, 256 and 512 px tall.
The clear space is built into the files: one stroke width (1/5 of the x-height) on every side.

**Icon (transparent)**: `svg/margit-icon-navy.svg` and `svg/margit-icon-light.svg`.
PNGs run from 32 to 1024 px.

**Avatar (square tile)**: `svg/margit-avatar-navy.svg` (light g on navy) and `svg/margit-avatar-white.svg` (navy g on white).
PNGs are 180, 256, 512 and 1024 px.
Upload `margit-avatar-navy-1024.png` as the GitHub org or repo avatar.
The glyph stays inside the circular crop.

**Favicon**: `favicon/favicon.svg` switches between navy and light with the browser's colour scheme.
There are also `favicon.ico` (16/32/48), `favicon-32.png`, `apple-touch-icon.png` (180) and `favicon-192.png` / `favicon-512.png` for web manifests.

**Social preview**: `png/social/margit-social-light.png` (dark background) and `-navy.png` (white background), both 1280 × 640.
Upload one under GitHub → *Settings* → *Social preview*.

## Minimum sizes

- Wordmark: 20 px tall on screen.
  Below that, use the icon.
- Icon: 16 px (favicon tile).
  The stand-alone g (icon, avatar, favicon) uses a slightly heavier ring than the wordmark (`RING_S_ICON` in the script), because it's mostly seen at 16–100 px.
  At 32 px and below the ring reads as a dot.
  That's expected.

## Don'ts

- Don't add a face, symbol or second ring.
- Don't put the icon next to the wordmark.
  The `g` would appear twice.
- Don't recolour individual letters, stretch the logo, outline it or add a shadow.
- Don't set "margit" in a font as a stand-in for the logo.
  Use the files.

## README header

Copy this whole folder into the repo as `docs/brand/` and add this to the top-level `README.md`:

```html
<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/brand/svg/margit-wordmark-light.svg">
    <img alt="margit" src="docs/brand/svg/margit-wordmark-navy.svg" width="280">
  </picture>
</p>
```

## Website `<head>`

```html
<link rel="icon" href="/favicon.ico" sizes="48x48">
<link rel="icon" href="/favicon.svg" type="image/svg+xml">
<link rel="apple-touch-icon" href="/apple-touch-icon.png">
```

## Provenance

The original artwork was AI-generated.
These files are a new vector construction with no traced pixels, but their shapes deliberately follow that artwork closely.
In the US and the EU, copyright requires human creative input, so how much of this logo is protectable by copyright is uncertain.
A trademark registration doesn't depend on who drew the mark.
It protects the name and logo as identifiers for the project.
If ownership matters, ask an IP lawyer.
