#!/usr/bin/env python3
"""Regenerate the README screenshots for msgprune from its demo phone.

Builds ./msgprune, runs real commands with --demo (made-up data, nothing real) under a throwaway
home folder, turns each transcript into a terminal-window image with headless Chrome, and saves
PNGs to docs/images/.

    python3 docs/screenshots/make_screenshots.py
"""
import fcntl
import html
import math
import os
import pty
import re
import select
import shlex
import shutil
import subprocess
import sys
import tempfile
import termios
import time

HERE = os.path.dirname(os.path.abspath(__file__))
REPO = os.path.dirname(os.path.dirname(HERE))
OUT = os.path.join(REPO, "docs", "images")
CHROME_CANDIDATES = [
    os.environ.get("CHROME", ""),
    "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
    "/Applications/Chromium.app/Contents/MacOS/Chromium",
    shutil.which("google-chrome") or "", shutil.which("chromium") or "",
]
FILTER = "--types video --min-size 20MB --older-than 2y"
SHOTS = [
    ("pair", "./msgprune --demo pair", None),
    ("scan", "./msgprune --demo scan", None),
    ("preview", f"./msgprune --demo prune {FILTER}", None),
    ("apply", f"./msgprune --demo prune {FILTER} --apply --limit 5", "delete\n"),
]

ANSI = re.compile(r"\x1b\[[0-9;?]*[A-Za-z]")
PROGRESS = re.compile(r"^(Scanning \d|Deleting \d|Listing conversations)")


def run(cmd, env, typed=None):
    if typed is None:
        cp = subprocess.run(["sh", "-c", cmd], cwd=REPO, env=env, stdout=subprocess.PIPE,
                            stderr=subprocess.STDOUT, timeout=600)
        return cp.stdout.decode("utf-8", "replace")
    return run_in_terminal(cmd, env, expect="anything else to cancel: ", reply=typed)


def run_in_terminal(cmd, env, expect, reply):
    """Run cmd on a pseudo-terminal and type `reply` once `expect` shows up, like a person would."""
    master, slave = pty.openpty()

    def make_controlling_tty():
        os.setsid()
        fcntl.ioctl(0, termios.TIOCSCTTY, 0)

    proc = subprocess.Popen(["sh", "-c", cmd], cwd=REPO, env=env, stdin=slave, stdout=slave,
                            stderr=slave, preexec_fn=make_controlling_tty)
    os.close(slave)
    out, sent = b"", False
    while True:
        ready, _, _ = select.select([master], [], [], 0.5)
        if ready:
            try:
                chunk = os.read(master, 65536)
            except OSError:
                break
            if not chunk:
                break
            out += chunk
            if not sent and expect.encode() in out:
                time.sleep(0.4)
                os.write(master, reply.replace("\n", "\r").encode())
                sent = True
        elif proc.poll() is not None:
            break
    proc.wait(timeout=60)
    os.close(master)
    return out.decode("utf-8", "replace")


def clean(text):
    """Show what a terminal would: carriage returns overwrite, progress lines update in place."""
    lines = []
    for raw in text.replace("\r\n", "\n").split("\n"):
        raw = raw.replace("\x1b[2J\x1b[H", "")
        segments = [ANSI.sub("", s) for s in raw.split("\r")]
        segments = [s for s in segments if s.strip()] or [""]
        line = segments[-1].rstrip()
        if PROGRESS.match(line) and lines and PROGRESS.match(lines[-1]):
            lines[-1] = line
        else:
            lines.append(line)
    while lines and not lines[-1].strip():
        lines.pop()
    return lines


SUBHEADS = ("By type", "By size", "What `msgprune prune` would free", "Biggest conversations", "By year",
            "Conversations most affected", "Largest:")
