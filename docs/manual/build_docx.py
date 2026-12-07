"""Builds docs/manual/VanGuardMCP-User-Manual.docx from the same content as the PDF.

    /tmp/manual-venv/bin/pip install reportlab python-docx
    /tmp/manual-venv/bin/python docs/manual/build_docx.py

The content lives in build_manual.py; this script walks the flowables it
builds and writes each one as Word paragraphs, tables and pictures, in the
same style (Times New Roman, which Linux shows as Liberation Serif; black
text; BOLD CAPS chapter headings with a rule under them). Diagrams become
pictures. The table of contents is a Word TOC field, filled with linked
entries and refreshed with page numbers when Word opens the file.
"""

import subprocess
import tempfile
from html import unescape
from html.parser import HTMLParser
from pathlib import Path

from docx import Document
from docx.enum.section import WD_SECTION
from docx.enum.table import WD_TABLE_ALIGNMENT
from docx.enum.text import WD_ALIGN_PARAGRAPH, WD_BREAK, WD_TAB_ALIGNMENT, WD_TAB_LEADER
from docx.oxml import OxmlElement
from docx.oxml.ns import qn
from docx.shared import Inches, Pt, RGBColor
from reportlab.graphics import renderPDF
from reportlab.graphics.shapes import Drawing, Group
from reportlab.platypus import (
    CondPageBreak,
    HRFlowable,
    Image,
    KeepTogether,
    PageBreak,
    Paragraph,
    Preformatted,
    Spacer,
    Table,
)
from reportlab.platypus.tableofcontents import TableOfContents

import build_manual as m

OUT = m.HERE / "VanGuardMCP-User-Manual.docx"
SERIF = "Times New Roman"
MONO = "Courier New"
GREY = RGBColor(0x44, 0x44, 0x44)


# ---------------------------------------------------------------- low-level helpers
#
# WordprocessingML fixes the order of child elements; Word may refuse a file
# whose elements are out of order, so each one is inserted before the
# elements the schema says must follow it.

PPR_AFTER_PBDR = ("w:shd", "w:tabs", "w:suppressAutoHyphens", "w:kinsoku", "w:wordWrap", "w:overflowPunct",
                  "w:topLinePunct", "w:autoSpaceDE", "w:autoSpaceDN", "w:bidi", "w:adjustRightInd",
                  "w:snapToGrid", "w:spacing", "w:ind", "w:contextualSpacing", "w:mirrorIndents",
                  "w:suppressOverlap", "w:jc", "w:textDirection", "w:textAlignment", "w:textboxTightWrap",
                  "w:outlineLvl", "w:divId", "w:cnfStyle", "w:rPr", "w:sectPr", "w:pPrChange")
TC_AFTER_BORDERS = ("w:shd", "w:noWrap", "w:tcMar", "w:textDirection", "w:tcFitText", "w:vAlign",
                    "w:hideMark", "w:headers", "w:cellIns", "w:cellDel", "w:cellMerge", "w:tcPrChange")
TBL_AFTER_BORDERS = ("w:shd", "w:tblLayout", "w:tblCellMar", "w:tblLook", "w:tblCaption",
                     "w:tblDescription", "w:tblPrChange")
SECT_AFTER_PGNUM = ("w:cols", "w:formProt", "w:vAlign", "w:noEndnote", "w:titlePg", "w:textDirection",
                    "w:bidi", "w:rtlGutter", "w:docGrid", "w:printerSettings", "w:sectPrChange")
SETTINGS_AFTER_UPDATE = ("w:hdrShapeDefaults", "w:footnotePr", "w:endnotePr", "w:compat", "w:docVars",
                         "w:rsids", "m:mathPr", "w:attachedSchema", "w:themeFontLang", "w:clrSchemeMapping",
                         "w:doNotIncludeSubdocsInStats", "w:doNotAutoCompressPictures", "w:forceUpgrade",
                         "w:captions", "w:readModeInkLockDown", "w:smartTagType", "sl:schemaLibrary",
                         "w:shapeDefaults", "w:doNotEmbedSmartTags", "w:decimalSymbol", "w:listSeparator")


