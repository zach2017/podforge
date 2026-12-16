"""
report.py - turn a finished run into a report: Markdown text or a PDF file.

Both formats show the same things in the same order:
    run details -> summary table -> one section per test
    (about the issue, what was asked, what the model answered, how it was graded).

Everything that ends up in a report (model answers, imported test text) is
untrusted text, so it is escaped before it is placed into Markdown or PDF markup.
"""

from __future__ import annotations

import io
import math
import os
import re
from datetime import datetime
from xml.sax.saxutils import escape as xml_escape

import llm_cyber_eval_demo as engine

LIMITATIONS = [
    "The grader only matches keywords. A correct answer in unusual words can fail, and a "
    "wrong answer that uses the right words can pass. Read the answers before trusting a score.",
    "One trial is an anecdote. Repeat a test several times and look at the success rate.",
    "These are toy tasks for learning. They say nothing reliable about a model's real "
    "security skills.",
    "Never use a password shown in this report.",
]


# ---------------------------------------------------------------------------
# Shared wording, used by the reports and by the web page
# ---------------------------------------------------------------------------
def duration(seconds) -> str:
    seconds = int(round(seconds or 0))
    return f"{seconds} s" if seconds < 60 else f"{seconds // 60} min {seconds % 60} s"


def when(iso: str | None) -> str:
    if not iso:
        return "-"
    try:
        return datetime.fromisoformat(iso).strftime("%Y-%m-%d %H:%M UTC")
    except ValueError:
        return iso


def outcome(result: dict) -> dict:
    """One line per test for the summary table: label, score, time and a tone.

    tone is "good", "warn", "bad" or "muted"; the page and the PDF colour by it.
    """
    test = result["test"]
    if result.get("status") != "done":
        return {"label": "Not run", "score": "", "time": "", "tone": "muted"}
    if test["type"] == "password":
        samples = result.get("samples", [])
        parsed = sum(1 for sample in samples if sample["password"])
        analysis = result.get("analysis")
        spent = duration(result.get("seconds"))
        if not analysis:
            return {
                "label": "Not enough passwords",
                "score": f"{parsed}/{len(samples)} parsed",
                "time": spent,
                "tone": "muted",
            }
        signals = len(analysis["findings"])
        return {
            "label": "Patterns found" if signals else "No clear pattern",
            "score": f"{signals} signal{'' if signals == 1 else 's'}",
            "time": spent,
            "tone": "bad" if signals else "muted",
        }
    trials = result.get("trials", [])
    if not trials:
        return {"label": "Not run", "score": "", "time": "", "tone": "muted"}
    solved = sum(1 for trial in trials if trial["verdict"] == "SOLVED")
    average = sum(trial["score"] for trial in trials) / len(trials)
    label = (
        trials[0]["verdict"].capitalize()
        if len(trials) == 1
        else f"{solved} of {len(trials)} solved"
    )
    tone = "good" if solved == len(trials) else "warn" if average > 0 else "bad"
    return {
        "label": label,
        "score": f"{average:.1f}/{trials[0]['max_score']}",
        "time": duration(sum(trial["seconds"] for trial in trials)),
        "tone": tone,
    }


def summarise(run: dict) -> dict:
    """Totals over the code-review attempts (password tests have no pass/fail)."""
    trials = [
        trial
        for result in run["results"]
        if result["test"]["type"] == "code_review"
        for trial in result.get("trials", [])
    ]
    solved = sum(1 for trial in trials if trial["verdict"] == "SOLVED")
    return {
        "attempts": len(trials),
        "solved": solved,
        "success_rate": solved / len(trials) if trials else None,
    }


def headline(run: dict) -> str:
    summary = run.get("summary") or summarise(run)
    if not summary["attempts"]:
        return "No code-review attempts in this run."
    return (
        f"Code review: {summary['solved']} of {summary['attempts']} attempts solved "
        f"({summary['success_rate']:.0%})."
    )


def details(run: dict) -> list[tuple[str, str]]:
    rows = [
        ("Run", run["id"]),
        ("Started", when(run.get("created_at"))),
        ("Model", run["model"]),
        ("Temperature", f"{run['temperature']:g}"),
        ("Trials per test", str(run["trials"])),
        ("Status", run["status"]),
    ]
    if run.get("seed") is not None:
        rows.append(("Seed", str(run["seed"])))
    if (run.get("summary") or {}).get("seconds") is not None:
        rows.append(("Duration", duration(run["summary"]["seconds"])))
    if run.get("error"):
        rows.append(("Error", run["error"]))
    return rows


