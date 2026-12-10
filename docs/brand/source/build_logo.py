#!/usr/bin/env python3
"""
margit logo generator, the source of truth for every logo asset.

The wordmark is a monoline construction: every letter is made of straight
strokes and circular arcs with one stroke width and round caps. Because the
offset of a line or a circular arc is again a line or an arc, the outlines
below are exact (no curve approximation), so the SVGs are clean vectors that
import into Figma, Illustrator, Inkscape, etc. without strokes.

Edit the constants in GEOMETRY / SPACING / COLOURS, then run:

    python3 build_logo.py            # writes ../svg, ../png, ../favicon

Requires: rsvg-convert (librsvg) and Pillow for the PNG/ICO exports.
"""
import math, os, subprocess, sys, tempfile
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent

# --------------------------------------------------------------- GEOMETRY ---
# Units: x-height = 100. Values were measured from the original artwork
# (x-height 223 px there, so 1 unit = 2.23 px of the original).
X  = 100.0      # x-height (baseline to top of 'm')
S  = 20.0       # stroke width of the letters
H  = S / 2      # half stroke
R  = 29.5       # centre-line radius of the m arches
OVER = 1.0      # overshoot of round bowls above x-height and below baseline
BOWL_RX = 46.4  # outer half-width of the a/g bowl (a true oval, not a stadium)
ASC = 123.0     # height of 't' (outer)
DOT_GAP = 15.0  # gap between the 'i' stem and its dot

# g tail and commit-node ring
TAIL_RHO = 33.0   # centre-line radius of the turn from the stem into the tail
TAIL_LOW = 29.0   # lowest point of the tail centre line, below the baseline
RING_C = (17.0, 23.3)  # ring centre (from the g's left edge, below baseline)
RING_OUT = 15.7   # ring outer radius
RING_S = 8.2      # ring stroke (about 0.4 x the letter stroke, as in the original)
FILLET = 5.0      # radius of the small flare where the tail meets the ring
RING_S_ICON = 10.5   # sturdier ring for the stand-alone g (icon, avatar, favicon),
                     # which is mostly seen at 16-100 px

# Joins: where a bowl or arch meets a stem, its outer edge narrows on the stem
# side so the join sits lower and stays open, as in the original artwork.
TRAP_TOP = -85.0      # height where a bowl or arch meets its stem (top joins);
                      # the bottom joins of a and g mirror it around mid x-height

# --------------------------------------------------------------- COLOURS ---
NAVY  = "#152544"   # primary, on light backgrounds (sampled from the original)
LIGHT = "#EEF2F8"   # primary, on dark backgrounds
BG_LIGHT = "#FFFFFF"
BG_DARK  = "#0D1117"   # GitHub dark canvas

# --------------------------------------------------------------- PATH KIT ---
def pt(c, r, a, ry=None):
    t = math.radians(a)
    return (c[0] + r * math.cos(t), c[1] + (r if ry is None else ry) * math.sin(t))

def f(v):
    s = f"{v:.3f}".rstrip("0").rstrip(".")
    return "0" if s in ("-0", "") else s