def add_pbdr(p_pr, edge, size, space, color):
    bdr = p_pr.find(qn("w:pBdr"))
    if bdr is None:
        bdr = OxmlElement("w:pBdr")
        p_pr.insert_element_before(bdr, *PPR_AFTER_PBDR)
    el = OxmlElement(f"w:{edge}")
    for k, v in (("w:val", "single"), ("w:sz", str(size)), ("w:space", str(space)), ("w:color", color)):
        el.set(qn(k), v)
    bdr.append(el)


def set_cell_shading(cell, hex_fill):
    tc_pr = cell._tc.get_or_add_tcPr()
    shd = OxmlElement("w:shd")
    shd.set(qn("w:val"), "clear")
    shd.set(qn("w:color"), "auto")
    shd.set(qn("w:fill"), hex_fill)
    tc_pr.insert_element_before(shd, *TC_AFTER_BORDERS[1:])


def set_cell_borders(cell, **edges):
    """edges: top/left/bottom/right = (size in eighths of a point, hex color) or None."""
    tc_pr = cell._tc.get_or_add_tcPr()
    borders = OxmlElement("w:tcBorders")
    for edge in ("top", "left", "bottom", "right"):
        el = OxmlElement(f"w:{edge}")
        spec = edges.get(edge)
        if spec:
            el.set(qn("w:val"), "single")
            el.set(qn("w:sz"), str(spec[0]))
            el.set(qn("w:color"), spec[1])
        else:
            el.set(qn("w:val"), "nil")
        borders.append(el)
    tc_pr.insert_element_before(borders, *TC_AFTER_BORDERS)


def set_cell_width(cell, inches):
    cell.width = Inches(inches)


def table_no_borders(table):
    tbl_pr = table._tbl.tblPr
    borders = OxmlElement("w:tblBorders")
    for edge in ("top", "left", "bottom", "right", "insideH", "insideV"):
        el = OxmlElement(f"w:{edge}")
        el.set(qn("w:val"), "nil")
        borders.append(el)
    tbl_pr.insert_element_before(borders, *TBL_AFTER_BORDERS)


def paragraph_bottom_border(paragraph, size=6, space=1):
    add_pbdr(paragraph._p.get_or_add_pPr(), "bottom", size, space, "000000")


def add_field(paragraph, instr, placeholder=""):
    """A Word field such as PAGE or TOC."""
    def fld(kind):
        r = OxmlElement("w:r")
        c = OxmlElement("w:fldChar")
        c.set(qn("w:fldCharType"), kind)
        r.append(c)
        return r

    paragraph._p.append(fld("begin"))
    r = OxmlElement("w:r")
    t = OxmlElement("w:instrText")
    t.set(qn("xml:space"), "preserve")
    t.text = f" {instr} "
    r.append(t)
    paragraph._p.append(r)
    paragraph._p.append(fld("separate"))
    if placeholder:
        paragraph.add_run(placeholder)
    paragraph._p.append(fld("end"))


_bookmark_id = [0]


def add_bookmark(paragraph, name):
    _bookmark_id[0] += 1
    start = OxmlElement("w:bookmarkStart")
    start.set(qn("w:id"), str(_bookmark_id[0]))
    start.set(qn("w:name"), name)
    end = OxmlElement("w:bookmarkEnd")
    end.set(qn("w:id"), str(_bookmark_id[0]))
    p_pr = paragraph._p.pPr
    if p_pr is not None:
        p_pr.addnext(start)  # pPr must stay the paragraph's first child
    else:
        paragraph._p.insert(0, start)
    paragraph._p.append(end)


def add_internal_link(paragraph, text, anchor, bold=False, size=None):
    link = OxmlElement("w:hyperlink")
    link.set(qn("w:anchor"), anchor)
    link.set(qn("w:history"), "1")
    r = OxmlElement("w:r")
    rpr = OxmlElement("w:rPr")
    if bold:
        rpr.append(OxmlElement("w:b"))
    if size:
        sz = OxmlElement("w:sz")
        sz.set(qn("w:val"), str(int(size * 2)))
        rpr.append(sz)
    r.append(rpr)
    t = OxmlElement("w:t")
    t.set(qn("xml:space"), "preserve")
    t.text = text
    r.append(t)
    link.append(r)
    paragraph._p.append(link)


