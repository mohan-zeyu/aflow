#!/usr/bin/env python3
"""Record docs/demo.gif.

This runs the real aflow binary in a pseudo-terminal against the stand-in
agents in testdata/bin, so no model is called. The replies and their timing
are scripted in docs/demo/replies/; everything aflow prints is real.

    uv run --no-project --with pillow --with fonttools python docs/demo/record.py

It builds aflow, sets up a throwaway repository, records the run, and renders
the terminal output frame by frame with a small terminal emulator.
"""

import codecs
import fcntl
import os
import pty
import re
import select
import shutil
import struct
import subprocess
import sys
import tempfile
import termios
import time
from pathlib import Path

from fontTools.ttLib import TTFont
from PIL import Image, ImageDraw, ImageFont

HERE = Path(__file__).resolve().parent
ROOT = HERE.parent.parent
OUT = ROOT / "docs" / "demo.gif"

COLS, ROWS = 106, 40
COMMAND = 'aflow fix_issue 19 -m "Keep the invoice schema unchanged."'
ANSWER = "per line item"

# ---------------------------------------------------------------- recording


def sh(args, cwd=None, env=None):
    subprocess.run(args, cwd=cwd, env=env, check=True, capture_output=True)


def setup(tmp: Path) -> tuple[Path, dict]:
    """Build aflow and create the demo repository. Returns (repo, env)."""
    bindir, home, state, repo = tmp / "bin", tmp / "home", tmp / "state", tmp / "shop"
    for d in (bindir, home, state, repo / "services" / "billing", repo / "web"):
        d.mkdir(parents=True)
    sh(["go", "build", "-o", str(bindir / "aflow"), "."], cwd=ROOT)

    billing = repo / "services" / "billing"
    (billing / "CLAUDE.md").write_text("# Billing\n\nMoney is handled in integer cents at the edges.\n")
    (billing / "tax.py").write_text("def tax(items): return round(sum(items) * 0.2, 2)\n")
    (repo / "web" / "CLAUDE.md").write_text("# Web\n")
    git = ["git", "-c", "user.name=demo", "-c", "user.email=demo@example.com", "-c", "commit.gpgsign=false"]
    sh(["git", "init", "-q"], cwd=repo)
    sh(["git", "add", "."], cwd=repo)
    sh(git + ["commit", "-q", "-m", "initial"], cwd=repo)
    for dest, src in (
        (repo / ".aflow" / "workflows" / "fix_issue.yaml", "fix_issue.yaml"),
        (billing / ".aflow" / "workflows" / "fix.yaml", "billing_fix.yaml"),
    ):
        dest.parent.mkdir(parents=True)
        shutil.copy(HERE / "workflows" / src, dest)

    path = os.pathsep.join(
        [str(bindir), str(HERE / "bin"), str(ROOT / "testdata" / "bin"), "/usr/bin", "/bin", "/usr/local/bin", "/opt/homebrew/bin"]
    )
    env = {
        "PATH": path,
        "HOME": str(home),
        "TERM": "xterm-256color",
        "LANG": "en_US.UTF-8",
        "STUB_SCRIPT_DIR": str(HERE / "replies"),
        "STUB_STATE_DIR": str(state),
        "TMPDIR": os.environ.get("TMPDIR", "/tmp"),
    }
    # The recording must never reach a real agent.
    for agent in ("claude", "codex", "agy"):
        found = shutil.which(agent, path=path)
        if not found or not found.startswith(str(ROOT / "testdata" / "bin")):
            sys.exit(f"refusing to record: {agent} would resolve to {found}, not the stand-in")
    return repo, env


