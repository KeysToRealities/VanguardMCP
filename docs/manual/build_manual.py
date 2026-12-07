"""Builds docs/manual/VanGuardMCP-User-Manual.pdf.

    python3 -m venv /tmp/manual-venv && /tmp/manual-venv/bin/pip install reportlab
    /tmp/manual-venv/bin/python docs/manual/build_manual.py

Screenshots: put PNG files in docs/manual/screenshots/ with these names and
rebuild; each replaces the terminal rendering used for that figure.

    claude-answer.png   Claude Code answering a question (e.g. after demo/ask.sh oom)
    mcp-list.png        `claude mcp list` showing vanguard connected
"""

from pathlib import Path

from reportlab.graphics.shapes import Drawing, Line, Polygon, Rect, String
from reportlab.lib import colors
from reportlab.lib.enums import TA_CENTER
from reportlab.lib.pagesizes import letter
from reportlab.lib.styles import ParagraphStyle
from reportlab.lib.units import inch
from reportlab.pdfbase import pdfmetrics
from reportlab.pdfbase.ttfonts import TTFont
from reportlab.platypus import (
    BaseDocTemplate,
    CondPageBreak,
    Frame,
    HRFlowable,
    Image,
    KeepTogether,
    NextPageTemplate,
    PageBreak,
    PageTemplate,
    Paragraph,
    Preformatted,
    Spacer,
    Table,
    TableStyle,
)
from reportlab.platypus.tableofcontents import TableOfContents

# ---------------------------------------------------------------- settings

DEVELOPER = "Keyvaun Herring"
TEAM = "Solo developer"
DATE = "Fall Semester 2026"
MANUAL_VERSION = "1.0"
SOFTWARE_VERSION = "v0.3.0"
REPO = "https://github.com/KeysToRealities/VanguardMCP"
CONTACT_EMAIL = ""  # optional; shown under Support if set

HERE = Path(__file__).resolve().parent
OUT = HERE / "VanGuardMCP-User-Manual.pdf"
SHOTS = HERE / "screenshots"

# ---------------------------------------------------------------- fonts & styles

FONTS = "/usr/share/fonts"
pdfmetrics.registerFont(TTFont("Serif", f"{FONTS}/liberation-serif-fonts/LiberationSerif-Regular.ttf"))
pdfmetrics.registerFont(TTFont("Serif-Bold", f"{FONTS}/liberation-serif-fonts/LiberationSerif-Bold.ttf"))
pdfmetrics.registerFont(TTFont("Serif-Italic", f"{FONTS}/liberation-serif-fonts/LiberationSerif-Italic.ttf"))
pdfmetrics.registerFont(TTFont("Serif-BoldItalic", f"{FONTS}/liberation-serif-fonts/LiberationSerif-BoldItalic.ttf"))
pdfmetrics.registerFont(TTFont("Mono", f"{FONTS}/liberation-mono-fonts/LiberationMono-Regular.ttf"))
pdfmetrics.registerFont(TTFont("Mono-Bold", f"{FONTS}/liberation-mono-fonts/LiberationMono-Bold.ttf"))
pdfmetrics.registerFontFamily("Serif", normal="Serif", bold="Serif-Bold", italic="Serif-Italic", boldItalic="Serif-BoldItalic")
pdfmetrics.registerFontFamily("Mono", normal="Mono", bold="Mono-Bold", italic="Mono", boldItalic="Mono-Bold")

INK = colors.black
MUTED = colors.HexColor("#444444")
ACCENT = colors.black
RULE = colors.HexColor("#bbbbbb")
SOFT = colors.HexColor("#f4f4f4")
TERM_BG = colors.HexColor("#f8f8f8")
TERM_FG = colors.black
WARN_BG = colors.white
WARN_EDGE = colors.black

body = ParagraphStyle("body", fontName="Serif", fontSize=11, leading=15, textColor=INK, spaceAfter=7)
small = ParagraphStyle("small", parent=body, fontSize=9, leading=12.5, textColor=MUTED)
cell = ParagraphStyle("cell", parent=body, fontSize=9.5, leading=12.5, spaceAfter=0)
cell_b = ParagraphStyle("cell_b", parent=cell, fontName="Serif-Bold")
caption = ParagraphStyle("caption", parent=small, alignment=TA_CENTER, spaceBefore=4, spaceAfter=12, fontName="Serif-Italic")
bullet = ParagraphStyle("bullet", parent=body, leftIndent=16, bulletIndent=4, spaceAfter=3, bulletFontName="Serif")
h1 = ParagraphStyle("h1", fontName="Serif-Bold", fontSize=15, leading=19, textColor=INK, spaceBefore=4, spaceAfter=2, textTransform="uppercase")
h2 = ParagraphStyle("h2", fontName="Serif-Bold", fontSize=12.5, leading=16, textColor=INK, spaceBefore=12, spaceAfter=4)
h3 = ParagraphStyle("h3", fontName="Serif-BoldItalic", fontSize=11, leading=15, textColor=INK, spaceBefore=8, spaceAfter=4)
code = ParagraphStyle("code", fontName="Mono", fontSize=8.6, leading=11.4, textColor=INK)
term = ParagraphStyle("term", fontName="Mono", fontSize=7.6, leading=10, textColor=TERM_FG)


def P(text, style=body):
    return Paragraph(text, style)


def C(text):
    """Inline code."""
    return f'<font face="Mono" size="9">{text}</font>'


def bullets(items, style=bullet):
    return [Paragraph(i, style, bulletText="•") for i in items]


def steps(items):
    return [Paragraph(i, bullet, bulletText=f"{n}.") for n, i in enumerate(items, 1)]


def code_block(text):
    pre = Preformatted(text.strip("\n"), code)
    t = Table([[pre]], colWidths=[6.5 * inch])
    t.kind = "code"  # read by build_docx.py
    t.setStyle(TableStyle([
        ("BACKGROUND", (0, 0), (-1, -1), SOFT),
        ("BOX", (0, 0), (-1, -1), 0.5, RULE),
        ("LEFTPADDING", (0, 0), (-1, -1), 8), ("RIGHTPADDING", (0, 0), (-1, -1), 8),
        ("TOPPADDING", (0, 0), (-1, -1), 6), ("BOTTOMPADDING", (0, 0), (-1, -1), 6),
    ]))
    return KeepTogether([t, Spacer(1, 8)])


def wrap(text, width=96):
    out = []
    for line in text.strip("\n").splitlines():
        while len(line) > width:
            cut = line.rfind(" ", 0, width)
            cut = cut if cut > width // 2 else width
            out.append(line[:cut])
            line = "    " + line[cut:].lstrip()
        out.append(line)
    return "\n".join(out)


figure_no = [0]


def figure(flowable, text):
    figure_no[0] += 1
    return KeepTogether([flowable, Paragraph(f"Figure {figure_no[0]}. {text}", caption)])


