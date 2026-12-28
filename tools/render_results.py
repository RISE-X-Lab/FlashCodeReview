"""Draw supplementary bar charts from Tables 1 and 2 using the standard library."""

import csv
from pathlib import Path
from xml.sax.saxutils import escape

ROOT = Path(__file__).resolve().parents[1]
DATA = ROOT / "bench/results"
BASELINE = "OpenCodeReview"
FCR = "FlashCodeReview"
FCR_SA = "FlashCodeReview (w/ SA)"
METHODS = ("Claude Code", "Codex", "GitHub Copilot CLI", BASELINE, FCR_SA, FCR)
METRICS = ("tokens_per_pr_k", "seconds_per_pr", "f1_pct")


def read_results(table, dimension, methods):
    results = {}
    with (DATA / f"flashcodereview-table-{table}.csv").open(encoding="utf-8", newline="") as source:
        for row in csv.DictReader(source):
            group = results.setdefault(row[dimension], {})
            if row["method"] in group:
                raise ValueError(f"Duplicate row for {row[dimension]} and {row['method']}")
            group[row["method"]] = tuple(float(row[name]) for name in METRICS)
    if not results or any(set(group) != set(methods) for group in results.values()):
        raise ValueError(f"Incomplete comparison in Table {table}")
    return results


