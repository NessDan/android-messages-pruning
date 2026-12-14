#!/usr/bin/env python3
"""Regenerate the README screenshots of msgprune's app, from its demo phone.

Builds a temporary msgprune binary, starts `msgprune app --demo` under a throwaway
home folder (made-up data, nothing real), scans and deletes through the app's own API
the way its page does, and screenshots the page with headless Chrome into docs/images/,
in light mode.

    python3 docs/screenshots/make_app_screenshots.py
"""
import json
import os
from pathlib import Path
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
WIDTH, HEIGHT = 980, 4800
SCALE = 2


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
    """Compute CSS-pixel crop ranges dynamically from rendered card bounds in full.png."""
    width, height, bpp, rows = _decode_png_rgb(full_png)
    scale = width / float(WIDTH)
    # In app.css, main is max-width 900px centered with 20px horizontal padding and 24px card padding.
    # Probing inside the card's left padding hits pure white (#ffffff) on the #f4f3ef light background.
    probe_css_x = (WIDTH - 900) // 2 + 20 + 12
    probe_x = min(width - 1, max(0, int(round(probe_css_x * scale))))
    bg = tuple(rows[0][0:3])
    min_card_h = int(round(40 * scale))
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
            if y - start >= min_card_h:
                cards.append((start, y))
            in_card = False
    if in_card and height - start >= min_card_h:
        cards.append((start, height))
    if len(cards) < 4:
        raise RuntimeError(f"expected 4 visible cards in {full_png}, found {cards}")

    scan_bottom = cards[2][1]
    clean_top, clean_bottom = cards[-1]
    footer_bottom = clean_bottom
    step_x = max(1, int(round(4 * scale)))
    for y in range(clean_bottom, height):
        row = rows[y]
        for x in range(0, width, step_x):
            if tuple(row[x * bpp:x * bpp + 3]) != bg:
                footer_bottom = y + 1
                break

    pad_scan = int(round(14 * scale))
    pad_top = int(round(16 * scale))
    pad_footer = int(round(32 * scale))
    gap_guard = int(round(2 * scale))

    scan_height_px = min(height, scan_bottom + pad_scan, clean_top - gap_guard)
    crop_top_px = max(0, clean_top - pad_top)
    crop_height_px = min(height - crop_top_px, footer_bottom + pad_footer - crop_top_px)
    return [
        ("app-scan.png", 0, int(round(scan_height_px / scale))),
        ("app-cleanup.png", int(round(crop_top_px / scale)), int(round(crop_height_px / scale))),
    ]


def find_chrome():
    candidates = [
        os.environ.get("CHROME", ""),
        "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
        "/Applications/Chromium.app/Contents/MacOS/Chromium",
        "/usr/bin/google-chrome",
        "/usr/bin/google-chrome-stable",
        "/usr/bin/chromium",
        "/usr/bin/chromium-browser",
        shutil.which("google-chrome") or "",
        shutil.which("chromium") or "",
        shutil.which("chrome") or "",
    ]
    if os.name == "nt":
        for root in (
            os.environ.get("PROGRAMFILES"),
            os.environ.get("ProgramW6432"),
            os.environ.get("PROGRAMFILES(X86)"),
            os.environ.get("LOCALAPPDATA"),
        ):
            if root:
                candidates.append(os.path.join(root, "Google", "Chrome", "Application", "chrome.exe"))
                candidates.append(os.path.join(root, "Chromium", "Application", "chrome.exe"))
    for c in candidates:
        if c and os.path.isfile(c):
            return c
    sys.exit("Chrome not found; set CHROME=/path/to/chrome")


def find_go():
    found = shutil.which("go")
    if found:
        return found
    candidates = []
    if os.name == "nt":
        profile = os.environ.get("USERPROFILE") or os.environ.get("HOME") or ""
        sdk_dir = os.path.join(profile, "sdk") if profile else ""
        if sdk_dir and os.path.isdir(sdk_dir):
            for entry in sorted(os.listdir(sdk_dir), reverse=True):
                candidates.append(os.path.join(sdk_dir, entry, "go", "bin", "go.exe"))
                candidates.append(os.path.join(sdk_dir, entry, "bin", "go.exe"))
        pf = os.environ.get("PROGRAMFILES") or ""
        if pf:
            candidates.append(os.path.join(pf, "Go", "bin", "go.exe"))
        candidates.append(r"C:\Go\bin\go.exe")
    else:
        candidates.extend(["/usr/local/go/bin/go", "/opt/homebrew/bin/go"])
    for c in candidates:
        if c and os.path.isfile(c):
            return c
    sys.exit("Go compiler not found; install Go 1.27+ or add it to PATH")