def terminal(text, title, cap, shot=None):
    """A terminal window showing real output; replaced by a screenshot if one exists."""
    if shot and (SHOTS / shot).exists():
        img = Image(str(SHOTS / shot))
        scale = min(6.5 * inch / img.imageWidth, 4.5 * inch / img.imageHeight)
        img.drawWidth, img.drawHeight = img.imageWidth * scale, img.imageHeight * scale
        return figure(img, cap)
    bar = Paragraph(f"<i>{title}</i>", ParagraphStyle("bar", parent=term, fontName="Serif", fontSize=8.5, textColor=MUTED))
    t = Table([[bar], [Preformatted(wrap(text), term)]], colWidths=[6.5 * inch])
    t.kind, t.title, t.raw = "terminal", title, text
    t.setStyle(TableStyle([
        ("BACKGROUND", (0, 0), (-1, 0), colors.HexColor("#ececec")),
        ("BACKGROUND", (0, 1), (-1, -1), TERM_BG),
        ("BOX", (0, 0), (-1, -1), 0.6, colors.black),
        ("LINEBELOW", (0, 0), (-1, 0), 0.4, RULE),
        ("LEFTPADDING", (0, 0), (-1, -1), 9), ("RIGHTPADDING", (0, 0), (-1, -1), 9),
        ("TOPPADDING", (0, 0), (-1, -1), 5), ("BOTTOMPADDING", (0, 0), (-1, -1), 7),
    ]))
    return figure(t, cap)


def screenshot(name, cap):
    """A screenshot from docs/manual/screenshots/, full text width."""
    img = Image(str(SHOTS / name))
    scale = 6.5 * inch / img.imageWidth
    img.drawWidth, img.drawHeight = img.imageWidth * scale, img.imageHeight * scale
    return figure(img, cap)


def table(rows, widths, header=True):
    data = [[Paragraph(str(c), cell_b if (header and r == 0) else cell) for c in row] for r, row in enumerate(rows)]
    t = Table(data, colWidths=[w * inch for w in widths], repeatRows=1 if header else 0)
    t.kind, t.header = "data", header
    style = [
        ("VALIGN", (0, 0), (-1, -1), "TOP"),
        ("LINEBELOW", (0, 0), (-1, -1), 0.4, RULE),
        ("LEFTPADDING", (0, 0), (-1, -1), 5), ("RIGHTPADDING", (0, 0), (-1, -1), 5),
        ("TOPPADDING", (0, 0), (-1, -1), 4), ("BOTTOMPADDING", (0, 0), (-1, -1), 4),
    ]
    if header:
        style += [("LINEBELOW", (0, 0), (-1, 0), 0.8, colors.black)]
    t.setStyle(TableStyle(style))
    return KeepTogether([t, Spacer(1, 10)])


def note(text, title="Note"):
    t = Table([[Paragraph(f"<b>{title}.</b> {text}", cell)]], colWidths=[6.5 * inch])
    t.kind = "note"
    t.setStyle(TableStyle([
        ("BACKGROUND", (0, 0), (-1, -1), WARN_BG),
        ("LINEBEFORE", (0, 0), (0, -1), 3, WARN_EDGE),
        ("LEFTPADDING", (0, 0), (-1, -1), 9), ("TOPPADDING", (0, 0), (-1, -1), 6),
        ("BOTTOMPADDING", (0, 0), (-1, -1), 6),
    ]))
    return KeepTogether([t, Spacer(1, 10)])


# ---------------------------------------------------------------- diagrams

def _box(d, x, y, w, h, title, sub="", fill=colors.white, edge=colors.black):
    d.add(Rect(x, y, w, h, rx=6, ry=6, fillColor=fill, strokeColor=edge, strokeWidth=0.9))
    d.add(String(x + w / 2, y + h / 2 + (4 if sub else -3), title, fontName="Serif-Bold", fontSize=9.5,
                 fillColor=INK, textAnchor="middle"))
    if sub:
        for i, s in enumerate(sub.split("\n")):
            d.add(String(x + w / 2, y + h / 2 - 9 - 9 * i, s, fontName="Serif", fontSize=7.5,
                         fillColor=MUTED, textAnchor="middle"))


def _arrow(d, x1, y1, x2, y2, label="", above=True):
    d.add(Line(x1, y1, x2, y2, strokeColor=MUTED, strokeWidth=1.1))
    import math
    a = math.atan2(y2 - y1, x2 - x1)
    s = 6
    d.add(Polygon([x2, y2, x2 - s * math.cos(a - 0.4), y2 - s * math.sin(a - 0.4),
                   x2 - s * math.cos(a + 0.4), y2 - s * math.sin(a + 0.4)],
                  fillColor=MUTED, strokeColor=MUTED))
    if label:
        d.add(String((x1 + x2) / 2, (y1 + y2) / 2 + (5 if above else -11), label, fontName="Serif-Italic",
                     fontSize=7.5, fillColor=MUTED, textAnchor="middle"))


def overview_diagram():
    d = Drawing(468, 150)
    w, h, y = 72, 50, 70
    xs = [0, 99, 198, 297, 396]
    names = [("You", "developer"), ("Claude Code", "AI coding agent"), ("MCP server", "Python, read-only"),
             ("SQLite", "sentinel.db"), ("Collector", "Go service")]
    for x, (t, s) in zip(xs, names):
        _box(d, x, y, w, h, t, s, fill=colors.white if t in ("You", "Claude Code") else SOFT)
    _arrow(d, xs[0] + w, y + h / 2, xs[1], y + h / 2, "asks")
    _arrow(d, xs[1] + w, y + h / 2, xs[2], y + h / 2, "stdio")
    _arrow(d, xs[2] + w, y + h / 2, xs[3], y + h / 2, "reads")
    _arrow(d, xs[4], y + h / 2, xs[3] + w, y + h / 2, "writes")
    _box(d, 390, 0, 78, 40, "journald", "kernel + services", fill=colors.white, edge=MUTED)
    _arrow(d, 432, 40, 432, y, "", )
    d.add(String(437, 52, "streams", fontName="Serif-Italic", fontSize=7.5, fillColor=MUTED))
    d.add(String(234, 140, "Your Linux machine", fontName="Serif-Bold", fontSize=8, fillColor=MUTED, textAnchor="middle"))
    d.add(Rect(186, -4, 286, 138, fillColor=None, strokeColor=RULE, strokeDashArray=[3, 3]))
    return d


def architecture_diagram():
    d = Drawing(468, 290)
    # collector column
    d.add(String(80, 280, "Collector (Go)", fontName="Serif-Bold", fontSize=9, fillColor=ACCENT, textAnchor="middle"))
    _box(d, 10, 225, 140, 40, "journald.go", "journalctl -o json --follow", fill=colors.white)
    _box(d, 10, 160, 140, 44, "main.go", "batches · heartbeat · boots\nincident settle (3 s)", fill=colors.white)
    _box(d, 10, 95, 140, 40, "patterns.go", "recognize failures", fill=colors.white)
    _box(d, 10, 30, 140, 40, "cleanup.go", "delete after retention", fill=colors.white)
    _arrow(d, 80, 225, 80, 204)
    # store
    d.add(String(234, 280, "store package → SQLite (WAL)", fontName="Serif-Bold", fontSize=9, fillColor=ACCENT, textAnchor="middle"))
    tables = [("logs", "every line + pattern, boot_id"), ("logs_fts", "full-text index (FTS5)"),
              ("incidents", "grouped failures, summary"), ("boots", "one row per boot, clean?"),
              ("collector_state", "cursor, heartbeat")]
    for i, (t, s) in enumerate(tables):
        _box(d, 170, 222 - i * 48, 128, 40, t, s)
    _arrow(d, 150, 182, 170, 182, "")
    _arrow(d, 150, 115, 170, 147)
    _arrow(d, 150, 50, 170, 100)
    # server column
    d.add(String(388, 280, "MCP server (Python)", fontName="Serif-Bold", fontSize=9, fillColor=ACCENT, textAnchor="middle"))
    _box(d, 318, 225, 140, 40, "server.py", "MCPServer · tools · stdio", fill=colors.white)
    _box(d, 318, 160, 140, 44, "query.py", "query_logs · tail_logs\ntime parsing · formatting", fill=colors.white)
    _box(d, 318, 95, 140, 40, "db.py", "read-only open · freshness", fill=colors.white)
    _arrow(d, 388, 225, 388, 204)
    _arrow(d, 388, 160, 388, 135)
    _arrow(d, 318, 115, 298, 115, "mode=ro")
    _box(d, 318, 30, 140, 40, "Claude Code", "starts the server, calls tools", fill=colors.white, edge=MUTED)
    _arrow(d, 388, 70, 388, 95, "")
    return d