def render(results, methods, dark, by_model):
    ink, muted = ("#edf4fc", "#becde0") if dark else ("#132740", "#445d7a")
    bg, stripe = ("#101925", "#1c2a3d") if dark else ("#ffffff", "#edf3fa")
    rule, rail = ("#32465d", "#243347") if dark else ("#cbd9e8", "#eaf0f5")
    teal, blue = ("#65e0be", "#92baff") if dark else ("#00765e", "#2758a3")
    colors = ("#8194ac", "#77aafc", "#3bd4aa") if dark else ("#879ab2", "#5289d9", "#00a883")
    group_height = 53 + 36 * len(methods)
    height = 222 + len(results) * group_height
    title = "Model comparison on AACR-Bench v2" if by_model else "Code review across three benchmarks"
    svg = [
        f'<svg xmlns="http://www.w3.org/2000/svg" width="1200" height="{height}" viewBox="0 0 1200 {height}">',
        f'<title>{title}</title>',
        '<desc>All bars start at zero. Scales are shared across datasets within each metric.</desc>',
        '<style>text{font-family:Arial,Helvetica,sans-serif;font-variant-numeric:tabular-nums}</style>',
    ]

    def rect(x, y, width, h, color, radius=0):
        svg.append(f'<rect x="{x}" y="{y}" width="{width:.2f}" height="{h}" rx="{radius}" fill="{color}"/>')

    def text(x, y, label, size=20, color=ink, weight=400, anchor="start"):
        svg.append(f'<text x="{x}" y="{y}" font-size="{size}" font-weight="{weight}" '
                   f'text-anchor="{anchor}" fill="{color}">{escape(label)}</text>')

    rect(1, 1, 1198, height - 2, bg, 18)
    svg.append(f'<rect x="1" y="1" width="1198" height="{height-2}" rx="18" stroke="{rule}" fill="none"/>')
    text(25, 34, title, 24, ink, 700)
    text(1174, 34, "Gains compare FlashCodeReview (w/ SA) with OpenCodeReview", 17, muted, anchor="end")

    # Label each maximum with its own dataset. The best F1 gain and speedup
    # come from different benchmarks.
    gains = {}
    for dataset, rows in results.items():
        baseline, with_sa = rows[BASELINE], rows[FCR_SA]
        gains[dataset] = (100 * (1 - with_sa[0] / baseline[0]), baseline[1] / with_sa[1], with_sa[2] - baseline[2])
    if by_model:
        savings, speedups, points = zip(*gains.values())
        higher = sum(p > 0 for p in points)
        ties = sum(p == 0 for p in points)
        text(26, 92, f"{min(savings):.1f}–{max(savings):.1f}%", 50, teal, 700)
        text(26, 124, "fewer tokens per PR", 20, muted, 700)
        text(476, 92, f"{min(speedups):.1f}–{max(speedups):.1f}×", 46, blue, 700)
        text(476, 124, "review speedup", 20, muted, 700)
        text(834, 92, f"{higher} higher · {ties} tied", 39, blue, 700)
        text(834, 124, "F1 across models", 20, muted, 700)
    else:
        highlights = (
            (26, 221, "{:.1f}%", "fewer tokens per PR", teal),
            (476, 584, "{:.1f}×", "review speedup", blue),
            (835, 986, "+{:.2f}", "F1 points", blue),
        )
        for i, (x, label_x, fmt, label, color) in enumerate(highlights):
            dataset = max(gains, key=lambda name: gains[name][i])
            text(x, 109, fmt.format(gains[dataset][i]), 62 if i == 0 else 48, color, 700)
            text(label_x, 82, label, 19, ink, 700)
            text(label_x, 109, dataset, 18, muted)
    for x in (445, 797):
        rect(x, 60, 1, 65 if by_model else 56, rule)

    # Maintain a common linear scale per column, including the short token bars.
    columns = (
        (555, 247, 908, "Tokens / PR ↓", "{:,.1f}k"),
        (943, 130, 1174, "Seconds / PR ↓", "{:.2f}"),
        (319, 111, 510, "F1 (%) ↑", "{:.2f}"),
    )
    maxima = [max(row[i] for rows in results.values() for row in rows.values()) for i in range(3)]
    text(26, 160, "Method", 20, muted, 700)
    for x, _, _, label, _ in columns:
        text(x, 160, label, 20, muted, 700)
    for index, (dataset, rows) in enumerate(results.items()):
        y = 174 + index * group_height
        rect(15, y, 1170, 32, stripe, 6)
        text(26, y + 23, dataset, 21, ink, 700)
        text(908, y + 23, f"−{gains[dataset][0]:.1f}% tokens", 18, teal, 700, "end")
        text(1174, y + 23, f"{gains[dataset][1]:.1f}× speedup", 18, blue, 700, "end")
        text(510, y + 23, f"{gains[dataset][2]:+.2f} pp" if gains[dataset][2] else "F1 tied", 18, blue, 700, "end")
        for j, method in enumerate(methods):
            center = y + 55 + 36 * j
            tone = 2 if method == FCR_SA else 1 if method == FCR else 0
            color = (muted, blue, teal)[tone]
            text(26, center + 7, method, 20, color, 700 if tone else 400)
            for i, (x, width, right, _, fmt) in enumerate(columns):
                value = rows[method][i]
                rect(x, center - 7, width, 14, rail, 3)
                rect(x, center - 7, width * value / maxima[i], 14, colors[tone], 2)
                best = (max if i == 2 else min)(row[i] for row in rows.values())
                text(right, center + 7, fmt.format(value), 21, color, 700 if value == best else 400, "end")
    savings = max(100 * (1 - row[FCR][0] / row[BASELINE][0]) for row in results.values())
    text(26, height - 18, f"{FCR} uses up to {savings:.1f}% fewer tokens than OpenCodeReview.", 17, blue, 700)
    text(1175, height - 18, "k = thousand tokens     ·     pp = percentage points", 17, muted, anchor="end")
    svg.append("</svg>")
    return "\n".join(svg) + "\n"


if __name__ == "__main__":
    for table, name, dimension, methods in (
        (1, "results", "dataset", METHODS),
        (2, "models", "model", (BASELINE, FCR_SA, FCR)),
    ):
        results = read_results(table, dimension, methods)
        for theme in ("light", "dark"):
            output = ROOT / f"assets/{name}-{theme}.svg"
            chart = render(results, methods, theme == "dark", dimension == "model")
            output.write_text(chart, encoding="utf-8")
