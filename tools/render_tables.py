"""Render the README tables with Playwright and Google Chrome."""

from html import escape
from pathlib import Path

from playwright.sync_api import sync_playwright

from render_results import BASELINE, FCR, FCR_SA, METHODS, ROOT, read_results


def change(value, baseline, *, points=False):
    delta = value - baseline if points else 100 * (value / baseline - 1)
    sign = "−" if delta < 0 else "+" if delta > 0 else ""
    amount = f'{abs(delta):.2f}<span class="pp"> pp</span>' if points else f"{abs(delta):.1f}%"
    return f'<span class="chg">{sign}{amount}</span>'


def section(name, rows, methods):
    best = (min, min, max)
    optima = [fn(row[i] for row in rows.values()) for i, fn in enumerate(best)]
    baseline = rows[BASELINE]
    parts = [f"""<section><div class="row head">
        <div class="method">{escape(name)}</div>
        <div class="metric f1">F1 (%) ↑</div>
        <div class="metric tokens">Tokens / PR ↓</div>
        <div class="metric time">Time / PR ↓</div>
        <div class="speed">Speedup ↑</div></div>"""]
    for method in methods:
        values = rows[method]
        style = {BASELINE: "reference", FCR_SA: "fcr-sa", FCR: "fcr"}.get(method, "")
        badge = '<span class="baseline">Baseline</span>' if method == BASELINE else ""
        parts.append(f'<div class="row data {style}"><div class="method">{escape(method)}{badge}</div>')
        for i, metric, fmt in ((2, "f1", "{:.2f}"), (0, "tokens", "{:,.1f}k"), (1, "time", "{:.2f} s")):
            weight = "best" if values[i] == optima[i] else ""
            delta = change(values[i], baseline[i], points=i == 2) if method in (FCR, FCR_SA) else ""
            parts.append(f'<div class="metric {metric}"><span class="val {weight}">'
                         f'{fmt.format(values[i])}</span>{delta}</div>')
        parts.append(f'<div class="speed">{baseline[1] / values[1]:.2f}×</div></div>')
    return "".join(parts) + "</section>"


def render(page, table, dimension, methods, stem, title, subtitle):
    rows = read_results(table, dimension, methods)
    body = "".join(section(label, group, methods) for label, group in rows.items())
    css = Path(__file__).with_name("results.css").read_text(encoding="utf-8")
    for theme in ("light", "dark"):
        page.set_content(f"""<!doctype html><meta charset="utf-8"><style>{css}</style>
            <article class="{theme}"><header><h1>{title}</h1><span>{subtitle}</span></header>{body}
            <footer><span>Changes and speedups are relative to <b>{BASELINE}</b>.</span>
            <span>k = thousand tokens &nbsp; · &nbsp; pp = percentage points</span></footer></article>""")
        overflow = page.locator(".method,.val,.chg,.metric,.speed").evaluate_all(
            "cells => cells.filter(c => c.scrollWidth > c.clientWidth + 1).map(c => c.textContent)"
        )
        if overflow:
            raise ValueError(f"Table {table} has overflowing cells: {overflow}")
        page.locator("article").screenshot(path=ROOT / "assets" / f"{stem}-{theme}.png")


if __name__ == "__main__":
    with sync_playwright() as playwright:
        browser = playwright.chromium.launch(channel="chrome")
        page = browser.new_page(viewport={"width": 1240, "height": 1400}, device_scale_factor=2)
        render(page, 1, "dataset", METHODS, "benchmarks", "Benchmark results", "DeepSeek-V4.1-Flash")
        render(page, 2, "model", (BASELINE, FCR_SA, FCR), "models", "Results by model", "AACR-Bench v2")
        browser.close()