def question_flow_diagram():
    d = Drawing(468, 112)
    labels = [("1. You ask", "“Why does my\nworker keep dying?”"), ("2. Claude decides", "this is a system\nproblem"),
              ("3. Tool call", "query_logs(service=\n\"worker\")"), ("4. Server answers", "incidents, summary,\nwarnings"),
              ("5. Claude explains", "cause + code fix")]
    w, gap = 84, 12
    for i, (t, s) in enumerate(labels):
        x = i * (w + gap)
        _box(d, x, 30, w, 62, t, s, fill=colors.white if i in (0, 4) else SOFT)
        if i:
            _arrow(d, x - gap, 61, x, 61)
    d.add(String(234, 8, "Steps 2–5 happen without you doing anything; Claude may make several tool calls.",
                 fontName="Serif-Italic", fontSize=8, fillColor=MUTED, textAnchor="middle"))
    return d


def demo_diagram():
    d = Drawing(468, 80)
    labels = [("trigger.sh", "starts throwaway\nvgdemo-* service"), ("Kernel / systemd", "kills or fails it"),
              ("Collector", "stores lines,\nbuilds incident"), ("claude -p", "asks the question,\nVanGuard tools only")]
    w, gap = 102, 20
    for i, (t, s) in enumerate(labels):
        x = i * (w + gap)
        _box(d, x, 10, w, 60, t, s)
        if i:
            _arrow(d, x - gap, 40, x, 40)
    return d


# ---------------------------------------------------------------- real outputs (captured Dec 7, 2026)

MCP_LIST = """\
$ claude mcp list
Checking MCP server health...

vanguard: /home/user/VanguardMCP/.venv/bin/python /home/user/VanguardMCP/mcp_server/server.py - √ Connected

$ systemctl --user status vanguard-collector
● vanguard-collector.service - VanGuardMCP log collector (journald -> SQLite)
     Loaded: loaded (~/.config/systemd/user/vanguard-collector.service; enabled; preset: disabled)
     Active: active (running) since Mon 2026-12-07 12:30:13 EST
       Docs: https://github.com/KeysToRealities/VanguardMCP
"""

INCIDENTS = """\
query_logs(since="7d")

13 incidents since Nov 30 12:31 (7 days ago).

3 incidents · oom_kill · vgdemo-oom.service · latest Dec 7 12:15 (15 min ago), every ~16 min (#56, #55, #54)
vgdemo-oom.service: python3 (pid 166554) was killed for running out of memory at its 64 MB memory limit, using 64 MB; result oom-kill.
Details: anon rss kb 65272, exit status 9/KILL, folded lines 114, killer kernel, memory limit kb 65536, scope cgroup

5 incidents · service_failed · gdm.service · latest Dec 5 20:21 (1 day ago), every ~19 h (#52, #51, #49, #47, #45)
gdm.service failed; result exit-code, exit status 1/FAILURE. Last output: "Gdm: Failed to list cached users: GDBus.Error:org.freedesktop.DBus.Error.NoReply: Remote peer disconnected"

For one incident's log lines and kernel report: query_logs(incident=<number>).
"""

LINES = """\
query_logs(since="boot", severity="error", lines=True, limit=5)

5 log lines at error or worse since Dec 6 11:51 (1 day ago), newest first; there are more (narrow the time, service or text, or raise limit).
Dec 7 12:15:53 error   kernel: Memory cgroup out of memory: Killed process 166554 (python3) total-vm:651604kB, anon-rss:65272kB ... [incident #56]
Dec 7 12:15:22 error   kernel: Memory cgroup out of memory: Killed process 166011 (python3) total-vm:651604kB, anon-rss:65232kB ... [incident #55]
Dec 7 11:42:27 error   kernel: Memory cgroup out of memory: Killed process 153790 (python3) total-vm:651604kB, anon-rss:65276kB ... [incident #54]
Dec 7 09:45:36 error   wpa_supplicant.service: wpa_supplicant: nl80211: kernel reports: BSS not found in scan results
Dec 7 09:45:32 error   gdm.service: gdm: GLib: Source ID 88 was not found when attempting to remove it
"""

TAIL = """\
tail_logs(count=4, severity="warning")

Last 4 log lines at warning or worse, oldest first (Dec 7 12:30 (1 min ago) to 12:31:11):
Dec 7 12:30:11 warning org.gnome.Shell@user.service: gnome-shell: meta_window_set_stack_position_no_sync: assertion 'window->stack_position >= 0' failed
Dec 7 12:30:55 warning org.gnome.Shell@user.service: gnome-shell: meta_window_set_stack_position_no_sync: assertion 'window->stack_position >= 0' failed
Dec 7 12:31:11 warning org.gnome.Shell@user.service: gnome-shell: meta_window_set_stack_position_no_sync: assertion 'window->stack_position >= 0' failed
Dec 7 12:31:11 warning org.gnome.Shell@user.service: gnome-shell: meta_window_set_stack_position_no_sync: assertion 'window->stack_position >= 0' failed
"""

STALE = """\
tail_logs(count=3)        # collector stopped for 10 minutes

Warning: the collector last ran Dec 7 12:21 (10 min ago). Nothing after that is recorded. Start it with `systemctl --user start vanguard-collector` (see the README for first-time setup).
Last 3 log lines at info or worse, oldest first (Dec 7 12:30 (1 min ago) to 12:31:11):
...
"""

DEMO = """\
$ demo/ask.sh oom --watch

> OOM kill: allocate 400 MB inside a service limited to 64 MB
  The kernel's OOM killer will stop it. Watch for OOM KILL from the kernel.
  done

> Waiting for the collector to record it

> Asking Claude Code: My vgdemo-oom service keeps dying. Why?
  (allowed tools: query_logs and tail_logs only)

  → query_logs(service='vgdemo-oom', since='1h')

(Claude Code's answer follows: the service was OOM-killed by the kernel at its 64 MB memory limit.)
"""

# ---------------------------------------------------------------- page decoration


STATEMENT = "“This project or part of this project was developed as part of the SD Capstone course at GGC under Dr. B.”"


