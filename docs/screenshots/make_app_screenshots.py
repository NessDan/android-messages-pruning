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
import subprocess
import sys
import tempfile
import time
import urllib.request

HERE = os.path.dirname(os.path.abspath(__file__))
REPO = os.path.dirname(os.path.dirname(HERE))
OUT = os.path.join(REPO, "docs", "images")
CHROME_CANDIDATES = [
    os.environ.get("CHROME", ""),
    "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
    "/Applications/Chromium.app/Contents/MacOS/Chromium",
    shutil.which("google-chrome") or "", shutil.which("chromium") or "",
]
WIDTH, HEIGHT = 980, 2700

# (file, top, height): parts of the page to keep. With the demo phone the page is laid out the same
# way every time (at this width, "Clean up" starts at 1735 and the page ends at 2622).
SHOTS = [
    ("app-scan.png", 0, 1000),
    ("app-cleanup.png", 1720, 902),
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

        def api(path, body=None):
            req = urllib.request.Request(base + "/api/" + path, headers={"X-Msgprune-Key": key,
                                                                         "Content-Type": "application/json"},
                                         data=None if body is None else json.dumps(body).encode())
            with urllib.request.urlopen(req) as r:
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
        for name, top, keep in SHOTS:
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