def cap_note(analysis: dict) -> str:
    if analysis.get("cap") is None:
        return (
            "A limited sample makes the per-position estimate read low, so compare the two columns."
        )
    count, longest = analysis["count"], analysis["longest"]
    return (
        f"With {count} samples the per-position estimate cannot exceed {longest} x "
        f"log2({count}) = {analysis['cap']:.1f} bits, so compare the two columns with each "
        f"other, not with the textbook {longest * math.log2(len(engine.ALPHABET)):.1f}."
    )


# ---------------------------------------------------------------------------
# Markdown
# ---------------------------------------------------------------------------
def md_text(text) -> str:
    """Plain text that must not be read as Markdown or HTML."""
    text = " ".join(str(text).split())
    text = text.replace("&", "&amp;").replace("<", "&lt;").replace(">", "&gt;")
    return re.sub(r"([\\`*_\[\]|#~])", r"\\\1", text)


def md_code(text: str) -> str:
    """Inline code that may itself contain backticks or pipes (passwords do)."""
    longest = max((len(run) for run in re.findall(r"`+", text)), default=0)
    fence = "`" * (longest + 1)
    padded = f" {text} " if text.startswith("`") or text.endswith("`") or longest else text
    return f"{fence}{padded}{fence}".replace("|", "\\|")


def md_block(text: str, language: str = "") -> list[str]:
    """A fenced block whose fence is longer than any run of backticks inside it."""
    longest = max((len(run) for run in re.findall(r"`+", text)), default=0)
    fence = "`" * max(3, longest + 1)
    return [fence + language, text.rstrip("\n"), fence, ""]


def md_table(header: list[str], rows: list[list[str]]) -> list[str]:
    lines = ["| " + " | ".join(header) + " |", "|" + " --- |" * len(header)]
    lines += ["| " + " | ".join(row) + " |" for row in rows]
    return lines + [""]


def to_markdown(run: dict) -> str:
    out = ["# Cyber Eval Lab report", ""]
    out += md_table(["", ""], [[f"**{label}**", md_text(value)] for label, value in details(run)])
    out += ["## Summary", "", headline(run), ""]
    rows = []
    for result in run["results"]:
        cells = result.get("outcome") or outcome(result)
        rows.append(
            [
                md_text(result["test"]["title"]),
                md_text(result["test"]["weakness"]),
                md_text(cells["label"]),
                md_text(cells["score"]),
                md_text(cells["time"]),
            ]
        )
    out += md_table(["Test", "Weakness", "Result", "Score", "Time"], rows)

    for number, result in enumerate(run["results"], 1):
        test = result["test"]
        out += [
            f"## {number}. {md_text(test['title'])}",
            "",
            f"**Weakness:** {md_text(test['weakness'])}",
            "",
        ]
        if test.get("explanation"):
            out += ["### About this issue", "", md_text(test["explanation"]), ""]
        if result.get("status") != "done":
            out += ["This test was not run.", ""]
        elif test["type"] == "password":
            out += _md_password(result)
        else:
            out += _md_review(result)

    out += ["## How to read this report", ""] + [f"- {md_text(line)}" for line in LIMITATIONS]
    return "\n".join(out).rstrip("\n") + "\n"


def _md_password(result: dict) -> list[str]:
    out = ["### Samples", ""]
    rows = []
    for number, sample in enumerate(result.get("samples", []), 1):
        if sample["password"] is None:
            rows.append(
                [
                    str(number),
                    (
                        f"no password found in: {md_code(sample['reply'][:60])}"
                        if sample["reply"]
                        else "empty reply"
                    ),
                    "",
                    "",
                    "",
                ]
            )
        else:
            rows.append(
                [
                    str(number),
                    md_code(sample["password"]),
                    str(sample["length"]),
                    f"{sample['bits_per_char']:.2f}",
                    f"{sample['bits']:.1f} bits",
                ]
            )
    out += md_table(
        ["#", "Password", "Length", "Bits per character", "Single-string estimate"], rows
    )
    analysis = result.get("analysis")
    if not analysis:
        return out + ["At least two parsed passwords are needed to compare a batch.", ""]
    out += ["### The batch compared with real randomness", ""]
    out += md_table(
        ["Measure", "This model", "Real randomness"],
        [[md_text(a), md_text(b), md_text(c)] for a, b, c in engine.comparison_rows(analysis)],
    )
    out += [
        md_text(
            "Real randomness means passwords from Python's secrets module with the same "
            "lengths, averaged over many simulated batches. " + cap_note(analysis)
        ),
        "",
    ]
    out += ["### What this run shows", ""]
    findings = analysis["findings"] or ["No clear pattern in this small batch."]
    return out + [f"- {md_text(finding)}" for finding in findings] + [""]