def title_page(canvas, doc):
    """The course statement, centered at the bottom of the cover."""
    w = 4.6 * inch  # two even lines
    y = 1.1 * inch
    text = Paragraph(f"<i>{STATEMENT.replace('Dr. B.', 'Dr.&nbsp;B.')}</i>",
                     ParagraphStyle("statement", parent=body, alignment=TA_CENTER))
    text.wrap(w, inch)
    text.drawOn(canvas, (letter[0] - w) / 2, y)


def normal_page(canvas, doc):
    canvas.saveState()
    w, h = letter
    canvas.setStrokeColor(RULE)
    canvas.setLineWidth(0.5)
    canvas.line(inch, h - 0.7 * inch, w - inch, h - 0.7 * inch)
    canvas.line(inch, 0.7 * inch, w - inch, 0.7 * inch)
    canvas.setFont("Serif", 8.5)
    canvas.setFillColor(MUTED)
    canvas.drawString(inch, h - 0.6 * inch, "VanGuardMCP User Manual")
    canvas.drawRightString(w - inch, h - 0.6 * inch, f"Manual v{MANUAL_VERSION} · software {SOFTWARE_VERSION}")
    canvas.drawString(inch, 0.5 * inch, DATE)  # build_docx.py mirrors this header and footer
    canvas.drawRightString(w - inch, 0.5 * inch, f"Page {doc.page - 1}")
    canvas.restoreState()


class Manual(BaseDocTemplate):
    def __init__(self, filename):
        super().__init__(filename, pagesize=letter, leftMargin=inch, rightMargin=inch,
                         topMargin=0.95 * inch, bottomMargin=0.95 * inch,
                         title="VanGuardMCP User Manual", author=DEVELOPER,
                         subject="User manual and developer guide for VanGuardMCP")
        frame = Frame(self.leftMargin, self.bottomMargin, self.width, self.height, id="f")
        self.addPageTemplates([PageTemplate("title", [frame], onPage=title_page),
                               PageTemplate("normal", [frame], onPage=normal_page)])
        self._heading_no = 0

    def afterFlowable(self, flowable):
        if not isinstance(flowable, Paragraph) or flowable.style.name not in ("h1", "h2"):
            return
        text = flowable.getPlainText()
        level = 0 if flowable.style.name == "h1" else 1
        key = f"h{self._heading_no}"
        self._heading_no += 1
        self.canv.bookmarkPage(key)
        self.canv.addOutlineEntry(text, key, level=level, closed=level > 0)
        self.notify("TOCEntry", (level, text, self.page - 1, key))

    def handle_documentBegin(self):
        self._heading_no = 0
        super().handle_documentBegin()


# ---------------------------------------------------------------- content