class Path_:
    """Closed path of ('L', p0, p1) and ('A', centre, r, a0, a1[, ry]) segments.
    Arcs are circular, or elliptical (axis-aligned) when ry is given; angles are
    parametric degrees in SVG (y-down) coordinates."""
    def __init__(self, segs):
        self.segs = [s if s[0] == "L" or len(s) == 6 else s + (s[2],) for s in segs]
    def start(self, s):
        return s[1] if s[0] == "L" else pt(s[1], s[2], s[3], s[5])
    def end(self, s):
        return s[2] if s[0] == "L" else pt(s[1], s[2], s[4], s[5])
    def reversed(self):
        out = []
        for s in reversed(self.segs):
            out.append(("L", s[2], s[1]) if s[0] == "L" else ("A", s[1], s[2], s[4], s[3], s[5]))
        return Path_(out)
    def sample(self):
        pts = []
        for s in self.segs:
            if s[0] == "L":
                pts.append(s[1])
            else:
                n = max(2, int(abs(s[4] - s[3]) / 3))
                for i in range(n):
                    pts.append(pt(s[1], s[2], s[3] + (s[4] - s[3]) * i / n, s[5]))
        return pts
    def area(self):
        p = self.sample()
        return sum(p[i][0] * p[(i + 1) % len(p)][1] - p[(i + 1) % len(p)][0] * p[i][1]
                   for i in range(len(p))) / 2
    def d(self):
        out = []
        p0 = self.start(self.segs[0])
        out.append(f"M{f(p0[0])} {f(p0[1])}")
        for s in self.segs:
            if s[0] == "L":
                out.append(f"L{f(s[2][0])} {f(s[2][1])}")
            else:
                c, r, a0, a1, ry = s[1:]
                # split arcs > 180 so large-arc flags are never ambiguous
                n = max(1, math.ceil(abs(a1 - a0) / 179.0))
                for i in range(1, n + 1):
                    a = a0 + (a1 - a0) * i / n
                    e = pt(c, r, a, ry)
                    sweep = 1 if a1 > a0 else 0
                    out.append(f"A{f(r)} {f(ry)} 0 0 {sweep} {f(e[0])} {f(e[1])}")
        out.append("Z")
        return "".join(out)
    def bbox(self):
        p = self.sample()
        # include arc extremes reasonably: sampling every 3 deg is fine for bbox
        xs = [q[0] for q in p]; ys = [q[1] for q in p]
        return min(xs), min(ys), max(xs), max(ys)

def positive(p):
    return p if p.area() > 0 else p.reversed()

def line(P, Q, h=H):
    phi = math.degrees(math.atan2(Q[1] - P[1], Q[0] - P[0]))
    a, b = phi - 90, phi + 90
    return positive(Path_([
        ("L", pt(P, h, a), pt(Q, h, a)),
        ("A", Q, h, a, b),
        ("L", pt(Q, h, b), pt(P, h, b)),
        ("A", P, h, b, b + 180),
    ]))

def arc(c, r, a0, a1, h=H):
    sgn = 1 if a1 > a0 else -1
    return positive(Path_([
        ("A", c, r + h, a0, a1),
        ("A", pt(c, r, a1), h, a1, a1 + 180 * sgn),
        ("A", c, r - h, a1, a0),
        ("A", pt(c, r, a0), h, a0 + 180 * sgn, a0 + 360 * sgn),
    ]))

def disc(c, r):
    return positive(Path_([("A", c, r, 0, 360)]))

def ring(c, r_out, stroke):
    outer = disc(c, r_out)
    inner = disc(c, r_out - stroke).reversed()   # opposite winding -> hole under nonzero
    return [outer, inner]

def oval(c, rx, ry):
    return positive(Path_([("A", c, rx, 0, 360, ry)]))

def bowl(cx, cy, rx, ry, s=S):
    """Oval bowl: outer ellipse minus a counter ellipse inset by one stroke."""
    return [oval((cx, cy), rx, ry), oval((cx, cy), rx - s, ry - s).reversed()]

def fillet(rc, r_ring, stroke, u, side, reach, h=H, f=FILLET):
    """Small concave flare between the ring (centre rc, outer radius r_ring) and
    one edge of a straight stroke whose centre line runs through rc along u."""
    n = (-u[1] * side, u[0] * side)
    d_ax = math.sqrt((r_ring + f) ** 2 - (h + f) ** 2)
    F  = (rc[0] + u[0] * d_ax + n[0] * (h + f), rc[1] + u[1] * d_ax + n[1] * (h + f))
    k  = r_ring / (r_ring + f)
    T1 = (rc[0] + (F[0] - rc[0]) * k, rc[1] + (F[1] - rc[1]) * k)
    T2 = (rc[0] + u[0] * d_ax + n[0] * h, rc[1] + u[1] * d_ax + n[1] * h)
    ax = max(d_ax, reach)   # run along the stroke edge until the tail's straight part
    T3 = (rc[0] + u[0] * ax + n[0] * h, rc[1] + u[1] * ax + n[1] * h)
    P  = (rc[0] + u[0] * ax, rc[1] + u[1] * ax)
    km = (r_ring - stroke / 2) / (r_ring + f)
    Q  = (rc[0] + (F[0] - rc[0]) * km, rc[1] + (F[1] - rc[1]) * km)
    a1 = math.degrees(math.atan2(T1[1] - F[1], T1[0] - F[0]))
    a2 = math.degrees(math.atan2(T2[1] - F[1], T2[0] - F[0]))
    while a2 - a1 > 180: a2 -= 360
    while a1 - a2 > 180: a2 += 360
    return positive(Path_([("A", F, f, a1, a2), ("L", T2, T3), ("L", T3, P),
                           ("L", P, Q), ("L", Q, T1)]))


