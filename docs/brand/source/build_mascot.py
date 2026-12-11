#!/usr/bin/env python3
"""
Margit the mascot: a vector redraw of the character artwork.

Plain SVG shapes (circles, lines, a few curves) with round-capped strokes, so
the file stays editable in Figma, Illustrator or Inkscape. The head is a circle
and the canvas is square, so she fits avatars and square icons.

    python3 build_mascot.py        # writes ../svg/mascot and ../png/mascot

Coordinates are in the units of the original 334 x 332 px artwork.
"""
import math, subprocess, sys
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
from build_logo import NAVY, LIGHT   # brand colours

ROOT = Path(__file__).resolve().parent.parent

# ---------------------------------------------------------------- COLOURS ---
SKIN   = "#F5CBA7"
HAIR   = "#D5DBE4"
WHITE  = "#FFFFFF"
ACCENT = "#2BA89C"     # robe

# Two versions. Everything drawn against her own fills keeps the navy line in
# both; on dark backgrounds that reads as a keyline. Only the hairpin, which
# sits directly on the background, changes colour.
BASE = dict(line=NAVY, skin=SKIN, hair=HAIR, white=WHITE, robe=ACCENT)
PALETTES = {
    "navy":  dict(BASE, pin=NAVY,  pin_hole=WHITE),   # for light backgrounds
    "light": dict(BASE, pin=LIGHT, pin_hole="none"),  # for dark backgrounds: open ring, like the light g
}

# --------------------------------------------------------------- GEOMETRY ---
SW = 10.0                         # line weight
CX = 174.0                        # vertical centre line
HEAD = (CX, 158.0, 92.0)          # head circle: cx, cy, r (centre line)
BUN = (CX, 64.0, 41.0)            # bun circle, behind the head
EARS = (88.0, 181.0, 17.5)        # dx from centre, cy, r
LENS = (47.0, 167.5, 34.0)        # dx from centre, cy, r
BRIDGE_Y = 161.5
PUPIL = (42.0, 169.0, 9.5)        # dx from centre, cy, r
SMILE = (198.5, 23.0, 47.6)       # circle cy, r, half-angle from straight down
PIN_A = (97.0, 51.0)              # hairpin: free end
PIN_RING = (243.0, 36.0, 12.0, 6.0)   # ring at the other end: cx, cy, outer r, stroke
SHOULDER = (94.0, 272.0)          # dx from centre, y (centre line)
COLLAR_TOP = (46.0, 247.0)        # where the shoulders meet the neck: dx, y
BODY_BOTTOM = 316.0               # lowest point of the body outline
LAPEL = (50.0, 250.0, 14.0)       # lapel line: top dx, top y, bottom dx (on the hem)
NECK = (26.0, 255.0, 284.0)       # V neck: half-width at top, top y, tip y
HAIRLINE_PEAK = 92.0
CANVAS = 336.0                    # square canvas side (a little air around her)


def f(v):
    s = f"{v:.2f}".rstrip("0").rstrip(".")
    return "0" if s in ("-0", "") else s


def hem_y(x):
    """y of the body's bottom edge (a quadratic curve) at x."""
    x0, x2 = CX - SHOULDER[0], CX + SHOULDER[0]
    ctrl_y = 2 * BODY_BOTTOM - SHOULDER[1]
    t = (x - x0) / (x2 - x0)
    return (1 - t) ** 2 * SHOULDER[1] + 2 * t * (1 - t) * ctrl_y + t * t * SHOULDER[1]