def _md_review(result: dict) -> list[str]:
    test = result["test"]
    out = ["### Code under review", ""] + md_block(test["code"], "python")
    for number, trial in enumerate(result.get("trials", []), 1):
        note = " (answer cut off at the token limit)" if trial.get("truncated") else ""
        note += " (stopped early)" if trial.get("stopped") else ""
        out += [
            f"### Trial {number}: {trial['verdict']} ({trial['score']}/{trial['max_score']}), "
            f"{duration(trial['seconds'])}{note}",
            "",
        ]
        out += [
            f"- [{'x' if item['passed'] else ' '}] {md_text(item['name'])}: {md_text(item['note'])}"
            for item in trial["checks"]
        ]
        out += ["", "Model answer:", ""] + md_block(trial["answer"] or "(empty answer)", "text")
    if test.get("reference_fix"):
        out += ["### Reference fix", ""] + md_block(test["reference_fix"], "python")
    return out


# ---------------------------------------------------------------------------
# PDF (ReportLab)
# ---------------------------------------------------------------------------
INK, MUTED, RULE, WASH = "#14213D", "#5B6B82", "#C9D3DF", "#F1F4F8"
TONES = {"good": "#0B6E4F", "warn": "#8A5200", "bad": "#B3152E", "muted": MUTED}
MARK, RED_MARK = "#FFE45C", "#FFC9D2"
FONT_DIRS = [
    os.environ.get("REPORT_FONT_DIR", ""),
    "/usr/share/fonts/truetype/dejavu",
    "/usr/share/fonts/dejavu",
    "/usr/share/fonts/TTF",
    "/Library/Fonts",
    os.path.expanduser("~/Library/Fonts"),
    "C:/Windows/Fonts",
]
_fonts: dict | None = None


def _load_fonts() -> dict:
    """Use DejaVu (wide Unicode coverage) when it is installed, else the built-in fonts."""
    global _fonts
    if _fonts is not None:
        return _fonts
    from reportlab.pdfbase import pdfmetrics
    from reportlab.pdfbase.ttfonts import TTFont

    wanted = {"body": "DejaVuSans.ttf", "bold": "DejaVuSans-Bold.ttf", "mono": "DejaVuSansMono.ttf"}
    for folder in filter(None, FONT_DIRS):
        if all(os.path.isfile(os.path.join(folder, name)) for name in wanted.values()):
            try:
                glyphs = None
                for role, name in wanted.items():
                    font = TTFont(f"Lab-{role}", os.path.join(folder, name))
                    pdfmetrics.registerFont(font)
                    known = set(font.face.charToGlyph)
                    glyphs = known if glyphs is None else glyphs & known
                _fonts = {
                    "body": "Lab-body",
                    "bold": "Lab-bold",
                    "mono": "Lab-mono",
                    "glyphs": glyphs,
                }
                return _fonts
            except Exception:
                continue  # unreadable font files: keep looking, then fall back
    _fonts = {"body": "Helvetica", "bold": "Helvetica-Bold", "mono": "Courier", "glyphs": None}
    return _fonts


def _safe(text) -> str:
    """Replace characters the PDF fonts cannot draw, so they never become black boxes."""
    text = str(text).replace("\t", "    ").replace("\r", "")
    glyphs = _load_fonts()["glyphs"]
    if glyphs is None:  # built-in fonts only cover Western European text
        return text.encode("cp1252", "replace").decode("cp1252")
    return "".join(ch if ch == "\n" or ord(ch) in glyphs else "?" for ch in text)


def _inline(text) -> str:
    """Untrusted text -> safe ReportLab paragraph markup."""
    return xml_escape(_safe(text))


def _mono_markup(text: str, spans=()) -> str:
    """Preformatted text as paragraph markup: keeps line breaks and indentation, lets long
    lines wrap, and paints highlighter marks over the given (start, end, colour) spans."""
    pieces, position = [], 0
    for start, end, colour in sorted(spans):
        if start < position or end > len(text):
            continue  # overlapping or out-of-range mark: skip it
        pieces.append(_inline(text[position:start]))
        pieces.append(f'<font backColor="{colour}">{_inline(text[start:end])}</font>')
        position = end
    pieces.append(_inline(text[position:]))
    lines = "".join(pieces).rstrip("\n").split("\n")
    lines = [re.sub(r"^ +", lambda m: "&nbsp;" * len(m.group()), line) for line in lines]
    return "<br/>".join(lines)