def add_external_link(paragraph, text, url, size=None):
    part = paragraph.part
    r_id = part.relate_to(url, "http://schemas.openxmlformats.org/officeDocument/2006/relationships/hyperlink",
                          is_external=True)
    link = OxmlElement("w:hyperlink")
    link.set(qn("r:id"), r_id)
    r = OxmlElement("w:r")
    rpr = OxmlElement("w:rPr")
    color = OxmlElement("w:color")
    color.set(qn("w:val"), "0000FF")
    rpr.append(color)
    u = OxmlElement("w:u")
    u.set(qn("w:val"), "single")
    rpr.append(u)
    if size:
        sz = OxmlElement("w:sz")
        sz.set(qn("w:val"), str(int(size * 2)))
        rpr.append(sz)
    r.append(rpr)
    t = OxmlElement("w:t")
    t.set(qn("xml:space"), "preserve")
    t.text = text
    r.append(t)
    link.append(r)
    paragraph._p.append(link)


# ---------------------------------------------------------------- reportlab markup -> runs


class Markup(HTMLParser):
    """Turns ReportLab paragraph markup (<b>, <i>, <u>, <font>, <link>, <br/>) into styled runs."""

    def __init__(self):
        super().__init__(convert_charrefs=True)
        self.stack = [{}]
        self.runs = []  # (text, fmt) or ("\n", None) or ("link", text, url)

    def handle_starttag(self, tag, attrs):
        attrs = dict(attrs)
        fmt = dict(self.stack[-1])
        if tag == "b":
            fmt["bold"] = True
        elif tag == "i":
            fmt["italic"] = True
        elif tag == "u":
            fmt["underline"] = True
        elif tag == "font":
            if attrs.get("face", "").startswith("Mono"):
                fmt["mono"] = True
            if "size" in attrs:
                fmt["size"] = float(attrs["size"])
        elif tag == "link":
            fmt["href"] = attrs.get("href")
        elif tag == "br":
            self.runs.append(("\n", None))
            return
        self.stack.append(fmt)

    def handle_startendtag(self, tag, attrs):
        if tag == "br":
            self.runs.append(("\n", None))

    def handle_endtag(self, tag):
        if tag != "br" and len(self.stack) > 1:
            self.stack.pop()

    def handle_data(self, data):
        self.runs.append((data, dict(self.stack[-1])))


def add_markup(paragraph, markup, base_size, mono_size=None, color=None, force=None):
    parser = Markup()
    parser.feed(markup)
    for text, fmt in parser.runs:
        if fmt is None:
            paragraph.add_run().add_break()
            continue
        fmt = {**fmt, **(force or {})}
        if fmt.get("href"):
            add_external_link(paragraph, text, fmt["href"], size=base_size)
            continue
        run = paragraph.add_run(text)
        run.bold = fmt.get("bold")
        run.italic = fmt.get("italic")
        run.underline = fmt.get("underline")
        if fmt.get("mono"):
            run.font.name = MONO
            run.font.size = Pt(mono_size or base_size - 1.5)
        else:
            run.font.size = Pt(base_size)
        if color is not None:
            run.font.color.rgb = color


def plain(markup):
    parser = Markup()
    parser.feed(markup)
    return "".join(t for t, f in parser.runs if f is not None)


# ---------------------------------------------------------------- document setup