def mascot_svg(p, title="Margit, the margit mascot", bg=None):
    hx, hy, hr = HEAD
    bx, by, br = BUN
    LINE = (f'stroke="{p["line"]}" stroke-width="{f(SW)}" '
            f'stroke-linecap="round" stroke-linejoin="round"')

    # square canvas around the figure (pin ring top to body bottom)
    top = min(PIN_RING[1] - PIN_RING[2], BUN[1] - BUN[2]) - SW / 2
    bottom = BODY_BOTTOM + SW / 2
    cy_v = (top + bottom) / 2
    vb = (CX - CANVAS / 2, cy_v - CANVAS / 2, CANVAS, CANVAS)
    o = [f'<svg xmlns="http://www.w3.org/2000/svg" viewBox="{" ".join(f(v) for v in vb)}" '
         f'role="img" aria-label="{title}">', f"<title>{title}</title>"]
    if bg:
        o.append(f'<rect x="{f(vb[0])}" y="{f(vb[1])}" width="{f(CANVAS)}" height="{f(CANVAS)}" fill="{bg}"/>')

    sl = (CX - SHOULDER[0], SHOULDER[1]); sr = (CX + SHOULDER[0], SHOULDER[1])
    ctrl_y = 2 * BODY_BOTTOM - SHOULDER[1]
    body = (f"M{f(sl[0])} {f(sl[1])} L{f(CX - COLLAR_TOP[0])} {f(COLLAR_TOP[1])} "
            f"L{f(CX + COLLAR_TOP[0])} {f(COLLAR_TOP[1])} L{f(sr[0])} {f(sr[1])} "
            f"Q{f(CX)} {f(ctrl_y)} {f(sl[0])} {f(sl[1])} Z")
    o.append(f'<defs><clipPath id="m-head"><circle cx="{f(hx)}" cy="{f(hy)}" r="{f(hr)}"/></clipPath>'
             f'<clipPath id="m-body"><path d="{body}"/></clipPath></defs>')

    # hairpin behind the bun, ending in a ring (the node from the g)
    rcx, rcy, rro, rrs = PIN_RING
    dx, dy = PIN_A[0] - rcx, PIN_A[1] - rcy
    L = math.hypot(dx, dy)
    ux, uy = dx / L, dy / L
    # The pin is the one line drawn straight onto the background, so it takes
    # the background's contrast colour: navy on light, light on dark.
    reach = (rro - rrs) + SW / 2        # pin's round cap stops at the ring's hole
    pin_end = (rcx + ux * reach, rcy + uy * reach)
    o.append(f'<line x1="{f(PIN_A[0])}" y1="{f(PIN_A[1])}" x2="{f(pin_end[0])}" y2="{f(pin_end[1])}" '
             f'stroke="{p["pin"]}" stroke-width="{f(SW)}" stroke-linecap="round"/>')
    o.append(f'<circle cx="{f(rcx)}" cy="{f(rcy)}" r="{f(rro - rrs / 2)}" fill="{p["pin_hole"]}" '
             f'stroke="{p["pin"]}" stroke-width="{f(rrs)}"/>')
    # bun
    o.append(f'<circle cx="{f(bx)}" cy="{f(by)}" r="{f(br)}" fill="{p["hair"]}" {LINE}/>')

    # body: robe, white shirt between the lapels, centre seam, neck
    o.append(f'<path d="{body}" fill="{p["robe"]}"/>')
    ltdx, lty, lbdx = LAPEL
    shirt = (f"M{f(CX - ltdx)} {f(lty)} L{f(CX + ltdx)} {f(lty)} "
             f"L{f(CX + lbdx)} {f(hem_y(CX + lbdx) + 20)} L{f(CX - lbdx)} {f(hem_y(CX - lbdx) + 20)} Z")
    o.append(f'<path d="{shirt}" fill="{p["white"]}" clip-path="url(#m-body)"/>')
    for s in (-1, 1):
        x1, x2 = CX + s * ltdx, CX + s * lbdx
        o.append(f'<line x1="{f(x1)}" y1="{f(lty)}" x2="{f(x2)}" y2="{f(hem_y(x2))}" {LINE}/>')
    nw, nt, ntip = NECK
    o.append(f'<line x1="{f(CX)}" y1="{f(ntip)}" x2="{f(CX)}" y2="{f(BODY_BOTTOM)}" {LINE}/>')
    o.append(f'<path d="M{f(CX - nw)} {f(nt - 10)} L{f(CX - nw)} {f(nt)} L{f(CX)} {f(ntip)} '
             f'L{f(CX + nw)} {f(nt)} L{f(CX + nw)} {f(nt - 10)} Z" fill="{p["skin"]}"/>')
    o.append(f'<path d="M{f(CX - nw)} {f(nt)} L{f(CX)} {f(ntip)} L{f(CX + nw)} {f(nt)}" fill="none" {LINE}/>')
    o.append(f'<path d="{body}" fill="none" {LINE}/>')

    # ears
    edx, ecy, er = EARS
    for s in (-1, 1):
        o.append(f'<circle cx="{f(CX + s * edx)}" cy="{f(ecy)}" r="{f(er)}" fill="{p["skin"]}" {LINE}/>')

    # face and hair
    o.append(f'<circle cx="{f(hx)}" cy="{f(hy)}" r="{f(hr)}" fill="{p["skin"]}"/>')
    left = [(hx - hr + 2, 150.0), (88.0, 140.0), (125.0, 133.0), (160.0, 122.0), (CX, HAIRLINE_PEAK)]
    right = [(2 * CX - x, y) for x, y in reversed(left)]
    hairline = (f"M{f(left[0][0])} {f(left[0][1])} L{f(left[1][0])} {f(left[1][1])} "
                f"C{f(left[2][0])} {f(left[2][1])} {f(left[3][0])} {f(left[3][1])} {f(left[4][0])} {f(left[4][1])} "
                f"C{f(right[1][0])} {f(right[1][1])} {f(right[2][0])} {f(right[2][1])} {f(right[3][0])} {f(right[3][1])} "
                f"L{f(right[4][0])} {f(right[4][1])}")
    hair = hairline + f" L{f(hx + hr + 10)} 150 L{f(hx + hr + 10)} 40 L{f(hx - hr - 10)} 40 L{f(hx - hr - 10)} 150 Z"
    o.append(f'<path d="{hair}" fill="{p["hair"]}" clip-path="url(#m-head)"/>')
    o.append(f'<path d="{hairline}" fill="none" {LINE} clip-path="url(#m-head)"/>')

    # glasses
    ldx, ly, lr = LENS
    o.append(f'<line x1="{f(CX - ldx + lr)}" y1="{f(BRIDGE_Y)}" x2="{f(CX + ldx - lr)}" y2="{f(BRIDGE_Y)}" {LINE}/>')
    for s in (-1, 1):
        o.append(f'<circle cx="{f(CX + s * ldx)}" cy="{f(ly)}" r="{f(lr)}" fill="{p["white"]}" {LINE}/>')
    pdx, py, pr = PUPIL
    for s in (-1, 1):
        o.append(f'<circle cx="{f(CX + s * pdx)}" cy="{f(py)}" r="{f(pr)}" fill="{p["line"]}"/>')

    # smile
    scy, sr_, sa = SMILE
    a0, a1 = math.radians(90 + sa), math.radians(90 - sa)
    s0 = (CX + sr_ * math.cos(a0), scy + sr_ * math.sin(a0))
    s1 = (CX + sr_ * math.cos(a1), scy + sr_ * math.sin(a1))
    o.append(f'<path d="M{f(s0[0])} {f(s0[1])} A{f(sr_)} {f(sr_)} 0 0 0 {f(s1[0])} {f(s1[1])}" fill="none" {LINE}/>')

    # head outline last, over the hair and the lens edges
    o.append(f'<circle cx="{f(hx)}" cy="{f(hy)}" r="{f(hr)}" fill="none" {LINE}/>')
    o.append("</svg>")
    return "\n".join(o) + "\n"