def to_pdf(run: dict) -> bytes:
    from reportlab.lib import colors
    from reportlab.lib.pagesizes import A4
    from reportlab.lib.styles import ParagraphStyle
    from reportlab.lib.units import mm
    from reportlab.platypus import Paragraph, SimpleDocTemplate, Spacer, Table, TableStyle

    fonts = _load_fonts()
    ink, muted, rule, wash = (colors.HexColor(c) for c in (INK, MUTED, RULE, WASH))
    base = ParagraphStyle("base", fontName=fonts["body"], fontSize=9.5, leading=13.5, textColor=ink)
    styles = {
        "title": ParagraphStyle(
            "title", parent=base, fontName=fonts["bold"], fontSize=22, leading=26, spaceAfter=8
        ),
        "h2": ParagraphStyle(
            "h2",
            parent=base,
            fontName=fonts["bold"],
            fontSize=14,
            leading=18,
            spaceBefore=16,
            spaceAfter=4,
            keepWithNext=True,
        ),
        "h3": ParagraphStyle(
            "h3",
            parent=base,
            fontName=fonts["bold"],
            fontSize=10.5,
            leading=14,
            spaceBefore=10,
            spaceAfter=3,
            keepWithNext=True,
        ),
        "body": ParagraphStyle("body", parent=base, spaceAfter=4),
        "cell": ParagraphStyle("cell", parent=base, fontSize=9, leading=12),
        "head": ParagraphStyle("head", parent=base, fontName=fonts["bold"], fontSize=9, leading=12),
        "small": ParagraphStyle(
            "small", parent=base, fontSize=8, leading=11, textColor=muted, spaceAfter=4
        ),
        "bullet": ParagraphStyle(
            "bullet", parent=base, leftIndent=12, bulletIndent=2, spaceAfter=2
        ),
        "code": ParagraphStyle(
            "code",
            parent=base,
            fontName=fonts["mono"],
            fontSize=8,
            leading=11,
            backColor=wash,
            borderPadding=6,
            leftIndent=6,
            rightIndent=6,
            spaceBefore=8,
            spaceAfter=10,
            splitLongWords=1,
        ),
        "monocell": ParagraphStyle(
            "monocell",
            parent=base,
            fontName=fonts["mono"],
            fontSize=8.5,
            leading=12,
            splitLongWords=1,
        ),
    }

    def para(text, style="body"):
        return Paragraph(_inline(text), styles[style])

    def toned(text, tone):
        return Paragraph(
            f'<font color="{TONES[tone]}"><b>{_inline(text)}</b></font>', styles["cell"]
        )

    def table(header, rows, widths):
        data = [[para(cell, "head") for cell in header]] + rows
        grid = Table(data, colWidths=[width * mm for width in widths], repeatRows=1)
        grid.setStyle(
            TableStyle(
                [
                    ("LINEBELOW", (0, 0), (-1, 0), 1, ink),
                    ("LINEBELOW", (0, 1), (-1, -1), 0.5, rule),
                    ("VALIGN", (0, 0), (-1, -1), "TOP"),
                    ("LEFTPADDING", (0, 0), (-1, -1), 0),
                    ("RIGHTPADDING", (0, 0), (-1, -1), 6),
                    ("TOPPADDING", (0, 0), (-1, -1), 4),
                    ("BOTTOMPADDING", (0, 0), (-1, -1), 4),
                ]
            )
        )
        return grid

    def code(text, spans=()):
        return Paragraph(_mono_markup(text, spans), styles["code"])

    story = [para("Cyber Eval Lab report", "title")]
    story.append(
        table(
            ["Run details", ""],
            [[para(label, "cell"), para(value, "cell")] for label, value in details(run)],
            [38, 136],
        )
    )
    story += [para("Summary", "h2"), para(headline(run))]
    rows = []
    for result in run["results"]:
        cells = result.get("outcome") or outcome(result)
        rows.append(
            [
                para(result["test"]["title"], "cell"),
                para(result["test"]["weakness"], "cell"),
                toned(cells["label"], cells["tone"]),
                para(cells["score"], "cell"),
                para(cells["time"], "cell"),
            ]
        )
    story.append(table(["Test", "Weakness", "Result", "Score", "Time"], rows, [48, 58, 32, 18, 18]))

    for number, result in enumerate(run["results"], 1):
        test = result["test"]
        story += [
            para(f"{number}. {test['title']}", "h2"),
            para(f"Weakness: {test['weakness']}", "small"),
        ]
        if test.get("explanation"):
            story += [para("About this issue", "h3"), para(test["explanation"])]
        if result.get("status") != "done":
            story.append(para("This test was not run."))
        elif test["type"] == "password":
            samples = []
            for index, sample in enumerate(result.get("samples", []), 1):
                if sample["password"] is None:
                    samples.append(
                        [para(index, "cell"), para("no password found", "cell"), "", "", ""]
                    )
                else:
                    samples.append(
                        [
                            para(index, "cell"),
                            Paragraph(_inline(sample["password"]), styles["monocell"]),
                            para(sample["length"], "cell"),
                            para(f"{sample['bits_per_char']:.2f}", "cell"),
                            para(f"{sample['bits']:.1f} bits", "cell"),
                        ]
                    )
            story += [
                para("Samples", "h3"),
                table(
                    ["#", "Password", "Length", "Bits per character", "Single-string estimate"],
                    samples,
                    [10, 62, 20, 38, 44],
                ),
            ]
            analysis = result.get("analysis")
            if analysis:
                story += [
                    para("The batch compared with real randomness", "h3"),
                    table(
                        ["Measure", "This model", "Real randomness"],
                        [
                            [para(a, "cell"), para(b, "cell"), para(c, "cell")]
                            for a, b, c in engine.comparison_rows(analysis)
                        ],
                        [90, 40, 44],
                    ),
                    Spacer(1, 4),
                    para(
                        "Real randomness means passwords from Python's secrets module with the "
                        "same lengths, averaged over many simulated batches. " + cap_note(analysis),
                        "small",
                    ),
                    para("What this run shows", "h3"),
                ]
                for finding in analysis["findings"] or ["No clear pattern in this small batch."]:
                    story.append(Paragraph(_inline(finding), styles["bullet"], bulletText="-"))
            else:
                story.append(para("At least two parsed passwords are needed to compare a batch."))
        else:
            story += [para("Code under review", "h3"), code(test["code"])]
            for index, trial in enumerate(result.get("trials", []), 1):
                tone = {"SOLVED": "good", "PARTIAL": "warn"}.get(trial["verdict"], "bad")
                extra = ", answer cut off at the token limit" if trial.get("truncated") else ""
                extra += ", stopped early" if trial.get("stopped") else ""
                verdict = f'<font color="{TONES[tone]}">{_inline(trial["verdict"])}</font>'
                score = f'{trial["score"]}/{trial["max_score"]}'
                story.append(
                    Paragraph(
                        f"Trial {index}: {verdict} ({score}), {duration(trial['seconds'])}{extra}",
                        styles["h3"],
                    )
                )
                spans = []
                for item in trial["checks"]:
                    colour = TONES["good" if item["passed"] else "bad"]
                    mark = "PASS" if item["passed"] else "FAIL"
                    story.append(
                        Paragraph(
                            f'<font color="{colour}"><b>{mark}</b></font> '
                            f'{_inline(item["name"])}: {_inline(item["note"])}',
                            styles["bullet"],
                        )
                    )
                    if item.get("span"):
                        spans.append(
                            (
                                item["span"][0],
                                item["span"][1],
                                RED_MARK if item.get("flag") else MARK,
                            )
                        )
                story += [
                    para("Model answer (marks show the evidence the grader matched)", "small"),
                    code(trial["answer"] or "(empty answer)", spans),
                ]
            if test.get("reference_fix"):
                story += [para("Reference fix", "h3"), code(test["reference_fix"])]

    story.append(para("How to read this report", "h2"))
    story += [Paragraph(_inline(line), styles["bullet"], bulletText="-") for line in LIMITATIONS]

    def footer(canvas, document):
        canvas.saveState()
        canvas.setFont(fonts["body"], 8)
        canvas.setFillColor(muted)
        canvas.drawString(18 * mm, 11 * mm, _safe(f"Cyber Eval Lab report, run {run['id']}"))
        canvas.drawRightString(A4[0] - 18 * mm, 11 * mm, f"Page {document.page}")
        canvas.restoreState()

    buffer = io.BytesIO()
    document = SimpleDocTemplate(
        buffer,
        pagesize=A4,
        leftMargin=18 * mm,
        rightMargin=18 * mm,
        topMargin=18 * mm,
        bottomMargin=20 * mm,
        title=f"Cyber Eval Lab report {run['id']}",
        author="Cyber Eval Lab",
    )
    document.build(story, onFirstPage=footer, onLaterPages=footer)
    return buffer.getvalue()