def arch(c, r, a_end, stem_x, cap=True, h=H, join_y=None):
    """Arch stroke growing out of a stem at stem_x. Its outer edge is a narrower
    ellipse on the stem side, so it meets the stem lower (at join_y) and the
    stroke thins into the join instead of filling it in."""
    join_y = TRAP_TOP if join_y is None else join_y
    ro, ri = r + h, r - h
    st = (join_y - c[1]) / ro                       # sin t at the join
    rx_l = (c[0] - (stem_x + h)) / math.sqrt(1 - st * st)
    segs = [("A", c, rx_l, 180, 270, ro), ("A", c, ro, 270, a_end)]
    if cap:
        segs.append(("A", pt(c, r, a_end), h, a_end, a_end + 180))
    else:
        segs.append(("L", pt(c, ro, a_end), pt(c, ri, a_end)))
    segs += [("A", c, ri, a_end, 180), ("L", pt(c, ri, 180), (c[0] - rx_l, c[1]))]
    return positive(Path_(segs))

def trapped_bowl(cx, cy, rx, ry, stem_x, s=S, h=H):
    """Oval bowl joined to a stem on its right. The right half of the outer edge
    is a narrower ellipse that meets the stem at TRAP_TOP / TRAP_BOT, which thins
    the joins the way the original artwork does."""
    st = (TRAP_TOP - cy) / ry
    rx_r = (stem_x - h - cx) / math.sqrt(1 - st * st)
    outer = Path_([("A", (cx, cy), rx, 90, 270, ry), ("A", (cx, cy), rx_r, 270, 450, ry)])
    return [positive(outer), oval((cx, cy), rx - s, ry - s).reversed()]

# ----------------------------------------------------------------- GLYPHS ---
# Each glyph has its left outer edge at x=0 and the baseline at y=0
# (y grows downward, so the x-height is at y=-X).

TOP = -X + H          # centre line of strokes that touch the x-height
BOT = -H              # centre line of strokes that touch the baseline
STEM_X = 2 * BOWL_RX - H   # a/g stem centre: its right edge = the bowl's right edge

def g_m():
    x0 = H; d = 2 * R; yc = TOP + R
    p = [line((x0, BOT), (x0, TOP))]
    for k in range(2):
        xs = x0 + k * d
        a_ = arch((xs + R, yc), R, 360, xs, cap=False) if k == 0 else arc((xs + R, yc), R, 180, 360)
        p += [a_, line((xs + d, yc), (xs + d, BOT))]
    return p

def g_a():
    return (trapped_bowl(BOWL_RX, -X / 2, BOWL_RX, X / 2 + OVER, STEM_X)
            + [line((STEM_X, TOP), (STEM_X, BOT))])

def g_r():
    x0, rr, end = H, 31.0, 288
    c = (x0 + rr, TOP + rr)
    return [line((x0, BOT), (x0, TOP)), arch(c, rr, end, x0)]

def g_g(ring_s=RING_S):
    p = trapped_bowl(BOWL_RX, -X / 2, BOWL_RX, X / 2 + OVER, STEM_X)
    tc = (STEM_X - TAIL_RHO, TAIL_LOW - TAIL_RHO)          # centre of the turn
    p += [line((STEM_X, TOP), (STEM_X, tc[1]))]
    rc = RING_C
    # the tail leaves the turn on the tangent that points at the ring centre,
    # so it rises slightly (about 11 degrees) into the ring
    dx, dy = rc[0] - tc[0], rc[1] - tc[1]
    theta = math.degrees(math.atan2(dy, dx) - math.acos(TAIL_RHO / math.hypot(dx, dy)))
    p += [arc(tc, TAIL_RHO, 0, theta)]
    E = pt(tc, TAIL_RHO, theta)
    L_ = math.hypot(E[0] - rc[0], E[1] - rc[1])
    u = ((E[0] - rc[0]) / L_, (E[1] - rc[1]) / L_)
    reach = RING_OUT - ring_s + H        # tail cap ends exactly at the hole's edge
    p += [line(E, (rc[0] + u[0] * reach, rc[1] + u[1] * reach))]
    p += ring(rc, RING_OUT, ring_s)
    p += [fillet(rc, RING_OUT, ring_s, u, +1, reach), fillet(rc, RING_OUT, ring_s, u, -1, reach)]
    return p