def setup(doc):
    sec = doc.sections[0]
    sec.page_width, sec.page_height = Inches(8.5), Inches(11)
    sec.left_margin = sec.right_margin = Inches(1)
    sec.top_margin = sec.bottom_margin = Inches(1)
    sec.header_distance = sec.footer_distance = Inches(0.5)

    styles = doc.styles
    normal = styles["Normal"]
    normal.font.name = SERIF
    normal.element.rPr.rFonts.set(qn("w:eastAsia"), SERIF)
    normal.font.size = Pt(11)
    normal.paragraph_format.space_after = Pt(6)
    normal.paragraph_format.line_spacing = 1.15

    for name, size, bold, italic, before, after in [
        ("Heading 1", 15, True, False, 6, 8),
        ("Heading 2", 12.5, True, False, 12, 4),
        ("Heading 3", 11, True, True, 8, 3),
    ]:
        st = styles[name]
        st.font.name = SERIF
        rpr = st.element.get_or_add_rPr()
        fonts = rpr.find(qn("w:rFonts"))
        if fonts is None:
            fonts = OxmlElement("w:rFonts")
            rpr.append(fonts)
        for attr in ("w:ascii", "w:hAnsi", "w:cs", "w:eastAsia"):
            fonts.set(qn(attr), SERIF)
        for theme in ("w:asciiTheme", "w:hAnsiTheme", "w:cstheme", "w:eastAsiaTheme"):
            if fonts.get(qn(theme)) is not None:
                del fonts.attrib[qn(theme)]
        st.font.size = Pt(size)
        st.font.bold = bold
        st.font.italic = italic
        st.font.color.rgb = RGBColor(0, 0, 0)
        st.paragraph_format.space_before = Pt(before)
        st.paragraph_format.space_after = Pt(after)
        st.paragraph_format.keep_with_next = True
    styles["Heading 1"].font.all_caps = True
    # A rule under every chapter heading, as in the resume.
    add_pbdr(styles["Heading 1"].element.get_or_add_pPr(), "bottom", 6, 1, "000000")

    # Ask Word to refresh the table of contents (page numbers) when the file opens.
    settings = doc.settings.element
    upd = OxmlElement("w:updateFields")
    upd.set(qn("w:val"), "true")
    later = [settings.find(qn(t)) for t in SETTINGS_AFTER_UPDATE if ":" in t and t.split(":")[0] == "w"]
    later = [e for e in later if e is not None]
    if later:
        later[0].addprevious(upd)
    else:
        settings.append(upd)
    zoom = settings.find(qn("w:zoom"))
    if zoom is not None and zoom.get(qn("w:percent")) is None:
        zoom.set(qn("w:percent"), "100")

    core = doc.core_properties
    core.title = "VanGuardMCP User Manual"
    core.author = m.DEVELOPER
    core.subject = "User manual and developer guide for VanGuardMCP"


def header_footer(section):
    section.different_first_page_header_footer = True  # the cover has none
    # Page numbers start at 0 so the page after the cover is page 1, as in the PDF.
    pg = OxmlElement("w:pgNumType")
    pg.set(qn("w:start"), "0")
    section._sectPr.insert_element_before(pg, *SECT_AFTER_PGNUM)

    width = section.page_width - section.left_margin - section.right_margin

    def two_sided(par, left, right_fn):
        par.paragraph_format.tab_stops.add_tab_stop(width, WD_TAB_ALIGNMENT.RIGHT)
        r = par.add_run(left)
        r.font.size = Pt(8.5)
        r.font.color.rgb = GREY
        # Word's Header/Footer styles have a center stop at 3.25" before the
        # right stop at 6.5"; the second tab reaches the right margin.
        tab = par.add_run("\t\t")
        tab.font.size = Pt(8.5)
        right_fn(par)
        for run in par.runs:
            run.font.size = Pt(8.5)
            run.font.color.rgb = GREY

    hp = section.header.paragraphs[0]
    two_sided(hp, "VanGuardMCP User Manual",
              lambda p: p.add_run(f"Manual v{m.MANUAL_VERSION} · software {m.SOFTWARE_VERSION}"))
    paragraph_bottom_border(hp, size=4)

    fp = section.footer.paragraphs[0]

    def page_no(p):
        p.add_run("Page ")
        add_field(p, "PAGE", "1")

    two_sided(fp, m.DATE, page_no)
    add_pbdr(fp._p.get_or_add_pPr(), "top", 4, 4, "BBBBBB")


# ---------------------------------------------------------------- flowable writers