RULES = [  # (pattern, css class); earlier rules win where they overlap
    (r"^[A-Z][A-Z ]{3,}[A-Z](?=\s|$)", "h"),
    (r"msgprune can delete these", "good"), (r"always kept", "good"), (r"not using space", "dim"),
    (r"<- default", "warn"), (r"^Deleted \d.*", "good"), (r"Nothing has been changed\.", "good"),
    (r"Every message with text stays\.", "good"), (r"No message with text was touched\.", "good"),
    (r"^Type 'delete'.*", "warn"), (r"\(Demo:.*", "dim"),
    (r"\b\d[\d,]*(?:\.\d+)? (?:B|KB|MB|GB|TB)\b", "sz"),
]
QR_CHARS = set("█▀▄ ")


def colorize(line):
    if line.startswith("$ "):
        return f'<span class="p">$</span> <span class="cmd">{html.escape(line[2:])}</span>'
    if line.strip().startswith(SUBHEADS):
        return f'<span class="sub">{html.escape(line)}</span>'
    taken = [None] * len(line)
    for pattern, css in RULES:
        for m in re.finditer(pattern, line):
            if all(t is None for t in taken[m.start():m.end()]):
                for i in range(m.start(), m.end()):
                    taken[i] = css
    out, i = [], 0
    while i < len(line):
        css, j = taken[i], i
        while j < len(line) and taken[j] == css:
            j += 1
        chunk = html.escape(line[i:j])
        out.append(f'<span class="{css}">{chunk}</span>' if css else chunk)
        i = j
    return "".join(out)


CSS = """
html, body { margin: 0; background: transparent; }
.wrap { padding: 18px 26px 34px 26px; }
.win { display: inline-block; background: #1e1e2e; border-radius: 11px; overflow: hidden;
       box-shadow: 0 14px 34px rgba(0,0,0,.30), 0 0 0 1px rgba(0,0,0,.25); }
.bar { height: 34px; background: #2a2b3d; position: relative; display: flex; align-items: center;
       padding-left: 14px; }
.dot { width: 12px; height: 12px; border-radius: 50%; margin-right: 8px; }
.title { position: absolute; left: 0; right: 0; text-align: center; pointer-events: none;
         color: #a6adc8; font: 12.5px -apple-system, "Helvetica Neue", Arial, sans-serif; }
pre { margin: 0; padding: 14px 20px 18px 20px; color: #cdd6f4; white-space: pre;
      font: 13px/19px Menlo, "DejaVu Sans Mono", monospace; }
.p { color: #a6e3a1; } .cmd { color: #ffffff; font-weight: bold; }
.good { color: #a6e3a1; } .dim { color: #7f849c; }
.h { color: #89b4fa; font-weight: bold; } .sub { color: #bac2de; font-weight: bold; }
.sz { color: #fab387; } .warn { color: #f9e2af; }
"""
CHAR_W, LINE_H = 7.83, 19


def is_qr(line):
    return bool(line.strip()) and set(line.strip()) <= QR_CHARS and any(c in line for c in "█▀▄")


def qr_svg(lines, px=5):
    """Turn half-block QR text back into crisp pixels: each character is 1 module wide, 2 tall."""
    rows = []
    indent = min(len(l) - len(l.lstrip(" ")) for l in lines)
    for line in lines:
        top, bottom = [], []
        for ch in line[indent:]:
            top.append(ch in "█▀")
            bottom.append(ch in "█▄")
        rows += [top, bottom]
    width = max(len(r) for r in rows)
    rects = "".join(f'<rect x="{x * px}" y="{y * px}" width="{px}" height="{px}"/>'
                    for y, r in enumerate(rows) for x, on in enumerate(r) if on)
    w, h = width * px, len(rows) * px
    return (f'<svg width="{w}" height="{h}" style="display:block;margin:4px 0 4px {indent * CHAR_W:.0f}px" '
            f'xmlns="http://www.w3.org/2000/svg"><rect width="{w}" height="{h}" fill="#000"/>'
            f'<g fill="#fff">{rects}</g></svg>'), h + 8