def isolated_env(home):
    env = dict(os.environ)
    for k in list(env.keys()):
        if k.upper() in ("APPDATA", "LOCALAPPDATA", "HOME", "USERPROFILE", "XDG_CONFIG_HOME"):
            del env[k]
    xdg = os.path.join(home, ".config")
    appdata = os.path.join(home, "AppData", "Roaming")
    localappdata = os.path.join(home, "AppData", "Local")
    os.makedirs(xdg, exist_ok=True)
    os.makedirs(appdata, exist_ok=True)
    os.makedirs(localappdata, exist_ok=True)
    env["HOME"] = home
    env["USERPROFILE"] = home
    env["XDG_CONFIG_HOME"] = xdg
    env["APPDATA"] = appdata
    env["LOCALAPPDATA"] = localappdata
    return env


def main():
    chrome_bin = find_chrome()
    go_bin = find_go()
    data = tempfile.mkdtemp(prefix="msgprune-app-shots-")
    # Build into the temporary folder: never replace a ./msgprune that might be running.
    exe = "msgprune.exe" if os.name == "nt" else "msgprune"
    binary = os.path.join(data, "bin", exe)
    os.makedirs(os.path.dirname(binary), exist_ok=True)
    subprocess.run([go_bin, "build", "-o", binary, "./cmd/msgprune"], cwd=REPO, check=True)
    # A throwaway home, so the page shows msgprune's usual folder layout, not a personal path.
    env = isolated_env(data)
    proc = subprocess.Popen(
        [binary, "app", "--demo", "--no-browser"],
        env=env,
        stdout=subprocess.PIPE,
        stderr=subprocess.DEVNULL,
        text=True,
    )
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
            req = urllib.request.Request(
                base + "/api/" + path,
                headers={"X-Msgprune-Key": key, "Content-Type": "application/json"},
                data=None if body is None else json.dumps(body).encode(),
            )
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

        shot_idx = 0

        def screenshot(url, height, path):
            nonlocal shot_idx
            shot_idx += 1
            profile = os.path.join(data, f"chrome-{shot_idx}")
            subprocess.run(
                [
                    chrome_bin,
                    "--headless=new",
                    "--disable-gpu",
                    "--hide-scrollbars",
                    "--no-first-run",
                    "--no-default-browser-check",
                    f"--force-device-scale-factor={SCALE}",
                    "--blink-settings=preferredColorScheme=1",  # light
                    f"--user-data-dir={profile}",
                    f"--window-size={WIDTH},{height}",
                    "--virtual-time-budget=6000",
                    f"--screenshot={path}",
                    url,
                ],
                check=True,
                stdout=subprocess.DEVNULL,
                stderr=subprocess.DEVNULL,
            )

        os.makedirs(OUT, exist_ok=True)
        full = os.path.join(data, "full.png")
        screenshot(f"{base}/#k={key}", HEIGHT, full)
        for name, top, keep in compute_shots(full):
            # Crop by showing just that slice of the full screenshot on a page of its own.
            frame = os.path.join(data, "crop.html")
            with open(frame, "w", encoding="utf-8") as f:
                f.write(
                    '<!doctype html><body style="margin:0;overflow:hidden">'
                    f'<img src="{os.path.basename(full)}" '
                    f'style="display:block;width:{WIDTH}px;margin-top:-{top}px"></body>'
                )
            out = os.path.join(OUT, name)
            screenshot(Path(frame).as_uri(), keep, out)
            print("wrote", os.path.relpath(out, REPO))
    finally:
        proc.terminate()
        try:
            proc.wait(timeout=10)
        except subprocess.TimeoutExpired:
            proc.kill()
            proc.wait(timeout=5)
        shutil.rmtree(data, ignore_errors=True)


if __name__ == "__main__":
    main()