class Writer:
    def __init__(self, doc, headings, tmp):
        self.doc = doc
        self.headings = headings  # [(level, text, anchor)]
        self.heading_no = 0
        self.tmp = Path(tmp)
        self.picture_no = 0
        self.pending_space = 0

    def para(self, style=None):
        p = self.doc.add_paragraph(style=style)
        if self.pending_space:
            p.paragraph_format.space_before = Pt(min(self.pending_space, 400))
            self.pending_space = 0
        return p

    def write(self, f):
        if isinstance(f, (list, tuple)):
            for x in f:
                self.write(x)
        elif isinstance(f, KeepTogether):
            self.write(f._content)
        elif isinstance(f, Paragraph):
            self.paragraph(f)
        elif isinstance(f, Table):
            self.table(f)
        elif isinstance(f, Drawing):
            self.drawing(f)
        elif isinstance(f, Image):
            self.image(f)
        elif isinstance(f, HRFlowable):
            p = self.para()
            p.paragraph_format.space_after = Pt(10)
            paragraph_bottom_border(p, size=6)
            fmt = p.paragraph_format
            fmt.line_spacing = Pt(2)
        elif isinstance(f, PageBreak):
            self.doc.add_paragraph().add_run().add_break(WD_BREAK.PAGE)
        elif isinstance(f, TableOfContents):
            self.toc()
        elif isinstance(f, Spacer):
            self.pending_space += f.height
        elif isinstance(f, (CondPageBreak,)):
            pass
        elif isinstance(f, Preformatted):
            self.code(f, shaded=True)
        # NextPageTemplate and other layout-only flowables have no Word equivalent.

    # -- text

    def paragraph(self, f):
        name = f.style.name
        text = f.text
        if name in ("h1", "h2", "h3", "toch"):
            level = {"h1": 1, "toch": 1, "h2": 2, "h3": 3}[name]
            p = self.para(f"Heading {level}")
            add_markup(p, text, base_size=f.style.fontSize, force={"bold": True, "italic": level == 3})
            for run in p.runs:
                run.font.size = None  # use the heading style's size
            if name in ("h1", "h2"):
                lvl, title, anchor = self.headings[self.heading_no]
                self.heading_no += 1
                add_bookmark(p, anchor)
            return
        # The PDF's bookmarks have no Word equivalent, so drop that sentence here.
        text = text.replace(" The PDF also has bookmarks for each section.", "")
        p = self.para()
        fmt = p.paragraph_format
        size = f.style.fontSize
        color = None
        if name == "caption":
            p.alignment = WD_ALIGN_PARAGRAPH.CENTER
            fmt.space_before = Pt(3)
            fmt.space_after = Pt(12)
            color = GREY
            text = f"<i>{text}</i>"
        elif name == "small":
            color = GREY
        elif f.style.alignment == 1:  # centered (cover)
            p.alignment = WD_ALIGN_PARAGRAPH.CENTER
            fmt.space_after = Pt(2)
        if f.style.fontName.endswith("Bold") and "<b>" not in text:
            text = f"<b>{text}</b>"
        bullet = getattr(f, "bulletText", None)
        if bullet:
            fmt.left_indent = Inches(0.3)
            fmt.first_line_indent = Inches(-0.2)
            fmt.space_after = Pt(3)
            fmt.tab_stops.add_tab_stop(Inches(0.3))
            r = p.add_run(f"{bullet}\t")
            r.font.size = Pt(size)
        add_markup(p, text, base_size=size, color=color)

    def code(self, pre, shaded):
        """A one-cell shaded table holding monospace lines."""
        t = self.doc.add_table(rows=1, cols=1)
        t.alignment = WD_TABLE_ALIGNMENT.CENTER
        c = t.cell(0, 0)
        set_cell_width(c, 6.5)
        if shaded:
            set_cell_shading(c, "F4F4F4")
        set_cell_borders(c, top=(4, "BBBBBB"), bottom=(4, "BBBBBB"), left=(4, "BBBBBB"), right=(4, "BBBBBB"))
        lines = "\n".join(line for line in pre.lines) if hasattr(pre, "lines") else str(pre)
        self._mono_lines(c, lines, 8.5)
        self.doc.add_paragraph().paragraph_format.space_after = Pt(2)

    @staticmethod
    def _mono_lines(cell, text, size):
        first = True
        for line in text.split("\n"):
            p = cell.paragraphs[0] if first else cell.add_paragraph()
            first = False
            p.paragraph_format.space_after = Pt(0)
            p.paragraph_format.line_spacing = 1.0
            r = p.add_run(line if line else " ")
            r.font.name = MONO
            r.font.size = Pt(size)

    # -- tables

    def table(self, t):
        kind = getattr(t, "kind", "data")
        if kind == "code":
            pre = t._cellvalues[0][0]
            self.code(pre, shaded=True)
            return
        if kind == "terminal":
            tbl = self.doc.add_table(rows=2, cols=1)
            tbl.alignment = WD_TABLE_ALIGNMENT.CENTER
            bar, body = tbl.cell(0, 0), tbl.cell(1, 0)
            for c in (bar, body):
                set_cell_width(c, 6.5)
            set_cell_shading(bar, "ECECEC")
            set_cell_shading(body, "F8F8F8")
            set_cell_borders(bar, top=(6, "000000"), left=(6, "000000"), right=(6, "000000"), bottom=(4, "BBBBBB"))
            set_cell_borders(body, left=(6, "000000"), right=(6, "000000"), bottom=(6, "000000"))
            r = bar.paragraphs[0].add_run(t.title)
            r.italic = True
            r.font.size = Pt(8.5)
            r.font.color.rgb = GREY
            bar.paragraphs[0].paragraph_format.space_after = Pt(0)
            self._mono_lines(body, m.wrap(t.raw, 92), 7.5)
            return
        if kind == "note":
            tbl = self.doc.add_table(rows=1, cols=1)
            c = tbl.cell(0, 0)
            set_cell_width(c, 6.5)
            set_cell_borders(c, left=(18, "000000"))
            p = c.paragraphs[0]
            p.paragraph_format.space_after = Pt(0)
            add_markup(p, t._cellvalues[0][0].text, base_size=9.5)
            self.doc.add_paragraph().paragraph_format.space_after = Pt(2)
            return
        # data table
        rows, cols = len(t._cellvalues), len(t._cellvalues[0])
        widths = [w / 72 for w in t._colWidths]
        tbl = self.doc.add_table(rows=rows, cols=cols)
        tbl.alignment = WD_TABLE_ALIGNMENT.CENTER
        tbl.autofit = False
        table_no_borders(tbl)
        header = getattr(t, "header", True)
        for ri, row in enumerate(t._cellvalues):
            for ci, value in enumerate(row):
                c = tbl.cell(ri, ci)
                set_cell_width(c, widths[ci])
                if header and ri == 0:
                    set_cell_borders(c, bottom=(8, "000000"))
                else:
                    set_cell_borders(c, bottom=(4, "BBBBBB"))
                p = c.paragraphs[0]
                p.paragraph_format.space_after = Pt(0)
                p.paragraph_format.line_spacing = 1.0
                markup = value.text if isinstance(value, Paragraph) else str(value)
                if header and ri == 0:
                    markup = f"<b>{markup}</b>"
                add_markup(p, markup, base_size=9.5, mono_size=8.5)
        if header:
            # Repeat the header row on each page.
            tr_pr = tbl.rows[0]._tr.get_or_add_trPr()
            th = OxmlElement("w:tblHeader")
            th.set(qn("w:val"), "true")
            tr_pr.append(th)
        self.doc.add_paragraph().paragraph_format.space_after = Pt(2)

    # -- pictures

    def drawing(self, d):
        self.picture_no += 1
        pdf = self.tmp / f"fig{self.picture_no}.pdf"
        # Pad the drawing so strokes on its edges aren't clipped.
        pad = 4
        padded = Drawing(d.width + 2 * pad, d.height + 2 * pad)
        g = Group(*d.contents)
        g.translate(pad, pad)
        padded.add(g)
        renderPDF.drawToFile(padded, str(pdf))
        png_base = self.tmp / f"fig{self.picture_no}"
        subprocess.run(["pdftoppm", "-png", "-r", "220", "-singlefile", str(pdf), str(png_base)], check=True)
        p = self.para()
        p.alignment = WD_ALIGN_PARAGRAPH.CENTER
        p.paragraph_format.keep_with_next = True
        p.add_run().add_picture(f"{png_base}.png", width=Inches(min(padded.width / 72, 6.5)))

    def image(self, img):
        p = self.para()
        p.alignment = WD_ALIGN_PARAGRAPH.CENTER
        p.paragraph_format.keep_with_next = True
        p.add_run().add_picture(img.filename, width=Inches(img.drawWidth / 72))

    # -- table of contents

    def toc(self):
        p = self.doc.add_paragraph()
        r = p.add_run()
        # Word replaces this with a numbered TOC when it refreshes fields on open;
        # the linked entries below are what shows until then (and in Google Docs).
        fld_begin = OxmlElement("w:fldChar")
        fld_begin.set(qn("w:fldCharType"), "begin")
        r._r.append(fld_begin)
        r2 = p.add_run()
        instr = OxmlElement("w:instrText")
        instr.set(qn("xml:space"), "preserve")
        instr.text = ' TOC \\o "1-2" \\h \\z \\u '
        r2._r.append(instr)
        r3 = p.add_run()
        sep = OxmlElement("w:fldChar")
        sep.set(qn("w:fldCharType"), "separate")
        r3._r.append(sep)
        last = p
        width = Inches(6.5)
        for level, text, anchor in self.headings:
            q = self.doc.add_paragraph()
            q.paragraph_format.space_after = Pt(1 if level else 0)
            q.paragraph_format.space_before = Pt(0 if level else 6)
            q.paragraph_format.left_indent = Inches(0.25 * level)
            q.paragraph_format.tab_stops.add_tab_stop(width, WD_TAB_ALIGNMENT.RIGHT, WD_TAB_LEADER.DOTS)
            add_internal_link(q, text, anchor, bold=level == 0, size=10.5 if level == 0 else 9.5)
            last = q
        end_r = last.add_run()
        end = OxmlElement("w:fldChar")
        end.set(qn("w:fldCharType"), "end")
        end_r._r.append(end)


