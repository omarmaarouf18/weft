# weft brand spec

The approved weft logo (version C, 2026-12-13). This file is what implementers copy from.
Assets live next to this file in `docs/brand/`.

## The idea

In weaving, the weft is the thread that runs across and binds the lengthwise threads into one
cloth. The mark is a lowercase **w** whose three stems are the lengthwise threads. One orange
thread, the weft, runs across them: over the left stem, under the middle one, over the right one.
In the wordmark the thread does not stop at the w: it carries on, goes under the left stroke of the
`e` and comes out inside it as the `e`'s crossbar. Two colours, one idea.

## Assets

| File | Use |
| :--- | :--- |
| `mark.svg` | Full-colour mark on light backgrounds |
| `mark-dark.svg` | Full-colour mark on dark backgrounds |
| `mark-mono.svg` | One colour (`currentColor`): print, embossing, single-colour UI |
| `wordmark.svg` | The `weft` wordmark on light backgrounds (primary logo) |
| `wordmark-dark.svg` | The wordmark on dark backgrounds |
| `wordmark-mono.svg` | One-colour wordmark (`currentColor`) |
| `app-icon.svg` | App icon master, full bleed Ink tile (the OS applies its own mask) |
| `favicon.svg`, `favicon.ico` | Browser tab icon (rounded Ink tile), drawn for 16 px, see below |
| `social-preview.svg` | GitHub social preview source (1280x640) |
| `png/` | Raster exports: mark 128-512, wordmark 600 and 1200, app icon 180/192/512/1024, favicon 16/32/48, social preview 1280x640 |

All files are drawn from one geometry and need no font: the wordmark is custom monoline lettering.
The mark and wordmark are flattened paths (one navy path, one orange path), with no masks or
clips, so they render the same everywhere.

## Construction

Units below are the mark's grid. The mark's artboard is the square `-4 -8 80 80`; the glyph is 64
wide and 48 tall and centred on (36, 32).

- **Stroke weights.** Stems and wordmark letters: 8 units, round ends. The **thread: 6 units**,
  round ends. The thread is finer than the stems on purpose: it must not read as a strike-through bar.
- **Stems** at x = 12, 36, 60. The outer stems start at y = 12 (centre of the round cap); the middle
  one starts at y = 20 (it is shorter, which is what makes it a w).
- **Bowls:** two half circles of radius 12 centred on y = 40, so the bottom edge of the w sits on
  y = 56, the same as the `e`.
- **Thread:** it lies flat at y = 32 over each outer stem, which is also the line of the `e`'s
  crossbar, and dips 5 units under the middle stem (to y = 37). Between the outer stems
  `y = 34.5 - 2.5 * cos(2 * pi * (x - 12) / 48)`; outside them it is flat at y = 32. In the mark it
  runs from x = 7 to x = 65 (cap centres), 5 units past the outer stem centres.
- **Over/under:** wherever one thread passes under another, it stops 4 units short of it on each
  side; where it passes over a stem, the stem stops 4 units short of the thread on each side, with
  the cut following the thread's edge. Keep these gaps; they are the weave.
- **Wordmark:** the w above, then `e` (circle of radius 20), `f` and `t`, which share one crossbar on
  the x-height line (y = 12). `e`, `f` and `t` are the original letters shifted 8 units right, so the
  gap between the w and the `e` is 13 units. The wordmark's viewBox is `3 -12 187 72`.
- **The thread in the wordmark:** it continues at y = 32 past the right stem, stops 4 units short of
  the `e`'s left stroke, reappears 4 units after it, and runs to the `e`'s right wall, where it ends
  inside the ring. Inside the `e` it **is** the crossbar, so the `e` has no navy bar of its own.
  The sequence along the word is over, under, over, under. The `e` ring is otherwise unchanged
  (its right end starts at (120.97, 31) so the 8-unit round end is flush with the 6-unit thread).
- **The standalone mark** keeps the thread inside the w; it does not extend past it.
- **Favicon:** a dedicated drawing on a 16 px grid, not the mark scaled down. 2 px stems at x = 4, 8, 12
  (outer tops at y = 2, middle top at y = 5), two bowls of radius 2 on y = 11, a 2 px flat thread at
  y = 9 from x = 1 to 15 with 1 px gaps, on an Ink tile with corner radius 3.5. Every edge sits on a
  whole pixel, so 16, 32 and 48 px (whole multiples) are crisp. The wave is dropped here on purpose:
  below about 24 px the dip is smaller than a pixel.

## Usage

- **Primary logo:** the wordmark. Use the mark alone where space is square or small (avatars, app icon, favicon).
- **Never put the mark next to the wordmark.** The wordmark already starts with it.
- **Clear space:** at least one stroke width on all sides (8 units of the mark's grid).
- **Minimum size:** mark 16 px (use the favicon drawing at 16-24 px), wordmark 64 px wide.
- **Name:** always lowercase `weft`, also at the start of a sentence.

## Tokens

```text
ink         #0F1B2D   stems, wordmark, dark surfaces
thread      #E4572E   the weft thread on light backgrounds (3.7:1 on white)
cream       #F5F3EE   stems and wordmark on dark backgrounds (15.6:1 on ink)
threadLight #FF7A50   the weft thread on dark backgrounds (6.7:1 on ink)
```

Orange is for the thread only. Don't use it for body text on light backgrounds.

## Don'ts

- Don't rotate, mirror, stretch or re-letter the mark or the wordmark.
- Don't close the over/under gaps or turn the weave around (the thread goes over, under, over; in the
  wordmark, under again at the `e`).
- Don't flatten the wave into a straight bar at sizes where it is drawn, and don't make the thread
  as heavy as the stems.
- Don't colour the stems orange or the thread navy, and don't add colours outside the tokens.
- Don't add outlines, shadows, gradients, or place the logo on busy photos.

## In the README

```html
<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/brand/wordmark-dark.svg">
  <img src="docs/brand/wordmark.svg" alt="weft" height="72">
</picture>
```

## Changes from the first approved version

- Thread 8 -> 6 units and wavy (flat over the outer stems, dipping under the middle); gap 3 -> 4; thread
  line y = 30 -> 32 (the `e` crossbar line).
- w wider and rounder: stems 12/32/52 -> 12/36/60, bowl radius 10 -> 12. `e`, `f`, `t` shifted right by 8.
- Wordmark thread now runs into the `e` and becomes its crossbar.
- Mark artboard `0 0 64 64` -> `-4 -8 80 80`; wordmark viewBox `0 -12 182 72` -> `3 -12 187 72`.
- Favicon redrawn on a 16 px grid.
- Assets are flattened paths with no masks.
