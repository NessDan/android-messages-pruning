#!/usr/bin/env python3
"""Regenerate the README screenshots of msgprune's app, from its demo phone.

Builds ./msgprune, starts `msgprune app --demo` under a throwaway home folder (made-up data,
nothing real), scans and deletes through the app's own API the way its page does, and
screenshots the page with headless Chrome into docs/images/, in light mode.

    python3 docs/screenshots/make_app_screenshots.py
"""
import json
import os
import re
import shutil
import struct
import subprocess
import sys
import tempfile
import time
import urllib.request
import zlib

HERE = os.path.dirname(os.path.abspath(__file__))
REPO = os.path.dirname(os.path.dirname(HERE))
OUT = os.path.join(REPO, "docs", "images")
CHROME_CANDIDATES = [
    os.environ.get("CHROME", ""),
    "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
    "/Applications/Chromium.app/Contents/MacOS/Chromium",
    shutil.which("google-chrome") or "", shutil.which("chromium") or "",
]
WIDTH, HEIGHT = 980, 3800


def _decode_png_rgb(path):
    """Minimal pure-stdlib PNG reader returning (width, height, bpp, rows) for 8-bit RGB/RGBA PNGs."""
    with open(path, "rb") as fh:
        data = fh.read()
    if data[:8] != b"\x89PNG\r\n\x1a\n":
        raise ValueError("not a PNG")
    pos, idat = 8, []
    width = height = ctype = 0
    while pos < len(data):
        length, kind = struct.unpack(">I4s", data[pos:pos + 8])
        chunk = data[pos + 8:pos + 8 + length]
        pos += 12 + length
        if kind == b"IHDR":
            width, height, depth, ctype, *_ = struct.unpack(">IIBBBBB", chunk)
            if depth != 8 or ctype not in (2, 6):
                raise ValueError(f"unsupported PNG format depth={depth} ctype={ctype}")
        elif kind == b"IDAT":
            idat.append(chunk)
        elif kind == b"IEND":
            break
    bpp = 3 if ctype == 2 else 4
    stride = width * bpp
    raw = zlib.decompress(b"".join(idat))
    rows = []
    prev = bytearray(stride)
    idx = 0
    for _ in range(height):
        ftype = raw[idx]
        idx += 1
        row = bytearray(raw[idx:idx + stride])
        idx += stride
        if ftype == 1:
            for i in range(bpp, stride):
                row[i] = (row[i] + row[i - bpp]) & 0xFF
        elif ftype == 2:
            for i in range(stride):
                row[i] = (row[i] + prev[i]) & 0xFF
        elif ftype == 3:
            for i in range(stride):
                a = row[i - bpp] if i >= bpp else 0
                row[i] = (row[i] + ((a + prev[i]) >> 1)) & 0xFF
        elif ftype == 4:
            for i in range(stride):
                a = row[i - bpp] if i >= bpp else 0
                b = prev[i]
                c = prev[i - bpp] if i >= bpp else 0
                p = a + b - c
                pa, pb, pc = abs(p - a), abs(p - b), abs(p - c)
                pr = a if (pa <= pb and pa <= pc) else (b if pb <= pc else c)
                row[i] = (row[i] + pr) & 0xFF
        rows.append(row)
        prev = row
    return width, height, bpp, rows