def render(lines, png, chrome, title):
    parts, extra_h, i = [], 0, 0
    while i < len(lines):
        if is_qr(lines[i]):
            j = i
            while j < len(lines) and is_qr(lines[j]):
                j += 1
            svg, h = qr_svg(lines[i:j])
            parts.append(svg)
            extra_h += h
            i = j
        else:
            parts.append(colorize(lines[i]) + "\n")
            i += 1
    body = "".join(parts)
    text_lines = [l for l in lines if not is_qr(l)]
    cols = max(len(line) for line in text_lines)
    width = math.ceil(cols * CHAR_W + 40 + 52 + 4)
    height = 34 + 14 + 18 + len(text_lines) * LINE_H + extra_h + 52 + 2
    page = (f"<!doctype html><meta charset=utf-8><style>{CSS}</style>"
            f'<div class="wrap"><div class="win"><div class="bar">'
            f'<span class="dot" style="background:#ff5f57"></span>'
            f'<span class="dot" style="background:#febc2e"></span>'
            f'<span class="dot" style="background:#28c840"></span>'
            f'<span class="title">{html.escape(title)}</span></div><pre>{body}</pre></div></div>')
    with tempfile.TemporaryDirectory() as tmp:
        page_path = os.path.join(tmp, "shot.html")
        with open(page_path, "w", encoding="utf-8") as fh:
            fh.write(page)
        subprocess.run([chrome, "--headless=new", "--disable-gpu", "--hide-scrollbars",
                        f"--user-data-dir={os.path.join(tmp, 'profile')}", "--no-first-run",
                        "--force-device-scale-factor=2", "--default-background-color=00000000",
                        f"--window-size={width},{height}", f"--screenshot={png}", "file://" + page_path],
                       check=True, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, timeout=120)


def main():
    chrome = next((c for c in CHROME_CANDIDATES if c and os.path.exists(c)), None)
    if not chrome:
        sys.exit("Chrome/Chromium not found (set CHROME=/path/to/chrome)")
    os.makedirs(OUT, exist_ok=True)
    with tempfile.TemporaryDirectory() as tmp:
        subprocess.run([chrome, "--headless=new", "--disable-gpu", "--hide-scrollbars",
                        f"--user-data-dir={os.path.join(tmp, 'profile')}", "--no-first-run",
                        "--force-device-scale-factor=2", "--default-background-color=00000000",
                        "--window-size=960,330", f"--screenshot={os.path.join(OUT, 'how-it-works.png')}",
                        "file://" + os.path.join(HERE, "how-it-works.html")],
                       check=True, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, timeout=120)
    print("saved docs/images/how-it-works.png")
    if "--diagram-only" in sys.argv:
        return
    # Build into a temporary folder: never replace a ./msgprune that might be running.
    bindir = tempfile.mkdtemp(prefix="msgprune-shots-bin-")
    binary = os.path.join(bindir, "msgprune")
    subprocess.run(["go", "build", "-o", binary, "./cmd/msgprune"], cwd=REPO, check=True)
    home = tempfile.mkdtemp(prefix="msgprune-shots-home-")
    try:
        env = dict(os.environ, HOME=home, XDG_CONFIG_HOME=os.path.join(home, ".config"))
        for name, cmd, typed in SHOTS:
            print(f"running: {cmd}", flush=True)
            real = cmd.replace("./msgprune", shlex.quote(binary), 1)  # shown as ./msgprune
            lines = ["$ " + cmd] + clean(run(real, env, typed))
            render(lines, os.path.join(OUT, f"{name}.png"), chrome, "Terminal — msgprune")
            print(f"  saved docs/images/{name}.png ({len(lines)} lines)")
            if name == "scan":  # the top of the report, for the README's opening image
                end = next(i for i, ln in enumerate(lines) if ln.strip().startswith("Files"))
                render(lines[:end + 1], os.path.join(OUT, "scan-summary.png"), chrome, "Terminal — msgprune")
                print("  saved docs/images/scan-summary.png")
    finally:
        shutil.rmtree(home, ignore_errors=True)
        shutil.rmtree(bindir, ignore_errors=True)


if __name__ == "__main__":
    main()