def g_i():
    x0, dot_r = H, H + 2
    return [line((x0, BOT), (x0, TOP)), disc((x0, -X - DOT_GAP - dot_r), dot_r)]

def g_t():
    x0, rho, end = 27.0, 21.0, 78
    c = (x0 + rho, BOT - rho)
    return [line((x0, -ASC + H), (x0, c[1])),
            arc(c, rho, 180, end),
            line((x0 - 27 + H, TOP), (x0 + 33 - H, TOP))]

# ---------------------------------------------------------------- SPACING ---
# Gap (outer edge to outer edge) after each letter, from the original artwork.
GLYPHS  = [("m", g_m), ("a", g_a), ("r", g_r), ("g", g_g), ("i", g_i), ("t", g_t)]
SPACING = {"m": 18.4, "a": 23.3, "r": 5.8, "g": 23.3, "i": 14.3}

def wordmark():
    paths, x = [], 0.0
    for name, fn in GLYPHS:
        ps = fn()
        adv = bbox(ps)[2]          # right outer edge; left edge is x=0 by construction
        paths += [shift(p, x, 0) for p in ps]
        x += adv + SPACING.get(name, 0)
    return paths

def shift(p, dx, dy):
    segs = []
    for s in p.segs:
        if s[0] == "L":
            segs.append(("L", (s[1][0] + dx, s[1][1] + dy), (s[2][0] + dx, s[2][1] + dy)))
        else:
            segs.append(("A", (s[1][0] + dx, s[1][1] + dy), s[2], s[3], s[4], s[5]))
    return Path_(segs)

def bbox(paths):
    b = [p.bbox() for p in paths]
    return (min(q[0] for q in b), min(q[1] for q in b),
            max(q[2] for q in b), max(q[3] for q in b))

# -------------------------------------------------------------------- SVG ---
def svg(paths, fill, pad=0.0, bg=None, size=None, square=False, radius=0.0,
        scale_in_square=0.8, title="margit", css=None):
    x0, y0, x1, y1 = bbox(paths)
    w, h = x1 - x0, y1 - y0
    if square:
        side = max(w, h) / scale_in_square
        vx, vy = x0 - (side - w) / 2, y0 - (side - h) / 2
        vw = vh = side
    else:
        vx, vy, vw, vh = x0 - pad, y0 - pad, w + 2 * pad, h + 2 * pad
    attrs = f'viewBox="{f(vx)} {f(vy)} {f(vw)} {f(vh)}"'
    if size:
        attrs += f' width="{size[0]}" height="{size[1]}"'
    out = [f'<svg xmlns="http://www.w3.org/2000/svg" {attrs} role="img" aria-label="{title}">',
           f"<title>{title}</title>"]
    if css:
        out.append(f"<style>{css}</style>")
    if bg:
        rx = f' rx="{f(vw * radius)}"' if radius else ""
        out.append(f'<rect class="bg" x="{f(vx)}" y="{f(vy)}" width="{f(vw)}" height="{f(vh)}"{rx} fill="{bg}"/>')
    d = "".join(p.d() for p in paths)
    out.append(f'<path class="fg" fill="{fill}" fill-rule="nonzero" d="{d}"/>')
    out.append("</svg>")
    return "\n".join(out) + "\n", (vw, vh)

# ------------------------------------------------------------------ BUILD ---
def write(path, text):
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(text)

def png(svg_path, png_path, w=None, h=None):
    png_path.parent.mkdir(parents=True, exist_ok=True)
    cmd = ["rsvg-convert", "-o", str(png_path)]
    if w: cmd += ["-w", str(w)]
    if h: cmd += ["-h", str(h)]
    subprocess.run(cmd + [str(svg_path)], check=True)