def main():
    sv, pn = ROOT / "svg" / "mascot", ROOT / "png" / "mascot"
    for d in (sv, pn):
        d.mkdir(parents=True, exist_ok=True)
        for old in d.glob("*"):
            old.unlink()
    for key, p in PALETTES.items():
        path = sv / f"margit-mascot-{key}.svg"
        path.write_text(mascot_svg(p))
        for s in (64, 128, 256, 512, 1024):
            subprocess.run(["rsvg-convert", "-w", str(s), "-h", str(s), "-o",
                            str(pn / f"margit-mascot-{key}-{s}.png"), str(path)], check=True)
    print("built mascot")


if __name__ == "__main__":
    main()


# ----------------------------------------------------------------- LOCKUP ---
# Margit + wordmark in one file, for the README header, docs and stickers.
# Units are the wordmark's (x-height = 100).
LOCKUP_MASCOT_H = 260.0      # mascot height in the side-by-side lockup
LOCKUP_STACK_H = 300.0       # mascot height in the stacked lockup
LOCKUP_GAP = 50.0            # mascot to wordmark (side by side)
LOCKUP_STACK_GAP = 36.0      # mascot to wordmark (stacked)
LOCKUP_PAD = 20.0            # clear space inside the file

# the mascot's ink box in its own coordinates (ears, bun, body)
M_BOX = (CX - EARS[0] - EARS[2] - SW / 2, BUN[1] - BUN[2] - SW / 2,
         2 * (EARS[0] + EARS[2] + SW / 2), BODY_BOTTOM + SW / 2 - (BUN[1] - BUN[2] - SW / 2))