def record(repo: Path, env: dict) -> list[tuple[float, bytes]]:
    """Run the command in a pty; return timestamped output, with the typed
    command line and answers included as the terminal would echo them."""
    events: list[tuple[float, bytes]] = []
    t0 = time.monotonic()

    def emit(data: bytes):
        events.append((time.monotonic() - t0, data))

    # A shell prompt and the command being typed. This part is drawn by the
    # recorder; everything after the Enter key comes from aflow itself.
    emit(b"\x1b[36m~/shop\x1b[0m $ ")
    time.sleep(0.9)
    for i, ch in enumerate(COMMAND):
        emit(ch.encode())
        time.sleep(0.11 if ch == " " else 0.045 + 0.02 * (i % 3))
    time.sleep(0.6)
    emit(b"\r\n")

    pid, fd = pty.fork()
    if pid == 0:
        os.chdir(repo)
        os.execvpe("aflow", ["aflow", "fix_issue", "19", "-m", "Keep the invoice schema unchanged."], env)
    fcntl.ioctl(fd, termios.TIOCSWINSZ, struct.pack("HHHH", ROWS, COLS, 0, 0))

    seen = ""
    pending: list[tuple[float, bytes]] = []  # keystrokes scheduled for later
    answered = confirmed = False
    ansi = re.compile(r"\x1b\[[0-9;?]*[A-Za-z]")
    while True:
        now = time.monotonic()
        while pending and pending[0][0] <= now:
            os.write(fd, pending.pop(0)[1])
        ready, _, _ = select.select([fd], [], [], 0.02)
        if ready:
            try:
                data = os.read(fd, 65536)
            except OSError:
                break
            if not data:
                break
            emit(data)
            seen += ansi.sub("", data.decode("utf-8", "replace"))
        if not answered and seen.rstrip(" ").endswith(">") and "asks:" in seen:
            answered = True
            at = now + 1.6
            for ch in ANSWER:
                pending.append((at, ch.encode()))
                at += 0.075
            pending.append((at + 0.5, b"\n"))
        if not confirmed and seen.endswith("Continue? [y/n] "):
            confirmed = True
            pending.append((now + 1.8, b"y"))
            pending.append((now + 2.3, b"\n"))
    _, status = os.waitpid(pid, 0)
    if os.waitstatus_to_exitcode(status) != 0:
        sys.stderr.write(seen)
        sys.exit("the recorded run did not finish cleanly")
    time.sleep(0.4)
    emit(b"\x1b[36m~/shop\x1b[0m $ ")
    return events


# ---------------------------------------------------------------- rendering

BG, FG = (13, 17, 23), (201, 209, 217)
COLORS = {"31": (248, 81, 73), "32": (63, 185, 80), "33": (210, 153, 34), "36": (57, 197, 207)}
DIM = (125, 133, 144)
BAR = (22, 27, 34)

FONT_SIZE = 15
FONT_PATHS = [
    ("/System/Library/Fonts/Menlo.ttc", 0),
    ("/System/Library/Fonts/Apple Symbols.ttf", 0),
    ("/System/Library/Fonts/Apple Braille.ttf", 0),
    ("/System/Library/Fonts/Supplemental/Arial Unicode.ttf", 0),
]


class Fonts:
    """Picks, per character, the first font that has a glyph for it."""

    def __init__(self):
        self.fonts = []
        for path, index in FONT_PATHS:
            if not os.path.exists(path):
                continue
            cmap = TTFont(path, fontNumber=index, lazy=True).getBestCmap()
            self.fonts.append((cmap, ImageFont.truetype(path, FONT_SIZE, index=index)))
        if not self.fonts:
            sys.exit("no usable font found")
        self.main = self.fonts[0][1]
        self.cw = self.main.getlength("M")
        self.ch = round(FONT_SIZE * 1.3)

    def pick(self, ch: str):
        for cmap, font in self.fonts:
            if ord(ch) in cmap:
                return font
        return self.main