def build():
    s = []

    # ---- title page (styled like the resume header)
    def center(**kw):
        return ParagraphStyle("c", **{"fontName": "Serif", "alignment": TA_CENTER, "textColor": INK, **kw})
    s += [Spacer(1, 1.4 * inch),
          P("VanGuardMCP", center(fontName="Serif-Bold", fontSize=34, leading=40)),
          P("<i>System Logs for AI Coding Agents | User Manual and Developer Guide</i>", center(fontSize=13, leading=18)),
          Spacer(1, 4),
          P(f"{TEAM}: {DEVELOPER} &nbsp;|&nbsp; {DATE} &nbsp;|&nbsp; Software {SOFTWARE_VERSION} &nbsp;|&nbsp; Manual {MANUAL_VERSION}",
            center(fontSize=11, leading=15)),
          P(f'<link href="{REPO}" color="blue"><u>{REPO.removeprefix("https://")}</u></link>', center(fontSize=11, leading=15)),
          HRFlowable(width="100%", thickness=0.8, color=colors.black, spaceBefore=10, spaceAfter=18),
          ]
    s += [NextPageTemplate("normal"), PageBreak()]

    # ---- table of contents
    toc = TableOfContents()
    toc.levelStyles = [
        ParagraphStyle("toc1", fontName="Serif-Bold", fontSize=10.5, leading=14, leftIndent=0, spaceBefore=5, textColor=INK),
        ParagraphStyle("toc2", fontName="Serif", fontSize=9.5, leading=12.2, leftIndent=18, textColor=INK),
    ]
    toc.dotsMinLevel = 0
    s += [P("Table of Contents", ParagraphStyle("toch", parent=h1)), P("Every entry is a link. The PDF also has bookmarks for each section.", small),
          toc, PageBreak()]

    # ---- 1 Introduction
    s += [P("1. Introduction", h1), P("1.1 What VanGuardMCP is", h2),
          P("VanGuardMCP gives an AI coding agent, Claude Code, access to a Linux machine's system logs. "
            "A coding agent can read your source code, but not your kernel. When a program is killed for using "
            "too much memory, crashes with a segmentation fault, cannot get its network port, runs out of disk, or "
            "the whole machine loses power, the evidence is in the system logs, not in the code. Without that "
            "evidence the agent guesses. With VanGuardMCP it looks the answer up."),
          P("It works through the <b>Model Context Protocol (MCP)</b>, an open standard that lets AI assistants call "
            "tools provided by other programs. VanGuardMCP provides two such tools, and Claude Code decides on its "
            "own when to use them."),
          P("1.2 Purpose and intended audience", h2),
          P("VanGuardMCP is for anyone who runs software on Linux and uses Claude Code to work on it:"),
          *bullets([
              "<b>Developers</b> debugging services that crash, restart in a loop, or fail to start.",
              "<b>Students and hobbyists</b> running projects on a laptop or a small cloud server.",
              "<b>Operators</b> who want a plain-language summary of what has failed on a machine recently.",
          ]),
          P("Chapters 2 to 7 are written for users and need no programming knowledge beyond typing commands into a "
            "terminal. Chapter 8 is for developers who want to maintain or extend the project."),
          P("1.3 Key features", h2),
          *bullets([
              "<b>Always recording.</b> A small background service records the kernel's and every service's log "
              "lines into a local database, whether or not an agent is connected.",
              "<b>Recognizes failures.</b> Out-of-memory kills, segfaults, core dumps, failed services, ports already "
              "in use, full disks, and unclean shutdowns are detected as they happen.",
              "<b>Plain-language incidents.</b> The many lines of each failure are grouped into one incident with a "
              "one-sentence summary, for example <i>“python3 was killed for running out of memory at its 512 MB "
              "memory limit.”</i> Repeats are grouped with how often they happen.",
              "<b>Two tools for the agent.</b> " + C("query_logs") + " answers “what went wrong?”; "
              + C("tail_logs") + " answers “what is happening right now?”.",
              "<b>Boot tracking.</b> Knows which boot each line came from, and flags boots that ended without a "
              "normal shutdown.",
              "<b>Honest about gaps.</b> Every answer warns when the data may be incomplete, for example when the "
              "collector has stopped.",
              "<b>Safe and fast.</b> The agent's side can only read the database, never change it or the system. "
              "Every query answers in under 20 milliseconds, even with a million stored lines.",
          ]),
          P("1.4 How it works", h2),
          P("VanGuardMCP has two programs that share one database file:"),
          figure(overview_diagram(), "The parts of VanGuardMCP and how a question flows through them."),
          *bullets([
              "The <b>collector</b> (written in Go) runs in the background all the time. It reads journald, the "
              "systemd logging system that holds both kernel and service messages, and writes every line into "
              "a SQLite database, recognizing failures as they arrive.",
              "The <b>MCP server</b> (written in Python) is started by Claude Code when needed. It opens the "
              "database read-only and answers the agent's tool calls.",
          ]),
          PageBreak()]

    # ---- 2 System requirements
    s += [P("2. System Requirements", h1), P("2.1 Hardware", h2),
          table([
              ["Item", "Requirement", "Measured on the development laptop"],
              ["Processor", "Any 64-bit x86 (amd64) or ARM (arm64) processor", "x86_64"],
              ["Memory", "About 15 MB free for the collector", "12 MB resident"],
              ["Disk", "About 100 MB for a week of logs on a typical desktop; more on busy servers",
               "64 MB for 7 days (≈37,000 lines)"],
              ["Network", "Only for installation and for Claude Code itself", "—"],
          ], [1.1, 2.9, 2.5]),
          P("2.2 Software", h2),
          table([
              ["Software", "Version", "Used for"],
              ["Linux with systemd", "Any current distribution", "journald provides the logs. Developed and tested on Fedora Linux 44; "
               "the demo also handles Ubuntu's crash reporter."],
              ["Go", "1.26 or newer", "Building the collector"],
              ["Python", "3.12 or newer", "Running the MCP server"],
              ["mcp (Python package)", "2.3.0", "The MCP protocol; installed automatically from requirements.txt"],
              ["An MCP-compatible AI agent", "Any client that runs local (stdio) MCP servers",
               "The agent that uses the tools. Built with Claude Code; it should work with any agent that supports "
               "MCP, such as Claude Desktop, Cursor, VS Code with GitHub Copilot, Codex CLI and Gemini CLI."],
              ["git", "Any", "Downloading the project"],
          ], [1.6, 1.6, 3.3]),
          P("No web browser, database server or administrator account is needed. Everything runs under your own "
            "Linux user account."),
          PageBreak()]

    # ---- 3 Installation
    s += [P("3. Installation Instructions", h1),
          P("Installation takes about ten minutes. Run each command in a terminal. Lines starting with "
            + C("#") + " are comments and do not need to be typed."),
          P("3.1 Install the prerequisites", h2),
          P("On Fedora:"), code_block("sudo dnf install golang python3 git"),
          P("On Ubuntu or Debian (use a Go 1.26+ package or the installer from go.dev if your release is older):"),
          code_block("sudo apt install golang python3 python3-venv git"),
          P("Install Claude Code by following the instructions at " + C("claude.com/claude-code") +
            ", then run " + C("claude") + " once and sign in."),
          P("3.2 Download VanGuardMCP", h2),
          code_block(f"git clone {REPO}.git\ncd VanguardMCP"),
          P("3.3 Install the collector as a background service", h2),
          P("The collector runs as a systemd <i>user</i> service, so it does not need root. It restarts by itself if "
            "it ever crashes and starts automatically when you log in."),
          code_block("""\
cd collector
go build -o ~/.local/bin/vanguard-collector ./cmd/collector
mkdir -p ~/.config/systemd/user
cp vanguard-collector.service ~/.config/systemd/user/
systemctl --user daemon-reload
systemctl --user enable --now vanguard-collector
cd .."""),
          P("Recommended, once:"),
          code_block("""\
# see every system service's logs, not only your own (log out and back in afterwards)
sudo usermod -aG systemd-journal "$USER"
# keep recording while you are logged out, and from the moment the machine boots
loginctl enable-linger "$USER\""""),
          P("3.4 Set up the MCP server", h2),
          P("From the " + C("VanguardMCP") + " folder:"),
          code_block("python3 -m venv .venv\n.venv/bin/pip install -r requirements.txt"),
          P("3.5 Connect it to Claude Code", h2),
          code_block('claude mcp add vanguard -s user -- "$PWD/.venv/bin/python" "$PWD/mcp_server/server.py"'),
          P(C("-s user") + " makes the tools available in every project. " + C("$PWD") + " fills in the full path, "
            "which is required because Claude Code starts the server from whatever folder you are working in."),
          P("3.6 Check the installation", h2),
          P("Both commands below should show what the next figure shows. Then <b>start a new Claude Code session</b>; a session "
            "that was already open does not see newly added servers."),
          code_block("claude mcp list\nsystemctl --user status vanguard-collector"),
          ]
    s += [terminal(MCP_LIST, "Terminal", "A working installation: the server is connected and the collector is running.",
                   shot="mcp-list.png"),
          PageBreak()]

    # ---- 4 Getting started
    s += [P("4. Getting Started", h1), P("4.1 Launching the application", h2),
          P("There is nothing to launch by hand and no login screen:"),
          *bullets([
              "The <b>collector</b> started during installation and starts again automatically after every reboot or "
              "login. It never needs your attention.",
              "The <b>MCP server</b> is started by Claude Code in the background whenever a session begins.",
              "<b>Access control</b> is your Linux user account: the tools can only read what your account is allowed "
              "to read, and the database lives in your home folder at " + C("~/.local/state/vanguard/sentinel.db") + ".",
          ]),
          P("To begin, open a terminal in any project folder and run " + C("claude") + "."),
          P("4.2 The main interface", h2),
          P("VanGuardMCP has no window of its own. Its interface is the Claude Code conversation: you ask questions in "
            "plain English, and Claude calls VanGuardMCP's tools when the question is about something the code alone "
            "cannot explain. Each tool call appears in the conversation with its arguments, so you can always see "
            "what was looked up."),
          figure(question_flow_diagram(), "What happens when you ask Claude Code about a failure."),
          P("Figure 4 shows a real answer. Asked what had happened during the session, Claude Code used "
            "VanGuardMCP to read the log lines since 12:15, found both demo OOM kills (incidents #55 and #56), "
            "and grouped the routine system activity around them."),
          screenshot("claude-session.png",
                     "Claude Code answering from VanGuardMCP's logs: two OOM kills from the demo, everything else routine."),
          P("4.3 Your first question", h2),
          *steps([
              "Start a new session with " + C("claude") + ".",
              "Ask: <i>“What has failed on this machine in the last week?”</i>",
              "Claude calls " + C('query_logs(since="7d")') + " and summarizes the incidents it finds.",
              "Ask a follow-up about any of them, for example <i>“Tell me more about the gdm failures.”</i>",
          ]),
          note("A brand-new installation has recorded nothing yet, so the first answer may be “No incidents”. "
               "Section 5.7 shows how to create a harmless test failure.", "Tip"),
          PageBreak()]

    # ---- 5 Feature guide
    s += [P("5. Feature-by-Feature Guide", h1),
          P("You never type tool calls yourself; Claude writes them. They are shown here so you can recognize them "
            "in the conversation and know what to ask for. All figures in this chapter are real output captured "
            "on the development laptop."),
          P("5.1 Finding out what went wrong", h2),
          P("<b>Use when:</b> a program crashed, was killed, restarts in a loop, or will not start."),
          *steps([
              "Describe the symptom and name the service if you know it: <i>“My worker service keeps dying. Why?”</i>",
              "Claude calls " + C("query_logs") + ", usually with " + C("service") + " and a time range.",
              "The answer lists incidents, newest first. Repeats of the same failure are grouped, with how often "
              "they happen (“every ~19 h”) and their incident numbers.",
              "Claude explains the cause and, when it is in your code, suggests a fix.",
          ]),
          terminal(INCIDENTS, "query_logs: incidents", "Incidents grouped by kind and service."),
          P("Incident kinds:", h3),
          table([
              ["Kind", "Meaning"],
              [C("oom_kill"), "The kernel or systemd-oomd killed a process for using too much memory, including the "
               "memory limit and usage."],
              [C("segfault"), "A process crashed by touching memory it may not use."],
              [C("core_dump"), "A process crashed and systemd-coredump saved a dump."],
              [C("service_failed"), "systemd gave up on a service, with its exit status and its own last output "
               "(for example a Python error). Port-in-use and disk-full causes are named when found."],
              [C("unclean_shutdown"), "The machine went down without a normal shutdown: a kernel panic, freeze, power "
               "loss, or dead battery."],
          ], [1.4, 5.1]),
          P("5.2 Looking at one incident in full", h2),
          *steps([
              "Note the incident number in an answer, for example <b>#56</b>.",
              "Ask: <i>“Show me incident 56 in full.”</i>",
              "Claude calls " + C("query_logs(incident=56)") + " and receives its details, every log line linked to "
              "it, and the folded kernel report (the kernel's long OOM report is kept here instead of in the log).",
          ]),
          P("5.3 Searching log lines", h2),
          P("<b>Use when:</b> there is no incident, but you want to see warnings or errors, or find a particular message."),
          *steps([
              "Ask, for example: <i>“Show me errors since I booted”</i> or <i>“Search the logs for ‘connection refused’ "
              "in the last hour.”</i>",
              "Claude calls " + C("query_logs") + " with " + C("lines=True") + ", a " + C("severity") +
              " such as " + C("error") + ", and/or " + C("text") + ".",
              "Lines are listed newest first. Lines that belong to an incident are marked with its number.",
          ]),
          terminal(LINES, "query_logs: log lines", "Errors since the current boot started, with incident links."),
          P("5.4 Watching what is happening now", h2),
          P("<b>Use when:</b> you just restarted something and want to see what it is doing."),
          *steps([
              "Ask: <i>“I just restarted nginx. What is it logging?”</i>",
              "Claude calls " + C("tail_logs") + " with the service name.",
              "The newest lines are shown oldest to newest, like " + C("tail -f") + ". Recent failures in that span "
              "are listed first.",
          ]),
          terminal(TAIL, "tail_logs", "The newest warnings on the machine."),
          P("5.5 Reboots and unclean shutdowns", h2),
          *bullets([
              "Ask <i>“Did my machine crash or lose power this week?”</i> Claude looks for " + C("unclean_shutdown") +
              " incidents, which include the last lines logged before the machine went down and how long it stayed down.",
              "Ask about <i>“since I booted”</i> and Claude uses " + C('since="boot"') + " to limit any search to the "
              "current boot.",
          ]),
          P("5.6 Freshness warnings", h2),
          P("If the data may be incomplete, every answer starts with a warning, and Claude tells you about it:"),
          *bullets([
              "<b>Collector stopped:</b> no heartbeat for over 2 minutes (the collector writes one every 30 seconds).",
              "<b>No kernel messages:</b> none stored for a day while other lines keep arriving, usually because your "
              "account cannot read the system journal (see section 3.3).",
          ]),
          terminal(STALE, "tail_logs: collector stopped", "The warning shown when the collector has stopped."),
          P("To test it yourself: stop the collector with " + C("systemctl --user stop vanguard-collector") +
            ", wait more than 2 minutes, ask Claude a question, then start it again with " +
            C("systemctl --user start vanguard-collector") + ". Nothing is lost while it is stopped; it catches up "
            "on start."),
          P("5.7 Running the demonstration", h2),
          P("The demo sets off a real but harmless failure inside a throwaway service named " + C("vgdemo-*") +
            ", then asks Claude Code about it. Claude is only allowed VanGuardMCP's two tools, so its answer must "
            "come from the logs."),
          figure(demo_diagram(), "What demo/ask.sh does."),
          *steps([
              "From the " + C("VanguardMCP") + " folder, run " + C("demo/ask.sh oom --watch") + ". Other failures: "
              + C("segfault") + ", " + C("fail") + ", " + C("port") + ", " + C("disk") + ", " + C("exception") + ".",
              "Watch the tool calls appear (" + C("→ query_logs(...)") + "), then Claude's explanation.",
              "Afterwards, remove the demo's entries with " + C("demo/cleanup.sh") + ".",
          ]),
          terminal(DEMO, "demo/ask.sh", "The end-to-end demo: a real OOM kill, then Claude Code's diagnosis.",
                   shot="claude-answer.png"),
          note("Each demo run is one Claude Code request on your account.", "Note"),
          P("5.8 Managing the collector", h2),
          table([
              ["Task", "Command"],
              ["Check it is running", C("systemctl --user status vanguard-collector")],
              ["See its own messages", C("journalctl --user -u vanguard-collector -f")],
              ["Stop / start / restart", C("systemctl --user stop|start|restart vanguard-collector")],
              ["Turn off autostart", C("systemctl --user disable --now vanguard-collector")],
              ["Install a new version", "Rerun the " + C("go build") + " line from 3.3, then restart"],
          ], [1.9, 4.6]),
          P("Logs are kept for 7 days. To change that, edit " + C("-retention 168h") + " in "
            + C("~/.config/systemd/user/vanguard-collector.service") + ", then run "
            + C("systemctl --user daemon-reload") + " and restart."),
          P("5.9 Tool reference", h2),
          table([
              ["Argument", "Tool", "Meaning"],
              [C("since") + ", " + C("until"), "query_logs", "Time range: " + C('"30m"') + ", " + C('"6h"') + ", "
               + C('"2d"') + ", " + C('"boot"') + ", or a local time such as " + C('"2026-12-07 14:00"') + ". Default: last 24 h."],
              [C("service"), "both", "A systemd unit, with or without " + C(".service")],
              [C("kind"), "query_logs", "One incident kind from 5.1"],
              [C("severity"), "both", C("emerg") + " … " + C("error") + ", " + C("warning") + ", " + C("notice")
               + ", " + C("info") + ", " + C("debug") + "; includes everything more severe"],
              [C("text"), "query_logs", "Lines containing all of these words"],
              [C("lines"), "query_logs", "Show log lines instead of incidents"],
              [C("limit"), "query_logs", "How many results (default 20, at most 200)"],
              [C("incident"), "query_logs", "One incident in full, by number"],
              [C("count"), "tail_logs", "How many lines (default 50, at most 500)"],
          ], [1.4, 1.0, 4.1]),
          PageBreak()]

    # ---- 6 AI features
    s += [P("6. AI Features", h1),
          P("VanGuardMCP is an AI feature: it exists to give an AI agent evidence it could not otherwise see. "
            "The AI itself is Claude Code; VanGuardMCP provides the tools and the instructions that tell Claude when "
            "to use them."),
          P("6.1 How to use it", h2),
          *bullets([
              "Ask in plain words. You do not need to mention VanGuardMCP or the tools.",
              "Claude uses the tools for problems from outside the code: kills, crashes, memory, ports, disks, "
              "services and reboots. For logic bugs (wrong output, exceptions your code raises) it reads the code instead.",
              "You can always see each tool call and its arguments in the conversation.",
          ]),
          P("6.2 Tips for accurate results", h2),
          *bullets([
              "<b>Name the service</b> when you know it (“my api service”), so the search is narrow.",
              "<b>Say when</b> it happened (“last night”, “since the reboot”, “in the last hour”).",
              "<b>Describe the symptom</b>, not your guess: “keeps dying” is better than “has a memory leak”.",
              "<b>Ask for evidence</b>: “Show me the log lines for that incident.”",
              "If Claude answers from the code alone, ask it directly to <i>check the system logs</i>.",
          ]),
          P("6.3 Limitations", h2),
          *bullets([
              "<b>Only what was logged.</b> A failure that writes nothing to the journal cannot be found, and nothing "
              "from before the collector was installed is available.",
              "<b>Seven days of history</b> by default (see 5.8).",
              "<b>Your account's view.</b> Without the " + C("systemd-journal") + " group, system services and kernel "
              "messages may be missing; the kernel warning in 5.6 points this out.",
              "<b>Shutdown noise.</b> Some desktop services fail every time the machine shuts down (on GNOME, "
              + C("gdm.service") + " is common). These are reported like any other failure and are usually harmless.",
              "<b>Read-only.</b> The tools explain problems; they cannot restart services or change anything. Claude "
              "may suggest commands for you to run.",
              "<b>The AI can be wrong.</b> Claude interprets the evidence; check its conclusion against the log lines "
              "it cites, especially before making changes to a production system.",
          ]),
          note("Tool results become part of your Claude Code conversation, so log lines Claude reads are sent to "
               "the model like any other conversation content. The database itself never leaves your machine.",
               "Privacy"),
          PageBreak()]

    # ---- 7 Troubleshooting
    s += [P("7. Troubleshooting & FAQs", h1), P("7.1 Common problems", h2),
          table([
              ["Problem", "Likely cause", "Fix"],
              [C("claude mcp list") + " shows vanguard as failed", "Wrong path, or the virtual environment was not created",
               "Run " + C("claude mcp remove vanguard -s user") + " and repeat 3.4 and 3.5 from the "
               + C("VanguardMCP") + " folder"],
              ["Claude does not seem to have the tools", "The session was open before the server was added",
               "Start a new Claude Code session"],
              ["“No VanGuardMCP database at …”", "The collector has never run, or " + C("VANGUARD_DB") + " points elsewhere",
               C("systemctl --user start vanguard-collector") + ", then check its status"],
              ["“made by an older collector (schema version …)”", "The collector is older than the server",
               "Rebuild and restart the collector (5.8); it upgrades the database on start"],
              ["“Warning: the collector last ran …”", "The collector is stopped or crashed",
               C("systemctl --user status vanguard-collector") + " and " + C("journalctl --user -u vanguard-collector")],
              ["“Warning: no kernel messages …”", "Your account cannot read the system journal",
               C('sudo usermod -aG systemd-journal "$USER"') + ", then log out and in"],
              ["Recording stops when you log out", "Lingering is off", C('loginctl enable-linger "$USER"')],
              ["Ubuntu shows a crash pop-up during the demo", "Ubuntu's crash reporter", "Harmless; the demo's segfault is intentional"],
          ], [1.9, 2.0, 2.6]),
          P("7.2 Frequently asked questions", h2),
          P("<b>Does VanGuardMCP change my system?</b> No. The collector only reads the journal and writes its own "
            "database in your home folder; the MCP server opens that database read-only."),
          P("<b>Does my data leave my machine?</b> The database does not. Lines Claude reads through the tools are "
            "part of your Claude conversation (see 6.3)."),
          P("<b>Can I use it with other AI assistants?</b> Yes, with any MCP client that can start a local stdio "
            "server on the same Linux machine: configure it to run " + C(".venv/bin/python mcp_server/server.py") +
            " with full paths. It should work with any agent that supports MCP. Some clients ignore the server's usage instructions, so their agent may need to be asked to check the "
            "system logs. The " + C("demo/ask.sh") + " script works with Claude Code only."),
          P("<b>How much disk space does it use?</b> On the development laptop, 64 MB for 7 days. Old lines are "
            "deleted every hour."),
          P("<b>Does stopping the collector lose logs?</b> No. On start it resumes from where it stopped, "
            "without duplicates, as long as journald still has the lines."),
          P("7.3 Tips for best performance", h2),
          *bullets([
              "Ask with a service name and a time range; narrow questions are answered faster and fit more detail.",
              "Keep the default retention unless you need longer history; a smaller database is quicker to search.",
              "Every query was measured under 20 ms with a million lines, so speed is rarely a concern on a single machine.",
          ]),
          PageBreak()]

    # ---- 8 Developer guidance
    s += [P("8. Future Developer Guidance", h1), P("8.1 Architecture overview", h2),
          P("Two independent programs share one SQLite file in WAL mode, so the server can read while the collector "
            "writes. They never talk to each other directly; the database schema is the contract between them."),
          figure(architecture_diagram(), "Modules and data flow."),
          *bullets([
              "<b>Write path:</b> journalctl streams JSON; the collector normalizes each entry, tags known failures, "
              "and inserts batches in one transaction together with the journal cursor, so a restart resumes exactly "
              "where it stopped. A failure's lines are grouped into an incident once they have been quiet for 3 s.",
              "<b>Read path:</b> each tool call opens the database read-only, checks the schema version and the "
              "heartbeat, runs indexed queries, and returns plain text sized for an agent's context.",
          ]),
          P("8.2 Technology stack and versions", h2),
          table([
              ["Component", "Technology", "Version / notes"],
              ["Collector", "Go", "1.26; standard library plus one dependency"],
              ["Database driver", "modernc.org/sqlite", "Pure Go (no cgo); WAL, FTS5"],
              ["Log source", "systemd journald", "journalctl -o json --follow"],
              ["MCP server", "Python + mcp SDK", "Python 3.12+; mcp 2.3.0 (MCPServer, stdio)"],
              ["Lint / format", "gofmt, go vet, golangci-lint; ruff", "ruff 0.17.6"],
              ["Tests", "go test (race detector); pytest", "pytest 9.2.0"],
              ["CI", "GitHub Actions", "Jobs go and python, both required on main"],
              ["Deploy (deferred)", "AWS CodeDeploy", "deploy/appspec.yml and scripts for the collector"],
          ], [1.4, 2.2, 2.9]),
          P("8.3 Key modules", h2),
          table([
              ["Path", "Responsibility"],
              [C("collector/cmd/collector/main.go"), "Startup, flags, batching, heartbeat, kernel tracking, boot judging, incident timer"],
              [C("collector/internal/journald/"), "Runs journalctl, parses JSON entries, lists boots, reads a boot's last lines"],
              [C("collector/internal/patterns/"), "Recognizes failures in a message and extracts details (pid, memory, port…)"],
              [C("collector/internal/store/store.go"), "Schema and migrations, batch inserts, cursor, heartbeat state, retention"],
              [C("collector/internal/store/incidents.go"), "Groups a failure's lines into incidents and writes summaries"],
              [C("collector/internal/store/boots.go"), "Boot table, clean/unclean judgement, backfill of older rows"],
              [C("collector/internal/cleanup/"), "Periodic deletion of rows older than the retention window"],
              [C("mcp_server/server.py"), "MCP server, tool definitions and descriptions, agent instructions"],
              [C("mcp_server/query.py"), "Time parsing, queries, grouping and formatting of answers"],
              [C("mcp_server/db.py"), "Read-only connection, schema check, freshness warnings"],
              [C("mcp_server/tests/"), "Unit, protocol (real stdio client) and opt-in 1M-row speed tests"],
              [C("demo/"), "Failure triggers, live viewer, end-to-end demo, cleanup"],
              [C(".github/workflows/ci.yml"), "CI for both programs"],
          ], [3.0, 3.5]),
          P("Database tables:", h3),
          table([
              ["Table", "Contents"],
              [C("logs"), "One row per journal line: time (µs), severity 0–7, source, unit, message, pattern, details JSON, incident_id, boot_id"],
              [C("logs_fts"), "FTS5 full-text index on message, kept in sync by triggers"],
              [C("incidents"), "kind, unit, start/end time, summary, details JSON, folded report"],
              [C("boots"), "One row per boot: first/last time, entries, state (clean, unclean, unknown)"],
              [C("collector_state"), "Key/value: journal cursor, heartbeat_at, newest_entry_at, last_kernel_at"],
          ], [1.4, 5.1]),
          P("The schema version is " + C("PRAGMA user_version") + " (currently 4). The collector migrates older "
            "databases on start; the server refuses versions below 3 with a clear message."),
          P("8.4 Setting up a development environment", h2),
          code_block("""\
git clone https://github.com/KeysToRealities/VanguardMCP.git && cd VanguardMCP
python3 -m venv .venv
.venv/bin/pip install -r requirements.txt -r requirements-dev.txt

# collector
cd collector && go vet ./... && go test -race ./... && cd ..
# MCP server
.venv/bin/ruff check mcp_server && .venv/bin/ruff format --check mcp_server
.venv/bin/python -m pytest -q mcp_server
# 1,000,000-row speed suite (about 70 s, not run in CI)
VANGUARD_SPEED=1 .venv/bin/python -m pytest -q mcp_server/tests/test_speed.py -s
# after changing the schema, regenerate the file the Python tests use
cd collector && UPDATE_SCHEMA=1 go test ./internal/store -run TestSchemaFileForMCPServer"""),
          P("Run a second collector against a test database with " + C("-db /tmp/test.db") + "; never point a "
            "second collector at the service's database. Point the server at it with " + C("VANGUARD_DB") + "."),
          P("8.5 Workflow", h2),
          *bullets([
              "Work on a branch and open a pull request into " + C("main") + "; direct pushes are blocked.",
              "Both CI checks, " + C("go") + " and " + C("python") + ", must pass, and the branch must be up to date with "
              + C("main") + ".",
              "A Go test generates " + C("mcp_server/tests/schema.sql") + " and fails if it is out of date, so a "
              "collector schema change cannot silently break the server's tests.",
              "Releases are tags on " + C("main") + " (" + C("v0.3.0") + "), with GitHub release notes.",
          ]),
          P("8.6 Known issues and technical debt", h2),
          *bullets([
              "<b>End-of-boot gap.</b> About the last second of each boot is never stored: when the collector resumes "
              "from its cursor after a reboot, journalctl moves on to the new boot. Boot judging reads journald "
              "directly and is not affected, but a failure during shutdown can be missed.",
              "<b>Shutdown noise.</b> Desktop services that fail at every shutdown appear as incidents.",
              "<b>Short-lived programs.</b> Lines from processes that exit very quickly can lack their service name.",
              "<b>Speed suite not in CI.</b> The million-row test is opt-in because of its run time.",
              "<b>AWS deployment deferred.</b> CodeDeploy files exist for the collector only; the pipeline is not finished.",
          ]),
          P("8.7 Suggestions for future improvements", h2),
          *bullets([
              "Mark incidents that happen during a shutdown, and show them last or grouped as expected behaviour.",
              "Resume by time after a reboot and skip lines already stored, closing the end-of-boot gap.",
              "A weekly scheduled CI run of the speed suite.",
              "Finish the AWS deployment, so the collector runs on a cloud server and the agent can query it.",
              "<b>Windows and macOS support.</b> Today the collector reads systemd's journald, which only exists on "
              "Linux. The MCP server and database already work anywhere Python and SQLite run, so most of the work is "
              "a new log source for the collector: the unified log on macOS (" + C("log stream --style ndjson") + ") "
              "and the Windows Event Log (System and Application channels, through the Event Log API). Each needs "
              "its own failure patterns (for example macOS jetsam memory kills and crash reports, Windows "
              "application crashes and Service Control Manager failures), a background service definition "
              "(a launchd agent on macOS, a Windows service), and platform default paths for the database.",
              "More failure patterns (for example permission denied, DNS failures, certificate expiry).",
              "Support for several machines in one database, with a " + C("host") + " argument on the tools.",
          ]),
          PageBreak()]

    # ---- 9 Support
    s += [P("9. Support & Contact Information", h1), P("9.1 Getting help", h2),
          *bullets([
              "<b>Project page and source code:</b> " + REPO,
              "<b>Report a problem or ask a question:</b> open an issue at " + REPO + "/issues",
              "<b>Quick reference:</b> " + C("README.md") + " (overview and installation) and " + C("COMMANDS.md") +
              " (every command, with explanations) in the repository",
          ] + ([f"<b>Email:</b> {CONTACT_EMAIL}"] if CONTACT_EMAIL else [])),
          P("When reporting a problem, include the output of " + C("claude mcp list") + ", "
            + C("systemctl --user status vanguard-collector") + ", and the warning or error text the tool returned."),
          P("9.2 Document information", h2),
          table([
              ["Manual version", MANUAL_VERSION],
              ["Describes software version", SOFTWARE_VERSION],
              ["Date", DATE],
              ["Author", DEVELOPER],
          ], [2.0, 4.5], header=False),
          P("9.3 Revision history", h2),
          table([
              ["Version", "Date", "Changes"],
              [MANUAL_VERSION, DATE, "First edition, covering VanGuardMCP " + SOFTWARE_VERSION],
          ], [1.0, 1.6, 3.9]),
          ]

    return s


def main():
    doc = Manual(str(OUT))
    story = []
    flowables = build()
    i = 0
    while i < len(flowables):
        f = flowables[i]
        # Never leave a heading alone at the bottom of a page: keep it with a
        # following table or figure, and otherwise start a new page when
        # little room is left.
        if isinstance(f, Paragraph) and f.style.name in ("h2", "h3"):
            nxt = flowables[i + 1] if i + 1 < len(flowables) else None
            if isinstance(nxt, KeepTogether):
                story.append(KeepTogether([f, *nxt._content]))  # flattened: nesting KeepTogether forces a page break
                i += 2
                continue
            story.append(CondPageBreak(1.9 * inch))
        story.append(f)
        if isinstance(f, Paragraph) and f.style.name in ("h1", "toch"):
            story.append(HRFlowable(width="100%", thickness=0.8, color=colors.black, spaceBefore=1, spaceAfter=10))
        i += 1
    doc.multiBuild(story)
    print(OUT)


if __name__ == "__main__":
    main()