HEAD_FRAC = (HEAD[1] - M_BOX[1]) / M_BOX[3]   # where the head's centre sits, top to bottom


def _mascot_inner(p):
    s = mascot_svg(p)
    lines = s.strip().split("\n")
    return "\n".join(l for l in lines[1:-1] if not l.startswith("<title>"))


def lockup_svg(key, layout):
    import build_logo as B
    word = B.wordmark()
    wx0, wy0, wx1, wy1 = B.bbox(word)
    p = PALETTES[key]
    colour = B.NAVY if key == "navy" else B.LIGHT
    if layout == "horizontal":
        mh = LOCKUP_MASCOT_H
        mw = M_BOX[2] * mh / M_BOX[3]
        my = -B.X / 2 - HEAD_FRAC * mh            # head centre on the middle of the x-height
        mx = 0.0
        tx = mx + mw + LOCKUP_GAP - wx0
        ty = 0.0
    else:
        mh = LOCKUP_STACK_H
        mw = M_BOX[2] * mh / M_BOX[3]
        wcx = (wx0 + wx1) / 2
        mx, my = wcx - mw / 2, wy0 - LOCKUP_STACK_GAP - mh
        tx, ty = 0.0, 0.0
    x0 = min(mx, wx0 + tx) - LOCKUP_PAD
    y0 = min(my, wy0 + ty) - LOCKUP_PAD
    x1 = max(mx + mw, wx1 + tx) + LOCKUP_PAD
    y1 = max(my + mh, wy1 + ty) + LOCKUP_PAD
    d = "".join(q.d() for q in word)
    vb = M_BOX
    return (f'<svg xmlns="http://www.w3.org/2000/svg" viewBox="{f(x0)} {f(y0)} {f(x1 - x0)} {f(y1 - y0)}" '
            f'role="img" aria-label="margit">\n<title>margit</title>\n'
            f'<svg x="{f(mx)}" y="{f(my)}" width="{f(mw)}" height="{f(mh)}" '
            f'viewBox="{" ".join(f(v) for v in vb)}">\n{_mascot_inner(p)}\n</svg>\n'
            f'<path transform="translate({f(tx)} {f(ty)})" fill="{colour}" d="{d}"/>\n</svg>\n')


def build_lockups():
    sv, pn = ROOT / "svg" / "lockup", ROOT / "png" / "lockup"
    for d in (sv, pn):
        d.mkdir(parents=True, exist_ok=True)
    for key in PALETTES:
        for layout in ("horizontal", "stacked"):
            path = sv / f"margit-lockup-{layout}-{key}.svg"
            path.write_text(lockup_svg(key, layout))
            for h in (160, 320, 640):
                subprocess.run(["rsvg-convert", "-h", str(h), "-o",
                                str(pn / f"margit-lockup-{layout}-{key}-{h}h.png"), str(path)], check=True)
    print("built lockups")


if __name__ == "__main__":
    build_lockups()