def main():
    SV, PN, FV = ROOT / "svg", ROOT / "png", ROOT / "favicon"
    word = wordmark()
    g_only = g_g(RING_S_ICON)
    g_small = g_only
    pad_word = S * 1.0   # clear space baked into the files = one stroke width

    variants = {"navy": (NAVY, BG_LIGHT, "for light backgrounds"),
                "light": (LIGHT, BG_DARK, "for dark backgrounds")}

    for key, (fg, bg, _) in variants.items():
        # wordmark, transparent
        t, (vw, vh) = svg(word, fg, pad=pad_word)
        p = SV / f"margit-wordmark-{key}.svg"; write(p, t)
        for hgt in (64, 128, 256, 512):
            png(p, PN / "wordmark" / f"margit-wordmark-{key}-{hgt}h.png", h=hgt)
        # icon glyph, transparent
        t, _ = svg(g_only, fg, square=True, scale_in_square=0.86, title="margit icon")
        p = SV / f"margit-icon-{key}.svg"; write(p, t)
        for s in (32, 64, 128, 256, 512, 1024):
            png(p, PN / "icon" / f"margit-icon-{key}-{s}.png", w=s, h=s)
        # icon tile (square background; use for avatars and app icons)
        tile_bg = NAVY if key == "light" else BG_LIGHT
        tile_fg = LIGHT if key == "light" else NAVY
        tname = "navy" if key == "light" else "white"
        t, _ = svg(g_only, tile_fg, square=True, bg=tile_bg, scale_in_square=0.74,
                   title="margit icon")
        p = SV / f"margit-avatar-{tname}.svg"; write(p, t)
        for s in (180, 256, 512, 1024):
            png(p, PN / "avatar" / f"margit-avatar-{tname}-{s}.png", w=s, h=s)

    # favicon: tile with rounded corners, switches with colour scheme
    css = (f".bg{{fill:{NAVY}}}.fg{{fill:{LIGHT}}}"
           f"@media (prefers-color-scheme:dark){{.bg{{fill:{LIGHT}}}.fg{{fill:{NAVY}}}}}")
    t, _ = svg(g_small, LIGHT, square=True, bg=NAVY, radius=0.2, scale_in_square=0.84,
               title="margit", css=css)
    write(FV / "favicon.svg", t)
    t, _ = svg(g_small, LIGHT, square=True, bg=NAVY, radius=0.2, scale_in_square=0.84)
    p = FV / "favicon-tile.svg"; write(p, t)
    for s in (16, 32, 48, 192, 512):
        png(p, FV / f"favicon-{s}.png", w=s, h=s)

    # iOS masks the touch icon itself and fills transparent corners with black.
    t, _ = svg(g_small, LIGHT, square=True, bg=NAVY, scale_in_square=0.84)
    with tempfile.TemporaryDirectory() as d:
        p = Path(d) / "apple-touch-icon.svg"; write(p, t)
        png(p, FV / "apple-touch-icon.png", w=180, h=180)
    from PIL import Image
    ims = [Image.open(FV / f"favicon-{s}.png") for s in (16, 32, 48)]
    ims[2].save(FV / "favicon.ico", sizes=[(16, 16), (32, 32), (48, 48)],
                append_images=ims[:2])

    # GitHub social preview, 1280x640 (Settings > Social preview)
    for key, (fg, bg, _) in variants.items():
        x0, y0, x1, y1 = bbox(word)
        w, h = x1 - x0, y1 - y0
        W, Hh = 1280, 640
        sc = 760 / w
        cx, cy = W / 2, Hh / 2
        # centre on x-height band rather than bbox so the descender hangs naturally
        ty = cy - (-X / 2) * sc
        tx = cx - (x0 + w / 2) * sc
        d = "".join(pp.d() for pp in word)
        t = (f'<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 {W} {Hh}" width="{W}" height="{Hh}">'
             f'<rect width="{W}" height="{Hh}" fill="{bg}"/>'
             f'<g transform="translate({f(tx)} {f(ty)}) scale({f(sc)})"><path fill="{fg}" d="{d}"/></g></svg>\n')
        p = SV / "social" / f"margit-social-{key}.svg"; write(p, t)
        png(p, PN / "social" / f"margit-social-{key}.png", w=W, h=Hh)

    print("built", ROOT)

if __name__ == "__main__":
    main()