def compute_shots(full_png):
    """Compute crop ranges dynamically from rendered card bounds in full.png."""
    width, height, bpp, rows = _decode_png_rgb(full_png)
    # In app.css, main is max-width 860px centered with 16px horizontal padding and 22px card padding.
    # Scanning x=84 sits cleanly inside every card's left padding (pure white #ffffff on #f6f7f9 bg).
    probe_x = min(width - 1, max(0, (width - 860) // 2 + 24))
    bg = tuple(rows[0][0:3])
    cards = []
    in_card = False
    start = 0
    for y, row in enumerate(rows):
        px = tuple(row[probe_x * bpp:probe_x * bpp + 3])
        is_white = px == (255, 255, 255)
        if is_white and not in_card:
            start = y
            in_card = True
        elif not is_white and in_card:
            if y - start >= 40:
                cards.append((start, y))
            in_card = False
    if in_card and height - start >= 40:
        cards.append((start, height))
    if len(cards) < 4:
        raise RuntimeError(f"expected 4 visible cards in {full_png}, found {cards}")

    scan_bottom = cards[2][1]
    clean_top, clean_bottom = cards[-1]
    footer_bottom = clean_bottom
    for y in range(clean_bottom, height):
        row = rows[y]
        for x in range(0, width, 4):
            if tuple(row[x * bpp:x * bpp + 3]) != bg:
                footer_bottom = y + 1
                break

    scan_height = min(height, scan_bottom + 14, clean_top - 2)
    crop_top = max(0, clean_top - 16)
    crop_height = min(height - crop_top, footer_bottom + 36 - crop_top)
    return [
        ("app-scan.png", 0, scan_height),
        ("app-cleanup.png", crop_top, crop_height),
    ]


def chrome():
    for c in CHROME_CANDIDATES:
        if c and os.path.exists(c):
            return c
    sys.exit("Chrome not found; set CHROME=/path/to/chrome")


def main():
    data = tempfile.mkdtemp(prefix="msgprune-app-shots-")
    # Build into the temporary folder: never replace a ./msgprune that might be running.
    binary = os.path.join(data, "bin", "msgprune")
    subprocess.run(["go", "build", "-o", binary, "./cmd/msgprune"], cwd=REPO, check=True)
    # A throwaway home, so the page shows msgprune's usual folder (~/Library/...), not a temp path.
    env = dict(os.environ, HOME=data, XDG_CONFIG_HOME=os.path.join(data, ".config"))
    proc = subprocess.Popen([binary, "app", "--demo", "--no-browser"], env=env,
                            stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, text=True)
    try:
        base = key = None
        for line in proc.stdout:
            m = re.search(r"(http://127\.0\.0\.1:\d+)/#k=([0-9a-f]+)", line)
            if m:
                base, key = m.groups()
                break
        if not key:
            sys.exit("the app didn't print its address")

        opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))

        def api(path, body=None):
            req = urllib.request.Request(base + "/api/" + path, headers={"X-Msgprune-Key": key,
                                                                         "Content-Type": "application/json"},
                                         data=None if body is None else json.dumps(body).encode())
            with opener.open(req) as r:
                return json.load(r)

        def finish():
            for _ in range(600):
                job = api("state").get("job")
                if job and not job["running"]:
                    return job
                time.sleep(0.1)
            sys.exit("the demo job didn't finish")

        api("scan", {"refresh": False})
        finish()
        # Delete the demo's oldest videos, so the page shows a finished clean-up and what's left.
        api("delete", {"kinds": ["video"], "olderThan": "2y", "skip": [], "confirm": "delete"})
        finish()

        def screenshot(url, height, path):
            subprocess.run([chrome(), "--headless=new", "--disable-gpu", "--hide-scrollbars", "--no-first-run",
                            "--blink-settings=preferredColorScheme=1",  # light
                            f"--user-data-dir={os.path.join(data, 'chrome')}", f"--window-size={WIDTH},{height}",
                            "--virtual-time-budget=6000", f"--screenshot={path}", url],
                           check=True, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)

        os.makedirs(OUT, exist_ok=True)
        full = os.path.join(data, "full.png")
        screenshot(f"{base}/#k={key}", HEIGHT, full)
        for name, top, keep in compute_shots(full):
            # Crop by showing just that slice of the full screenshot on a page of its own.
            frame = os.path.join(data, "crop.html")
            with open(frame, "w") as f:
                f.write(f'<!doctype html><body style="margin:0;overflow:hidden"><img src="{os.path.basename(full)}" '
                        f'style="display:block;margin-top:-{top}px"></body>')
            out = os.path.join(OUT, name)
            screenshot("file://" + frame, keep, out)
            print("wrote", os.path.relpath(out, REPO))
    finally:
        proc.terminate()
        proc.wait(timeout=10)
        shutil.rmtree(data, ignore_errors=True)


if __name__ == "__main__":
    main()
