# margit brand kit

The logo is the **wordmark**. There's no separate symbol next to it.
The ring at the end of the `g` is a commit node on a branch line.
It is the only ring in the logo and the one motif in the brand.
The **icon** is that `g` on its own. Use it where the wordmark doesn't fit: avatars, favicons and app icons.

## What to keep

| Path | What it is |
|---|---|
| `source/build_logo.py` | **The master for the logo.** Every logo, icon, favicon and social file is generated from it. Edit its constants (stroke, radii, spacing, colours) and run it again. |
| `source/build_mascot.py` | The master for the mascot. It takes the brand colours from `build_logo.py`. |
| `svg/` | Vector masters, outlined (no fonts, no strokes). Import these into Figma, Illustrator or Inkscape. |
| `png/`, `favicon/` | Exports. You can regenerate them at any time. |

The letters are built from straight strokes and circular arcs at one stroke width with round ends, plus oval bowls for the `a` and `g`.
Where a bowl or arch meets a stem, its outer edge narrows on the stem side so the join stays open instead of filling in.
The proportions were measured from the original artwork: x-height, bowl shape, ring size and the angle of the g's tail.
Every outline is an exact line, circle or ellipse, with no approximated curves.
Each stroke is its own sub-path, and the overlapping sub-paths are filled with the nonzero rule.
After importing into Figma, select the path and use *Flatten* (or *Union*) if you want one merged outline.

Requirements for rebuilding: Python 3, `rsvg-convert` (librsvg) and Pillow.
Run `python3 source/build_logo.py`, then `python3 source/build_mascot.py`.

## Colours

| Name | Hex | Use | Contrast |
|---|---|---|---|
| Navy | `#152544` | Logo on light backgrounds | 15.2 : 1 on white |
| Light | `#EEF2F8` | Logo on dark backgrounds | 16.8 : 1 on `#0D1117` |
| Teal | `#2BA89C` | Accent: Margit's robe, highlights in docs | Not for text |

Navy on GitHub's dark canvas `#0D1117` is only 1.2 : 1.
Never put the navy files on a dark background. Use the `light` files there.

## Files

**Wordmark**: `svg/margit-wordmark-navy.svg` and `svg/margit-wordmark-light.svg`. PNGs are 64, 128, 256 and 512 px tall.
The clear space is built into the files: one stroke width (1/5 of the x-height) on every side.

**Icon (transparent)**: `svg/margit-icon-navy.svg` and `svg/margit-icon-light.svg`. PNGs run from 32 to 1024 px.

**Avatar (square tile)**: `svg/margit-avatar-navy.svg` (light g on navy) and `svg/margit-avatar-white.svg` (navy g on white). PNGs are 180, 256, 512 and 1024 px.
Upload `margit-avatar-navy-1024.png` as the GitHub org or repo avatar.
The glyph stays inside the circular crop.

**Favicon**: `favicon/favicon.svg` switches between navy and light with the browser's colour scheme.
There are also `favicon.ico` (16/32/48), `favicon-32.png`, `apple-touch-icon.png` (180) and `favicon-192.png` / `favicon-512.png` for web manifests.

**Social preview**: `png/social/margit-social-light.png` (dark background) and `-navy.png` (white background), both 1280 × 640.
Upload one under GitHub → *Settings* → *Social preview*.

**Mascot**: `svg/mascot/margit-mascot-navy.svg` (for light backgrounds) and `svg/mascot/margit-mascot-light.svg` (for dark backgrounds). Square canvas. PNGs are 64, 128, 256, 512 and 1024 px.

## Margit, the mascot

Margit is the project's character, not its logo.
Use her where some personality helps: the README hero, docs, error and empty pages, release notes, talks and stickers.
The wordmark stays the logo, and the g stays the avatar and favicon.

- **Two versions, like the wordmark.** She's filled (skin, grey hair, white lenses, teal robe) with a navy outline in both.
  On dark backgrounds the fills carry her shape and the navy outline reads as a dark keyline.
  The only difference is the hairpin, the one line drawn straight onto the background.
  It's navy with a white ring on light backgrounds, and light with an open ring on dark ones, matching the g in the light wordmark.
- **Shape:** her head is a circle and the canvas is square, so she fits avatars and square icons.
- **Hairpin:** a long, solid line ending in a ring, the same node as on the g's tail, which ties her to the logo.
- **Minimum size:** about 40 px. Below that, use the g icon.
- **Next to the wordmark,** use the lockup files rather than placing the two by hand (see below).
- **Use the matching version:** `navy` on light backgrounds, `light` on dark ones.
- **Don't recolour her** beyond the palette in `source/build_mascot.py`. Don't add a light outline for dark mode.

## Lockups (Margit + wordmark)

For the README header, a docs landing page, talk slides and stickers, use a lockup.
It's Margit and the wordmark in one file with fixed spacing and proportions.

| File | Use |
|---|---|
| `svg/lockup/margit-lockup-horizontal-{navy,light}.svg` | Margit to the left of the wordmark. Compact: README header, docs header, banners |
| `svg/lockup/margit-lockup-stacked-{navy,light}.svg` | Margit above the wordmark. Hero spots: docs landing page, slides, stickers |

PNGs are 160, 320 and 640 px tall.
Use the `navy` files on light backgrounds and the `light` files on dark ones.
The lockup is a presentation of the brand, not a replacement for the logo.
Wherever space is tight or a plain logo is expected, use the wordmark alone, and use the g for square icons.

## Minimum sizes

- Wordmark: 20 px tall on screen. Below that, use the icon.
- Icon: 16 px (favicon tile).
  The stand-alone g (icon, avatar, favicon) uses a slightly heavier ring than the wordmark (`RING_S_ICON` in the script), because it's mostly seen at 16–100 px.
  At 32 px and below the ring reads as a dot. That's expected.

## Don'ts

- Don't add a symbol or a second ring to the wordmark. Margit appears next to it, never inside it.
- Don't put the icon next to the wordmark. The `g` would appear twice.
- Don't recolour individual letters, stretch the logo, outline it or add a shadow.
- Don't set "margit" in a font as a stand-in for the logo. Use the files.

## README header

Copy this whole folder into the repo as `docs/brand/` and put this at the top of the top-level `README.md`, in place of the plain wordmark:

```html
<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/brand/svg/lockup/margit-lockup-horizontal-light.svg">
    <img alt="margit" src="docs/brand/svg/lockup/margit-lockup-horizontal-navy.svg" height="150">
  </picture>
</p>
```

To use the wordmark alone, swap in `svg/margit-wordmark-light.svg` and `svg/margit-wordmark-navy.svg`.
Don't put the image inside a `#` heading. GitHub draws a rule under headings, and the lockup doesn't need one.

## Website `<head>`

```html
<link rel="icon" href="/favicon.ico" sizes="48x48">
<link rel="icon" href="/favicon.svg" type="image/svg+xml">
<link rel="apple-touch-icon" href="/apple-touch-icon.png">
```

## Provenance

The original artwork was AI-generated. These files are a new vector construction with no traced pixels, but their shapes deliberately follow that artwork closely.
In the US and the EU, copyright requires human creative input, so how much of this logo is protectable by copyright is uncertain.
A trademark registration doesn't depend on who drew the mark. It protects the name and logo as identifiers for the project.
If ownership matters, ask an IP lawyer.