class Screen:
    """Just enough of a terminal: text, carriage return, newline, erase to
    end of line, and the few colours aflow uses."""

    def __init__(self):
        self.rows = [[] for _ in range(ROWS)]
        self.r = self.c = 0
        self.style = (FG, False)
        self.decoder = codecs.getincrementaldecoder("utf-8")("replace")
        self.buf = ""

    def feed(self, data: bytes):
        self.buf += self.decoder.decode(data)
        i = 0
        while i < len(self.buf):
            ch = self.buf[i]
            if ch == "\x1b":
                m = re.match(r"\x1b\[([0-9;?]*)([A-Za-z])", self.buf[i:])
                if not m:
                    if len(self.buf) - i < 12:
                        break  # an escape sequence split across reads
                    i += 1
                    continue
                self.escape(m.group(1), m.group(2))
                i += m.end()
                continue
            i += 1
            if ch == "\r":
                self.c = 0
            elif ch == "\n":
                self.r += 1
                if self.r >= ROWS:
                    self.rows.pop(0)
                    self.rows.append([])
                    self.r = ROWS - 1
            elif ch == "\b":
                self.c = max(0, self.c - 1)
            elif ch >= " ":
                row = self.rows[self.r]
                while len(row) < self.c:
                    row.append((" ", self.style))
                if self.c < len(row):
                    row[self.c] = (ch, self.style)
                else:
                    row.append((ch, self.style))
                self.c += 1
        self.buf = self.buf[i:]

    def escape(self, params: str, final: str):
        if final == "K":
            del self.rows[self.r][self.c :]
        elif final == "m":
            for p in params.split(";") or ["0"]:
                if p in ("", "0"):
                    self.style = (FG, False)
                elif p == "2":
                    self.style = (DIM, True)
                elif p in COLORS:
                    self.style = (COLORS[p], False)

    def snapshot(self):
        return (tuple(tuple(row) for row in self.rows), self.r, self.c)


def draw(snap, fonts: Fonts, cursor_on: bool) -> Image.Image:
    rows, cr, cc = snap
    pad, bar = 18, 30
    width = round(pad * 2 + COLS * fonts.cw)
    height = bar + pad * 2 + ROWS * fonts.ch
    img = Image.new("RGB", (width, height), BG)
    d = ImageDraw.Draw(img)
    d.rectangle([0, 0, width, bar], fill=BAR)
    for k, colour in enumerate(((255, 95, 86), (255, 189, 46), (39, 201, 63))):
        d.ellipse([14 + k * 20, 9, 26 + k * 20, 21], fill=colour)
    title = "aflow"
    d.text(((width - fonts.main.getlength(title)) / 2, 6), title, font=fonts.main, fill=DIM)
    for r, row in enumerate(rows):
        y = bar + pad + r * fonts.ch
        for c, (ch, (colour, _)) in enumerate(row):
            if ch != " ":
                d.text((pad + c * fonts.cw, y), ch, font=fonts.pick(ch), fill=colour)
    if cursor_on:
        x, y = pad + cc * fonts.cw, bar + pad + cr * fonts.ch
        d.rectangle([x, y + 2, x + fonts.cw - 1, y + fonts.ch - 2], fill=DIM)
    return img


def render(events: list[tuple[float, bytes]]):
    fonts = Fonts()
    screen = Screen()
    step, hold = 0.1, 5.0
    end = events[-1][0]
    frames, durations, last = [], [], None
    i, t = 0, 0.0
    while t <= end + step:
        while i < len(events) and events[i][0] <= t:
            screen.feed(events[i][1])
            i += 1
        snap = screen.snapshot()
        if snap == last:
            durations[-1] += int(step * 1000)
        else:
            frames.append(draw(snap, fonts, cursor_on=True))
            durations.append(int(step * 1000))
            last = snap
        t += step
    durations[-1] += int(hold * 1000)

    # One shared palette, taken from the fullest frame. MAXCOVERAGE keeps the
    # small coloured marks (ticks, crosses) distinct from the grey text.
    palette = frames[-1].quantize(colors=255, method=Image.Quantize.MAXCOVERAGE)
    paletted = [f.quantize(palette=palette, dither=Image.Dither.NONE) for f in frames]
    paletted[0].save(OUT, save_all=True, append_images=paletted[1:], duration=durations, loop=0, optimize=False)
    print(f"{OUT.relative_to(ROOT)}: {len(frames)} frames, {sum(durations) / 1000:.1f}s, {OUT.stat().st_size / 1024:.0f} KB, {frames[0].size[0]}x{frames[0].size[1]}")


def main():
    with tempfile.TemporaryDirectory(prefix="aflow-demo-") as tmp:
        repo, env = setup(Path(os.path.realpath(tmp)))
        events = record(repo, env)
    render(events)


if __name__ == "__main__":
    main()