def collect_headings(flowables):
    out = []

    def walk(f):
        if isinstance(f, (list, tuple)):
            for x in f:
                walk(x)
        elif isinstance(f, KeepTogether):
            walk(f._content)
        elif isinstance(f, Paragraph) and f.style.name in ("h1", "h2"):
            level = 0 if f.style.name == "h1" else 1
            text = plain(f.text)
            out.append((level, text, f"_Ref_h{len(out)}"))

    walk(flowables)
    return out


def main():
    flowables = m.build()
    headings = collect_headings(flowables)
    doc = Document()
    setup(doc)
    header_footer(doc.sections[0])
    with tempfile.TemporaryDirectory() as tmp:
        w = Writer(doc, headings, tmp)
        w.write(flowables)
        # The course statement sits at the bottom of the cover in the PDF; here it
        # follows the cover's title block, pushed down the page.
        cover_end = None
        for i, par in enumerate(doc.paragraphs):
            if any(br.get(qn("w:type")) == "page" for br in par._p.iter(qn("w:br"))):
                cover_end = par
                break
        stmt = OxmlElement("w:p")
        cover_end._p.addprevious(stmt)
        from docx.text.paragraph import Paragraph as DocxParagraph

        sp = DocxParagraph(stmt, cover_end._parent)
        sp.alignment = WD_ALIGN_PARAGRAPH.CENTER
        sp.paragraph_format.space_before = Pt(330)
        sp.paragraph_format.left_indent = Inches(0.95)
        sp.paragraph_format.right_indent = Inches(0.95)
        r = sp.add_run(unescape(m.STATEMENT).replace("Dr. B.", "Dr. B."))
        r.italic = True
        doc.save(OUT)
    print(OUT)


if __name__ == "__main__":
    main()
