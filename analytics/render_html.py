#!/usr/bin/env python3
"""Render a self-contained HTML Watch Usage Analytics report from DuckDB JSON exports."""

from __future__ import annotations

import html
import json
import sys
from pathlib import Path

# Simplified world landmass polygons as lists of (lon, lat) pairs (equirectangular, lat -58..85).
WORLD_POLYGONS: list[list[tuple[float, float]]] = [
    # North & Central America
    [
        (-168, 66), (-162, 70), (-150, 71), (-136, 69), (-124, 70), (-110, 68),
        (-95, 69), (-82, 66), (-79, 62), (-65, 60), (-55, 52), (-60, 46),
        (-67, 45), (-70, 42), (-75, 39), (-76, 35), (-81, 31), (-80, 25),
        (-83, 29), (-89, 30), (-97, 26), (-97, 21), (-90, 21), (-87, 21),
        (-88, 16), (-83, 15), (-83, 10), (-78, 8), (-81, 8), (-85, 10),
        (-92, 15), (-105, 19), (-110, 24), (-114, 31), (-117, 32), (-122, 37),
        (-124, 42), (-124, 48), (-130, 54), (-138, 59), (-150, 61), (-162, 55),
        (-166, 60), (-168, 66),
    ],
    # Greenland
    [
        (-52, 60), (-43, 60), (-35, 66), (-22, 70), (-18, 77), (-25, 82),
        (-45, 83), (-62, 81), (-72, 77), (-58, 73), (-53, 67), (-52, 60),
    ],
    # Baffin / Arctic Islands
    [(-82, 72), (-70, 70), (-64, 65), (-75, 64), (-84, 68), (-82, 72)],
    # Cuba & Hispaniola
    [(-85, 22), (-75, 20), (-74, 21), (-82, 23), (-85, 22)],
    [(-74, 19), (-68, 18), (-69, 20), (-74, 20), (-74, 19)],
    # South America
    [
        (-78, 9), (-72, 12), (-62, 10), (-52, 5), (-48, 0), (-35, -6),
        (-38, -13), (-41, -22), (-48, -26), (-53, -34), (-58, -38), (-65, -43),
        (-67, -50), (-68, -55), (-73, -54), (-75, -46), (-72, -35), (-70, -18),
        (-77, -12), (-81, -5), (-79, 1), (-78, 9),
    ],
    # Iceland
    [(-24, 64), (-14, 64), (-14, 66), (-23, 66), (-24, 64)],
    # Great Britain & Ireland
    [(-6, 50), (1, 51), (2, 53), (-2, 56), (-5, 59), (-6, 56), (-4, 53), (-6, 50)],
    [(-10, 52), (-6, 52), (-6, 55), (-10, 55), (-10, 52)],
    # Eurasia (Continental Europe + Asia)
    [
        (-9, 37), (-9, 43), (-2, 43), (-4, 48), (2, 51), (8, 54), (10, 57),
        (14, 55), (20, 55), (24, 59), (28, 60), (21, 63), (18, 60), (12, 56),
        (5, 60), (10, 64), (18, 69), (28, 71), (40, 68), (55, 69), (70, 72),
        (90, 74), (110, 74), (135, 72), (160, 70), (178, 66), (170, 60),
        (160, 58), (156, 51), (142, 54), (135, 44), (129, 35), (126, 38),
        (122, 40), (118, 38), (122, 31), (119, 25), (110, 20), (108, 16),
        (109, 12), (104, 10), (100, 14), (103, 2), (100, 6), (98, 16),
        (90, 22), (82, 16), (77, 8), (72, 20), (67, 25), (56, 26),
        (50, 30), (59, 22), (52, 15), (43, 13), (38, 22), (34, 28),
        (35, 36), (27, 37), (26, 41), (22, 37), (19, 41), (14, 45),
        (16, 40), (12, 42), (7, 44), (3, 42), (-5, 36), (-9, 37),
    ],
    # Africa
    [
        (-17, 15), (-13, 28), (-6, 36), (10, 37), (11, 33), (25, 32),
        (33, 31), (38, 22), (43, 12), (51, 12), (45, 2), (40, -5),
        (40, -15), (35, -24), (28, -33), (18, -34), (14, -22), (12, -12),
        (9, -1), (9, 4), (2, 6), (-8, 5), (-16, 11), (-17, 15),
    ],
    # Madagascar
    [(44, -25), (47, -25), (50, -15), (49, -12), (44, -18), (44, -25)],
    # Sri Lanka
    [(80, 6), (82, 7), (81, 10), (80, 9), (80, 6)],
    # Japan
    [(130, 31), (135, 34), (141, 36), (141, 41), (145, 44), (141, 45), (139, 39), (131, 34), (130, 31)],
    # Taiwan & Philippines
    [(120, 22), (122, 25), (121, 25), (120, 22)],
    [(120, 14), (123, 18), (126, 11), (125, 6), (122, 7), (120, 14)],
    # Sumatra, Java, Borneo, Sulawesi, New Guinea
    [(95, 5), (105, -6), (103, -6), (95, 3), (95, 5)],
    [(105, -7), (115, -8), (114, -7), (106, -6), (105, -7)],
    [(109, 2), (117, 7), (119, 1), (115, -4), (110, -3), (109, 2)],
    [(119, -5), (125, 2), (121, -2), (119, -5)],
    [(131, -1), (141, -3), (150, -10), (143, -9), (134, -4), (131, -1)],
    # Australia & Tasmania
    [
        (114, -22), (122, -18), (131, -12), (136, -12), (142, -11), (146, -18),
        (153, -27), (150, -37), (141, -38), (136, -35), (128, -32), (115, -34),
        (113, -26), (114, -22),
    ],
    [(145, -41), (148, -41), (147, -43), (145, -43), (145, -41)],
    # New Zealand
    [(173, -35), (178, -38), (175, -41), (173, -38), (173, -35)],
    [(171, -41), (174, -42), (168, -46), (166, -45), (171, -41)],
]

LAT_MAX = 85.0
LAT_MIN = -58.0
MAP_W = 1000.0
MAP_H = 500.0


def project(lon: float, lat: float) -> tuple[float, float]:
    x = (lon + 180.0) / 360.0 * MAP_W
    y = (LAT_MAX - lat) / (LAT_MAX - LAT_MIN) * MAP_H
    return round(x, 1), round(y, 1)


def build_world_svg_paths() -> str:
    paths = []
    for ring in WORLD_POLYGONS:
        pts = [project(lon, lat) for lon, lat in ring]
        d = "M" + "L".join(f"{x},{y}" for x, y in pts) + "Z"
        paths.append(f'<path d="{d}"/>')
    return "".join(paths)


def load_json_file(path: Path) -> list[dict]:
    if not path.is_file():
        return []
    text = path.read_text(encoding="utf-8").strip()
    if not text:
        return []
    data = json.loads(text)
    return data if isinstance(data, list) else []


def load_payload(data_dir: Path) -> dict:
    meta = json.loads((data_dir / "meta.json").read_text(encoding="utf-8"))
    slices: dict[str, dict] = {}
    views = [
        "01_uniq_devices_month",
        "02_uniq_devices_today",
        "03_uniq_devices_hourly",
        "04_devices_range",
        "05_devices_total",
        "06_versions_range",
        "07_versions_total",
        "08_locations_range",
        "09_countries_range",
        "10_apps_and_sources",
        "11_monthly_history",
        "12_currency_pairs_range",
        "13_daily_traffic_range",
    ]
    for app_slice in ("all", "ya-watchface", "twf"):
        sdir = data_dir / app_slice
        entry: dict[str, object] = {}
        summary_rows = load_json_file(sdir / "summary.json")
        entry["summary"] = summary_rows[0] if summary_rows else {}
        for v in views:
            entry[v] = load_json_file(sdir / f"{v}.json")
        slices[app_slice] = entry
    return {"meta": meta, "slices": slices}


HTML_TEMPLATE = r"""<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>__TITLE__</title>
<style>
  :root {
    --bg: #f6f7f9;
    --surface: #ffffff;
    --surface-alt: #f0f2f6;
    --border: #dfe3eb;
    --text: #14181f;
    --muted: #5c6678;
    --accent: #2563eb;
    --accent-soft: rgba(37, 99, 235, 0.14);
    --green: #059669;
    --amber: #d97706;
    --red: #dc2626;
    --purple: #7c3aed;
    --map-land: #e2e8f0;
    --map-stroke: #cbd5e1;
    --grid: #e8ecf2;
    --shadow: 0 1px 2px rgba(15, 23, 42, 0.05);
  }
  @media (prefers-color-scheme: dark) {
    :root:not([data-theme="light"]) {
      --bg: #0c1017;
      --surface: #131924;
      --surface-alt: #1a2232;
      --border: #243044;
      --text: #e6edf6;
      --muted: #8b9bb4;
      --accent: #60a5fa;
      --accent-soft: rgba(96, 165, 250, 0.18);
      --green: #34d399;
      --amber: #fbbf24;
      --red: #f87171;
      --purple: #a78bfa;
      --map-land: #1e293b;
      --map-stroke: #334155;
      --grid: #1e2838;
      --shadow: 0 1px 3px rgba(0, 0, 0, 0.35);
    }
  }
  :root[data-theme="dark"] {
    --bg: #0c1017;
    --surface: #131924;
    --surface-alt: #1a2232;
    --border: #243044;
    --text: #e6edf6;
    --muted: #8b9bb4;
    --accent: #60a5fa;
    --accent-soft: rgba(96, 165, 250, 0.18);
    --green: #34d399;
    --amber: #fbbf24;
    --red: #f87171;
    --purple: #a78bfa;
    --map-land: #1e293b;
    --map-stroke: #334155;
    --grid: #1e2838;
    --shadow: 0 1px 3px rgba(0, 0, 0, 0.35);
  }
  * { box-sizing: border-box; }
  body {
    margin: 0;
    background: var(--bg);
    color: var(--text);
    font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, Inter, sans-serif;
    font-size: 14px;
    line-height: 1.45;
  }
  .wrap { max-width: 1400px; margin: 0 auto; padding: 20px 20px 48px; }
  header {
    display: flex; flex-wrap: wrap; align-items: center; justify-content: space-between;
    gap: 12px; margin-bottom: 18px; padding-bottom: 14px; border-bottom: 1px solid var(--border);
  }
  .title-group h1 { margin: 0; font-size: 20px; font-weight: 700; letter-spacing: -0.02em; }
  .meta-line { margin-top: 4px; color: var(--muted); font-size: 12px; display: flex; flex-wrap: wrap; gap: 10px; }
  .controls { display: flex; align-items: center; gap: 8px; flex-wrap: wrap; }
  .seg {
    display: inline-flex; background: var(--surface-alt); border: 1px solid var(--border);
    border-radius: 8px; padding: 2px; gap: 2px;
  }
  .seg button, .btn {
    border: 0; background: transparent; color: var(--muted); font: inherit; font-size: 12px;
    font-weight: 600; padding: 5px 10px; border-radius: 6px; cursor: pointer;
  }
  .seg button.active { background: var(--surface); color: var(--text); box-shadow: var(--shadow); }
  .btn { border: 1px solid var(--border); background: var(--surface); color: var(--text); }
  .btn:hover, .seg button:hover { color: var(--text); }

  .kpis {
    display: grid; grid-template-columns: repeat(auto-fit, minmax(210px, 1fr));
    gap: 12px; margin-bottom: 16px;
  }
  .kpi {
    background: var(--surface); border: 1px solid var(--border); border-radius: 10px;
    padding: 14px 16px; box-shadow: var(--shadow);
  }
  .kpi-label { font-size: 11px; text-transform: uppercase; letter-spacing: 0.05em; color: var(--muted); font-weight: 600; }
  .kpi-val { font-size: 26px; font-weight: 700; margin-top: 4px; letter-spacing: -0.02em; font-variant-numeric: tabular-nums; }
  .kpi-sub { font-size: 12px; color: var(--muted); margin-top: 3px; font-variant-numeric: tabular-nums; }

  .grid-2 { display: grid; grid-template-columns: repeat(2, minmax(0, 1fr)); gap: 16px; margin-bottom: 16px; }
  .grid-map { display: grid; grid-template-columns: minmax(0, 1.55fr) minmax(0, 1fr); gap: 16px; margin-bottom: 16px; }
  .card {
    background: var(--surface); border: 1px solid var(--border); border-radius: 10px;
    padding: 16px; box-shadow: var(--shadow); margin-bottom: 16px; min-width: 0;
  }
  .grid-2 > .card, .grid-map > .card { margin-bottom: 0; }
  .card-head {
    display: flex; align-items: center; justify-content: space-between; gap: 10px;
    margin-bottom: 10px; flex-wrap: wrap;
  }
  .card-title { font-size: 14px; font-weight: 700; margin: 0; }
  .card-sub { font-size: 12px; color: var(--muted); }
  .legend { display: flex; gap: 12px; font-size: 12px; color: var(--muted); align-items: center; flex-wrap: wrap; }
  .swatch { width: 10px; height: 10px; border-radius: 2px; display: inline-block; margin-right: 4px; vertical-align: -1px; }

  .chart-box { position: relative; width: 100%; overflow: hidden; }
  .chart-box svg { display: block; width: 100%; height: auto; }
  .axis-text { fill: var(--muted); font-size: 11px; font-variant-numeric: tabular-nums; }
  .grid-line { stroke: var(--grid); stroke-width: 1; }
  .map-land path { fill: var(--map-land); stroke: var(--map-stroke); stroke-width: 0.6; }
  .map-dot { fill: var(--accent); fill-opacity: 0.55; stroke: var(--accent); stroke-width: 1; cursor: pointer; }
  .map-dot:hover { fill-opacity: 0.9; stroke-width: 1.8; }
  .map-svg { cursor: grab; touch-action: none; user-select: none; }
  .map-svg.dragging { cursor: grabbing; }
  .map-controls { display: inline-flex; align-items: center; gap: 4px; }
  .map-controls .btn { padding: 3px 8px; font-size: 12px; }
  .map-zoom-lbl { font-size: 11px; color: var(--muted); min-width: 34px; text-align: center; font-variant-numeric: tabular-nums; }

  .bar-list { display: flex; flex-direction: column; gap: 7px; }
  .bar-row { display: grid; grid-template-columns: minmax(90px, 160px) 1fr auto; gap: 10px; align-items: center; font-size: 12px; }
  .bar-label { white-space: nowrap; overflow: hidden; text-overflow: ellipsis; }
  .bar-track { height: 14px; background: var(--surface-alt); border-radius: 4px; overflow: hidden; }
  .bar-fill { height: 100%; background: var(--accent); border-radius: 4px; min-width: 2px; }
  .bar-val { font-variant-numeric: tabular-nums; color: var(--muted); text-align: right; min-width: 48px; }

  .table-tools { display: flex; gap: 8px; margin: 10px 0 8px; align-items: center; }
  .search {
    flex: 1; max-width: 260px; padding: 5px 9px; border-radius: 6px;
    border: 1px solid var(--border); background: var(--surface-alt); color: var(--text); font: inherit; font-size: 12px;
  }
  .tbl-wrap { max-height: 290px; overflow: auto; border: 1px solid var(--border); border-radius: 8px; }
  table { width: 100%; border-collapse: collapse; font-size: 12px; font-variant-numeric: tabular-nums; }
  th, td { padding: 6px 10px; text-align: left; border-bottom: 1px solid var(--border); }
  th { position: sticky; top: 0; background: var(--surface-alt); font-weight: 600; color: var(--muted); cursor: pointer; user-select: none; }
  th.num, td.num { text-align: right; }
  tr:last-child td { border-bottom: 0; }
  .pill { display: inline-block; padding: 1px 6px; border-radius: 99px; font-size: 11px; background: var(--surface-alt); color: var(--muted); }
  .empty { padding: 28px 12px; text-align: center; color: var(--muted); font-size: 13px; }
  .src-grid { display: grid; grid-template-columns: repeat(auto-fit, minmax(220px, 1fr)); gap: 12px; }
  .src-box { background: var(--surface-alt); border-radius: 8px; padding: 10px 12px; }
  .src-box h4 { margin: 0 0 8px; font-size: 12px; color: var(--muted); text-transform: uppercase; letter-spacing: 0.04em; }

  #tooltip {
    position: fixed; pointer-events: none; z-index: 100; display: none;
    background: var(--text); color: var(--bg); padding: 6px 10px; border-radius: 6px;
    font-size: 12px; line-height: 1.35; box-shadow: 0 4px 12px rgba(0,0,0,0.25); max-width: 280px;
  }
  footer { margin-top: 24px; color: var(--muted); font-size: 12px; text-align: center; }

  @media (max-width: 960px) {
    .grid-2, .grid-map { grid-template-columns: 1fr; }
  }
</style>
</head>
<body>
<div class="wrap">
  <header>
    <div class="title-group">
      <h1>wf-proxy Watch Usage Analytics</h1>
      <div class="meta-line" id="meta-line"></div>
    </div>
    <div class="controls">
      <div class="seg" id="app-tabs" role="tablist" aria-label="App filter">
        <button data-app="all" class="active">All Apps</button>
        <button data-app="ya-watchface">ya-watchface</button>
        <button data-app="twf">twf</button>
      </div>
      <button class="btn" id="theme-btn" type="button">Theme</button>
    </div>
  </header>

  <p class="card-sub">App/device pairs count each Device ID once per App Name. Distinct Device IDs count once across apps.
    Missing App Names default to ya-watchface. Both counts include shared placeholders.</p>
  <section class="kpis" id="kpis"></section>

  <div class="grid-2">
    <section class="card">
      <div class="card-head">
        <div>
          <h2 class="card-title">Daily App/Device Pairs (Last 30 Closed UTC Days)</h2>
          <div class="card-sub">New pairs first appeared that day. Old pairs appeared earlier.</div>
        </div>
        <div class="legend">
          <span><i class="swatch" style="background:var(--accent)"></i>Old</span>
          <span><i class="swatch" style="background:var(--green)"></i>New</span>
        </div>
      </div>
      <div class="chart-box" id="chart-daily-watches"></div>
    </section>

    <section class="card">
      <div class="card-head">
        <div>
          <h2 class="card-title">Daily Requests &amp; Latency (Range)</h2>
          <div class="card-sub">Bars: requests &middot; Line: post-cutover p95 latency (ms)</div>
        </div>
        <div class="legend">
          <span><i class="swatch" style="background:var(--purple)"></i>Requests</span>
          <span><i class="swatch" style="background:var(--amber)"></i>p95 ms</span>
        </div>
      </div>
      <div class="chart-box" id="chart-daily-traffic"></div>
    </section>
  </div>

  <section class="card">
    <div class="card-head">
      <div>
        <h2 class="card-title">All-Time Monthly History</h2>
        <div class="card-sub">Full archive across migrated Postgres history and live S3 events</div>
      </div>
      <div class="seg" id="monthly-mode">
        <button data-mode="watches" class="active">App/Device Pairs</button>
        <button data-mode="requests">Requests</button>
      </div>
    </div>
    <div class="chart-box" id="chart-monthly"></div>
  </section>

  <section class="card">
    <div class="card-head">
      <div>
        <h2 class="card-title">Hourly Distinct Device IDs (Range, UTC)</h2>
        <div class="card-sub">Completed UTC hours only</div>
      </div>
    </div>
    <div class="chart-box" id="chart-hourly"></div>
  </section>

  <div class="grid-map">
    <section class="card">
      <div class="card-head">
        <div>
          <h2 class="card-title">Distinct Device IDs by Location (Range)</h2>
          <div class="card-sub">Scroll or double-click to zoom, drag to pan &middot; 0.01&deg; rounded</div>
        </div>
        <div class="map-controls">
          <button class="btn" id="map-zoom-out" type="button" aria-label="Zoom out">&minus;</button>
          <span class="map-zoom-lbl" id="map-zoom-lbl">1.0&times;</span>
          <button class="btn" id="map-zoom-in" type="button" aria-label="Zoom in">+</button>
          <button class="btn" id="map-zoom-reset" type="button">Reset</button>
        </div>
      </div>
      <div class="chart-box" id="chart-map"></div>
    </section>

    <section class="card">
      <div class="card-head">
        <div>
          <h2 class="card-title">Top Countries by Distinct Device IDs (Range)</h2>
          <div class="card-sub">Post-cutover Country Code &amp; Country Name</div>
        </div>
      </div>
      <div id="chart-countries"></div>
    </section>
  </div>

  <div class="grid-2">
    <section class="card">
      <div class="card-head">
        <h2 class="card-title">Distinct Device IDs by Model</h2>
        <div class="seg" id="dev-mode">
          <button data-mode="range" class="active">Range</button>
          <button data-mode="total">All-Time</button>
        </div>
      </div>
      <div id="chart-devices"></div>
      <div class="table-tools">
        <input class="search" id="search-devices" placeholder="Filter device models..." type="search">
      </div>
      <div class="tbl-wrap" id="tbl-devices"></div>
    </section>

    <section class="card">
      <div class="card-head">
        <h2 class="card-title">Distinct Device IDs by Watch Face Version</h2>
        <div class="seg" id="ver-mode">
          <button data-mode="range" class="active">Range</button>
          <button data-mode="total">All-Time</button>
        </div>
      </div>
      <div id="chart-versions"></div>
      <div class="table-tools">
        <input class="search" id="search-versions" placeholder="Filter versions..." type="search">
      </div>
      <div class="tbl-wrap" id="tbl-versions"></div>
    </section>
  </div>

  <div class="grid-2">
    <section class="card">
      <div class="card-head">
        <div>
          <h2 class="card-title">Locations Table (Range)</h2>
          <div class="card-sub">All resolved Location Display Names in range</div>
        </div>
      </div>
      <div class="table-tools">
        <input class="search" id="search-locations" placeholder="Filter locations or country code..." type="search">
      </div>
      <div class="tbl-wrap" id="tbl-locations"></div>
    </section>

    <section class="card">
      <div class="card-head">
        <div>
          <h2 class="card-title">Top FX Currency Pairs (Range)</h2>
          <div class="card-sub">Distinct Device IDs and requests per currency pair</div>
        </div>
      </div>
      <div id="chart-fx"></div>
    </section>
  </div>

  <section class="card">
    <div class="card-head">
      <div>
        <h2 class="card-title">Apps, Providers &amp; Section Sources</h2>
        <div class="card-sub">Range requests (cache / remote / stale / skipped / error / legacy)</div>
      </div>
    </div>
    <div class="src-grid" id="sources-grid"></div>
  </section>

  <footer id="footer-line"></footer>
</div>
<div id="tooltip"></div>

<script id="report-data" type="application/json">__JSON_DATA__</script>
<script>
(() => {
  const DATA = JSON.parse(document.getElementById("report-data").textContent);
  const WORLD_PATHS = `__WORLD_PATHS__`;
  const LAT_MAX = 85, LAT_MIN = -58, MAP_W = 1000, MAP_H = 500;

  const state = {
    app: DATA.meta.default_app || "all",
    monthlyMode: "watches",
    devMode: "range",
    verMode: "range",
    devFilter: "",
    verFilter: "",
    locFilter: "",
    mapView: { x: 0, y: 0, w: MAP_W, h: MAP_H },
  };

  const fmt = new Intl.NumberFormat("en-US");
  const num = (v) => (v == null || Number.isNaN(Number(v)) ? "0" : fmt.format(Number(v)));
  const esc = (s) => String(s ?? "").replace(/[&<>"']/g, (c) => ({ "&":"&amp;","<":"&lt;",">":"&gt;",'"':"&quot;","'":"&#39;" }[c]));

  const tip = document.getElementById("tooltip");
  function showTip(ev, text) {
    tip.textContent = text;
    tip.style.display = "block";
    const x = Math.min(window.innerWidth - tip.offsetWidth - 12, ev.clientX + 12);
    const y = Math.max(12, ev.clientY - tip.offsetHeight - 12);
    tip.style.left = Math.max(12, x) + "px";
    tip.style.top = y + "px";
  }
  function hideTip() { tip.style.display = "none"; }

  function bindTips(container) {
    container.querySelectorAll("[data-tip]").forEach((el) => {
      el.addEventListener("mousemove", (e) => showTip(e, el.getAttribute("data-tip")));
      el.addEventListener("mouseleave", hideTip);
    });
  }

  function renderMeta() {
    const m = DATA.meta;
    document.getElementById("meta-line").innerHTML =
      `<span>Range: <strong>${esc(m.from_date)}</strong> &rarr; <strong>${esc(m.to_date)}</strong> UTC</span>` +
      `<span>Generated: ${esc(m.generated_at_utc)}</span>` +
      `<span>Source: ${esc(m.source_label)}</span>`;
    document.getElementById("footer-line").textContent =
      `Generated from aggregated Watch Usage Events (${m.source_label}). No raw Device IDs are included in this report.`;
  }

  function renderKPIs(slice) {
    const today = (slice["02_uniq_devices_today"] && slice["02_uniq_devices_today"][0]) || { New: 0, Old: 0, Total: 0 };
    const sum = slice.summary || {};
    const srcRows = slice["10_apps_and_sources"] || [];
    let cacheReqs = 0, liveReqs = 0;
    for (const r of srcRows) {
      if (r.section === "location_source" || r.section === "weather_source" || r.section === "exchange_source") {
        if (r.label === "cache") cacheReqs += Number(r.range_requests || 0);
        if (["cache", "remote", "stale", "error"].includes(r.label)) liveReqs += Number(r.range_requests || 0);
      }
    }
    const cachePct = liveReqs > 0 ? ((cacheReqs / liveReqs) * 100).toFixed(1) + "%" : "n/a";
    const traffic = slice["13_daily_traffic_range"] || [];
    const latDays = traffic.filter((d) => d.p95_ms != null);
    const latestLat = latDays.length ? latDays[latDays.length - 1] : null;
    const err5xx = traffic.reduce((a, d) => a + Number(d.errors_5xx || 0), 0);

    const cards = [
      { label: "App/Device Pairs Today (UTC)", val: num(today.Total), sub: `${num(today.New)} new · ${num(today.Old)} returning` },
      { label: "Device IDs in Range", val: num(sum.range_devices), sub: `${num(sum.range_requests)} requests` },
      { label: "All-Time Device IDs", val: num(sum.total_devices), sub: `${num(sum.total_requests)} total requests` },
      { label: "Post-Cutover Cache Hit", val: cachePct, sub: liveReqs > 0 ? `${num(cacheReqs)} / ${num(liveReqs)} section calls` : "no post-cutover traffic" },
      { label: "Latest p95 Latency", val: latestLat ? `${num(latestLat.p95_ms)} ms` : "n/a", sub: latestLat ? `p50 ${num(latestLat.p50_ms)} ms · ${num(err5xx)} 5xx in range` : "post-cutover only" },
    ];
    document.getElementById("kpis").innerHTML = cards.map((c) =>
      `<div class="kpi"><div class="kpi-label">${esc(c.label)}</div><div class="kpi-val">${esc(c.val)}</div><div class="kpi-sub">${esc(c.sub)}</div></div>`
    ).join("");
  }

  function niceMax(v) {
    if (v <= 0) return 10;
    const p = Math.pow(10, Math.floor(Math.log10(v)));
    const n = v / p;
    return (n <= 1 ? 1 : n <= 2 ? 2 : n <= 5 ? 5 : 10) * p;
  }

  function renderStackedBars(elId, rows, labelKey, oldKey, newKey, totalKey, extraTipFn) {
    const el = document.getElementById(elId);
    if (!rows.length) { el.innerHTML = `<div class="empty">No data in this slice.</div>`; return; }
    const W = 640, H = 230, padL = 46, padR = 12, padT = 12, padB = 34;
    const cw = W - padL - padR, ch = H - padT - padB;
    const maxV = niceMax(Math.max(...rows.map((r) => Number(r[totalKey] || 0))));
    const step = cw / rows.length;
    const bw = Math.max(2, Math.min(22, step * 0.74));
    let grid = "";
    for (let i = 0; i <= 4; i++) {
      const val = (maxV / 4) * i;
      const y = padT + ch - (val / maxV) * ch;
      grid += `<line class="grid-line" x1="${padL}" y1="${y}" x2="${W - padR}" y2="${y}"/>` +
              `<text class="axis-text" x="${padL - 6}" y="${y + 4}" text-anchor="end">${num(Math.round(val))}</text>`;
    }
    const labelEvery = Math.max(1, Math.ceil(rows.length / 7));
    let bars = "", labels = "";
    rows.forEach((r, i) => {
      const oldV = Number(r[oldKey] || 0), newV = Number(r[newKey] || 0), totV = Number(r[totalKey] || 0);
      const x = padL + i * step + (step - bw) / 2;
      const hOld = (oldV / maxV) * ch, hNew = (newV / maxV) * ch;
      const yOld = padT + ch - hOld, yNew = yOld - hNew;
      const tipTxt = extraTipFn ? extraTipFn(r) : `${r[labelKey]}: ${num(totV)} app/device pairs (${num(newV)} new, ${num(oldV)} old)`;
      bars += `<g data-tip="${esc(tipTxt)}">` +
        `<rect x="${x.toFixed(1)}" y="${yOld.toFixed(1)}" width="${bw.toFixed(1)}" height="${Math.max(0, hOld).toFixed(1)}" fill="var(--accent)" rx="1"/>` +
        `<rect x="${x.toFixed(1)}" y="${yNew.toFixed(1)}" width="${bw.toFixed(1)}" height="${Math.max(0, hNew).toFixed(1)}" fill="var(--green)" rx="1"/>` +
        `<rect x="${(padL + i * step).toFixed(1)}" y="${padT}" width="${step.toFixed(1)}" height="${ch}" fill="transparent"/>` +
        `</g>`;
      if (i % labelEvery === 0 || i === rows.length - 1) {
        const lx = padL + i * step + step / 2;
        labels += `<text class="axis-text" x="${lx.toFixed(1)}" y="${H - 10}" text-anchor="middle">${esc(String(r[labelKey]).slice(0, 10))}</text>`;
      }
    });
    el.innerHTML = `<svg viewBox="0 0 ${W} ${H}">${grid}${bars}${labels}</svg>`;
    bindTips(el);
  }

  function renderDailyTraffic(rows) {
    const el = document.getElementById("chart-daily-traffic");
    if (!rows.length) { el.innerHTML = `<div class="empty">No data in this slice.</div>`; return; }
    const W = 640, H = 230, padL = 52, padR = 46, padT = 12, padB = 34;
    const cw = W - padL - padR, ch = H - padT - padB;
    const maxR = niceMax(Math.max(...rows.map((r) => Number(r.requests || 0))));
    const latVals = rows.map((r) => r.p95_ms).filter((v) => v != null).map(Number);
    const maxL = latVals.length ? niceMax(Math.max(...latVals)) : 0;
    const step = cw / rows.length;
    const bw = Math.max(2, Math.min(20, step * 0.72));
    let grid = "";
    for (let i = 0; i <= 4; i++) {
      const val = (maxR / 4) * i;
      const y = padT + ch - (val / maxR) * ch;
      grid += `<line class="grid-line" x1="${padL}" y1="${y}" x2="${W - padR}" y2="${y}"/>` +
              `<text class="axis-text" x="${padL - 6}" y="${y + 4}" text-anchor="end">${num(Math.round(val))}</text>`;
      if (maxL > 0) {
        const lval = (maxL / 4) * i;
        grid += `<text class="axis-text" x="${W - padR + 6}" y="${y + 4}" text-anchor="start">${num(Math.round(lval))}</text>`;
      }
    }
    const labelEvery = Math.max(1, Math.ceil(rows.length / 7));
    let bars = "", labels = "", linePts = [], dots = "";
    rows.forEach((r, i) => {
      const reqs = Number(r.requests || 0);
      const x = padL + i * step + (step - bw) / 2;
      const cx = padL + i * step + step / 2;
      const h = (reqs / maxR) * ch;
      const latTxt = r.p95_ms != null ? ` · p50 ${num(r.p50_ms)}ms / p95 ${num(r.p95_ms)}ms` : "";
      const errTxt = Number(r.errors_5xx || 0) > 0 ? ` · ${num(r.errors_5xx)} 5xx` : "";
      const tipTxt = `${r.dt}: ${num(reqs)} reqs (${num(r.devices)} distinct Device IDs)${latTxt}${errTxt}`;
      bars += `<g data-tip="${esc(tipTxt)}">` +
        `<rect x="${x.toFixed(1)}" y="${(padT + ch - h).toFixed(1)}" width="${bw.toFixed(1)}" height="${Math.max(0, h).toFixed(1)}" fill="var(--purple)" fill-opacity="0.78" rx="1"/>` +
        `<rect x="${(padL + i * step).toFixed(1)}" y="${padT}" width="${step.toFixed(1)}" height="${ch}" fill="transparent"/>` +
        `</g>`;
      if (r.p95_ms != null && maxL > 0) {
        const ly = padT + ch - (Number(r.p95_ms) / maxL) * ch;
        linePts.push(`${cx.toFixed(1)},${ly.toFixed(1)}`);
        dots += `<circle cx="${cx.toFixed(1)}" cy="${ly.toFixed(1)}" r="2.8" fill="var(--amber)"/>`;
      }
      if (i % labelEvery === 0 || i === rows.length - 1) {
        labels += `<text class="axis-text" x="${cx.toFixed(1)}" y="${H - 10}" text-anchor="middle">${esc(String(r.dt).slice(5))}</text>`;
      }
    });
    const line = linePts.length > 1 ? `<polyline fill="none" stroke="var(--amber)" stroke-width="2" points="${linePts.join(" ")}"/>` : "";
    el.innerHTML = `<svg viewBox="0 0 ${W} ${H}">${grid}${bars}${line}${dots}${labels}</svg>`;
    bindTips(el);
  }

  function renderMonthly(rows) {
    const el = document.getElementById("chart-monthly");
    if (!rows.length) { el.innerHTML = `<div class="empty">No monthly history in this slice.</div>`; return; }
    if (state.monthlyMode === "watches") {
      renderStackedBars("chart-monthly", rows, "month_utc", "Old", "New", "Total",
        (r) => `${r.month_utc}: ${num(r.Total)} app/device pairs (${num(r.New)} new, ${num(r.Old)} old) · ${num(r.requests)} reqs`);
      return;
    }
    const W = 1280, H = 240, padL = 64, padR = 16, padT = 14, padB = 34;
    const cw = W - padL - padR, ch = H - padT - padB;
    const maxV = niceMax(Math.max(...rows.map((r) => Number(r.requests || 0))));
    const step = cw / rows.length;
    const bw = Math.max(2, Math.min(18, step * 0.76));
    let grid = "";
    for (let i = 0; i <= 4; i++) {
      const val = (maxV / 4) * i;
      const y = padT + ch - (val / maxV) * ch;
      grid += `<line class="grid-line" x1="${padL}" y1="${y}" x2="${W - padR}" y2="${y}"/>` +
              `<text class="axis-text" x="${padL - 6}" y="${y + 4}" text-anchor="end">${num(Math.round(val))}</text>`;
    }
    const labelEvery = Math.max(1, Math.ceil(rows.length / 10));
    let bars = "", labels = "";
    rows.forEach((r, i) => {
      const v = Number(r.requests || 0);
      const x = padL + i * step + (step - bw) / 2;
      const h = (v / maxV) * ch;
      const tipTxt = `${r.month_utc}: ${num(v)} requests (${num(r.Total)} app/device pairs)`;
      bars += `<g data-tip="${esc(tipTxt)}">` +
        `<rect x="${x.toFixed(1)}" y="${(padT + ch - h).toFixed(1)}" width="${bw.toFixed(1)}" height="${Math.max(0, h).toFixed(1)}" fill="var(--purple)" rx="1"/>` +
        `<rect x="${(padL + i * step).toFixed(1)}" y="${padT}" width="${step.toFixed(1)}" height="${ch}" fill="transparent"/>` +
        `</g>`;
      if (i % labelEvery === 0 || i === rows.length - 1) {
        labels += `<text class="axis-text" x="${(padL + i * step + step / 2).toFixed(1)}" y="${H - 10}" text-anchor="middle">${esc(r.month_utc)}</text>`;
      }
    });
    el.innerHTML = `<svg viewBox="0 0 ${W} ${H}">${grid}${bars}${labels}</svg>`;
    bindTips(el);
  }

  function renderHourly(rows) {
    const el = document.getElementById("chart-hourly");
    if (!rows.length) { el.innerHTML = `<div class="empty">No completed hourly data in range.</div>`; return; }
    const W = 1280, H = 200, padL = 46, padR = 16, padT = 12, padB = 30;
    const cw = W - padL - padR, ch = H - padT - padB;
    const maxV = niceMax(Math.max(...rows.map((r) => Number(r.devices || 0))));
    let grid = "";
    for (let i = 0; i <= 4; i++) {
      const val = (maxV / 4) * i;
      const y = padT + ch - (val / maxV) * ch;
      grid += `<line class="grid-line" x1="${padL}" y1="${y}" x2="${W - padR}" y2="${y}"/>` +
              `<text class="axis-text" x="${padL - 6}" y="${y + 4}" text-anchor="end">${num(Math.round(val))}</text>`;
    }
    const pts = rows.map((r, i) => {
      const x = padL + (rows.length === 1 ? cw / 2 : (i / (rows.length - 1)) * cw);
      const y = padT + ch - (Number(r.devices || 0) / maxV) * ch;
      return [x, y, r];
    });
    const linePts = pts.map(([x, y]) => `${x.toFixed(1)},${y.toFixed(1)}`).join(" ");
    const areaPts = `${pts[0][0].toFixed(1)},${padT + ch} ${linePts} ${pts[pts.length - 1][0].toFixed(1)},${padT + ch}`;
    const labelEvery = Math.max(1, Math.ceil(rows.length / 9));
    let labels = "", hits = "";
    const hitW = Math.max(2, cw / Math.max(1, rows.length));
    pts.forEach(([x, y, r], i) => {
      if (i % labelEvery === 0 || i === rows.length - 1) {
        labels += `<text class="axis-text" x="${x.toFixed(1)}" y="${H - 8}" text-anchor="middle">${esc(String(r.hour_utc).slice(5, 16))}</text>`;
      }
      hits += `<rect x="${(x - hitW / 2).toFixed(1)}" y="${padT}" width="${hitW.toFixed(1)}" height="${ch}" fill="transparent" data-tip="${esc(r.hour_utc + ' UTC: ' + num(r.devices) + ' distinct Device IDs')}"/>`;
    });
    el.innerHTML = `<svg viewBox="0 0 ${W} ${H}">${grid}` +
      `<polygon points="${areaPts}" fill="var(--accent-soft)"/>` +
      `<polyline fill="none" stroke="var(--accent)" stroke-width="1.8" points="${linePts}"/>` +
      `${labels}${hits}</svg>`;
    bindTips(el);
  }

  const MAP_MAX_ZOOM = 16;

  function clampMapView(v) {
    const minW = MAP_W / MAP_MAX_ZOOM, minH = MAP_H / MAP_MAX_ZOOM;
    const w = Math.max(minW, Math.min(MAP_W, v.w));
    const h = Math.max(minH, Math.min(MAP_H, v.h));
    const x = Math.max(0, Math.min(MAP_W - w, v.x));
    const y = Math.max(0, Math.min(MAP_H - h, v.y));
    return { x, y, w, h };
  }

  function applyMapView() {
    const svg = document.querySelector("#chart-map svg");
    if (!svg) return;
    const v = state.mapView = clampMapView(state.mapView);
    svg.setAttribute("viewBox", `${v.x.toFixed(2)} ${v.y.toFixed(2)} ${v.w.toFixed(2)} ${v.h.toFixed(2)}`);
    const scale = v.w / MAP_W;
    const dotScale = Math.pow(scale, 0.72);
    svg.querySelectorAll(".map-land path").forEach((p) => { p.style.strokeWidth = (0.6 * scale).toFixed(3); });
    svg.querySelectorAll(".map-dot").forEach((c) => {
      const br = Number(c.getAttribute("data-base-r") || 3);
      c.setAttribute("r", (br * dotScale).toFixed(2));
      c.style.strokeWidth = (1 * dotScale).toFixed(3);
    });
    const lbl = document.getElementById("map-zoom-lbl");
    if (lbl) lbl.textContent = (MAP_W / v.w).toFixed(1) + "\u00d7";
  }

  function zoomMapAt(factor, relX, relY) {
    const v = state.mapView;
    const targetW = Math.max(MAP_W / MAP_MAX_ZOOM, Math.min(MAP_W, v.w / factor));
    const targetH = (targetW / MAP_W) * MAP_H;
    const focusX = v.x + relX * v.w;
    const focusY = v.y + relY * v.h;
    state.mapView = clampMapView({
      x: focusX - relX * targetW,
      y: focusY - relY * targetH,
      w: targetW,
      h: targetH,
    });
    applyMapView();
  }

  function renderMap(rows) {
    const el = document.getElementById("chart-map");
    const valid = rows.filter((r) => r.avg_lat != null && r.avg_lon != null);
    const maxD = valid.length ? Math.max(...valid.map((r) => Number(r.devices || 1))) : 1;
    let dots = "";
    for (const r of valid.slice(0, 600)) {
      const lon = Number(r.avg_lon), lat = Number(r.avg_lat), d = Number(r.devices || 1);
      const x = ((lon + 180) / 360) * MAP_W;
      const y = ((LAT_MAX - lat) / (LAT_MAX - LAT_MIN)) * MAP_H;
      if (y < 0 || y > MAP_H) continue;
      const rad = 2.6 + Math.sqrt(d / maxD) * 11;
      const cc = r.country_code ? ` (${r.country_code})` : "";
      const tipTxt = `${r.location_display_name}${cc}: ${num(d)} distinct Device ID${d === 1 ? "" : "s"} (${lat.toFixed(2)}, ${lon.toFixed(2)})`;
      dots += `<circle class="map-dot" cx="${x.toFixed(1)}" cy="${y.toFixed(1)}" r="${rad.toFixed(1)}" data-base-r="${rad.toFixed(2)}" data-tip="${esc(tipTxt)}"/>`;
    }
    el.innerHTML = `<svg class="map-svg" viewBox="0 0 ${MAP_W} ${MAP_H}">` +
      `<g class="map-land">${WORLD_PATHS}</g><g>${dots}</g></svg>`;
    const svg = el.querySelector("svg");
    applyMapView();
    bindTips(el);

    svg.addEventListener("wheel", (e) => {
      e.preventDefault();
      const rect = svg.getBoundingClientRect();
      const relX = (e.clientX - rect.left) / rect.width;
      const relY = (e.clientY - rect.top) / rect.height;
      zoomMapAt(e.deltaY < 0 ? 1.35 : 1 / 1.35, relX, relY);
    }, { passive: false });

    svg.addEventListener("dblclick", (e) => {
      const rect = svg.getBoundingClientRect();
      zoomMapAt(2, (e.clientX - rect.left) / rect.width, (e.clientY - rect.top) / rect.height);
    });

    let drag = null;
    svg.addEventListener("pointerdown", (e) => {
      if (e.button !== 0) return;
      svg.setPointerCapture(e.pointerId);
      svg.classList.add("dragging");
      drag = { id: e.pointerId, startX: e.clientX, startY: e.clientY, origX: state.mapView.x, origY: state.mapView.y };
    });
    svg.addEventListener("pointermove", (e) => {
      if (!drag || e.pointerId !== drag.id) return;
      const rect = svg.getBoundingClientRect();
      const dx = ((e.clientX - drag.startX) / rect.width) * state.mapView.w;
      const dy = ((e.clientY - drag.startY) / rect.height) * state.mapView.h;
      state.mapView = clampMapView({ x: drag.origX - dx, y: drag.origY - dy, w: state.mapView.w, h: state.mapView.h });
      applyMapView();
      hideTip();
    });
    const endDrag = (e) => {
      if (!drag || e.pointerId !== drag.id) return;
      drag = null;
      svg.classList.remove("dragging");
    };
    svg.addEventListener("pointerup", endDrag);
    svg.addEventListener("pointercancel", endDrag);
  }

  function renderHBarList(elId, rows, labelFn, valKey, limit = 14, subFn = null) {
    const el = document.getElementById(elId);
    if (!rows.length) { el.innerHTML = `<div class="empty">No data in this slice.</div>`; return; }
    const top = rows.slice(0, limit);
    const maxV = Math.max(1, ...top.map((r) => Number(r[valKey] || 0)));
    el.innerHTML = `<div class="bar-list">` + top.map((r) => {
      const v = Number(r[valKey] || 0);
      const pct = (v / maxV) * 100;
      const lbl = labelFn(r);
      const right = subFn ? subFn(r) : num(v);
      return `<div class="bar-row"><div class="bar-label" title="${esc(lbl)}">${esc(lbl)}</div>` +
        `<div class="bar-track"><div class="bar-fill" style="width:${pct.toFixed(1)}%"></div></div>` +
        `<div class="bar-val">${esc(right)}</div></div>`;
    }).join("") + `</div>`;
  }

  function renderTable(elId, cols, rows, filterText) {
    const el = document.getElementById(elId);
    const q = (filterText || "").trim().toLowerCase();
    const filtered = q ? rows.filter((r) => cols.some((c) => String(r[c.key] ?? "").toLowerCase().includes(q))) : rows;
    if (!filtered.length) { el.innerHTML = `<div class="empty">No matching rows.</div>`; return; }
    const shown = filtered.slice(0, 250);
    el.innerHTML = `<table><thead><tr>` +
      cols.map((c) => `<th class="${c.num ? "num" : ""}">${esc(c.label)}</th>`).join("") +
      `</tr></thead><tbody>` +
      shown.map((r) => `<tr>` + cols.map((c) => `<td class="${c.num ? "num" : ""}">${esc(c.fmt ? c.fmt(r[c.key]) : (r[c.key] ?? ""))}</td>`).join("") + `</tr>`).join("") +
      `</tbody></table>`;
  }

  function renderSources(rows) {
    const el = document.getElementById("sources-grid");
    if (!rows.length) { el.innerHTML = `<div class="empty">No source breakdown data.</div>`; return; }
    const sections = [
      ["app", "App Split"],
      ["weather_provider", "Weather Provider"],
      ["exchange_provider", "Exchange Provider"],
      ["location_source", "Location Source"],
      ["weather_source", "Weather Source"],
      ["exchange_source", "Exchange Source"],
    ];
    el.innerHTML = sections.map(([sec, title]) => {
      const agg = new Map();
      for (const r of rows) {
        if (r.section !== sec) continue;
        const cur = agg.get(r.label) || { label: r.label, reqs: 0, devices: 0 };
        cur.reqs += Number(r.range_requests || 0);
        cur.devices += Number(r.range_devices || 0);
        agg.set(r.label, cur);
      }
      const list = [...agg.values()].sort((a, b) => b.reqs - a.reqs || b.devices - a.devices);
      const maxR = Math.max(1, ...list.map((x) => x.reqs));
      const body = list.length ? list.map((x) =>
        `<div class="bar-row" style="grid-template-columns:86px 1fr auto;gap:6px;margin-bottom:5px">` +
        `<div class="bar-label" title="${esc(x.label)}">${esc(x.label)}</div>` +
        `<div class="bar-track"><div class="bar-fill" style="width:${((x.reqs / maxR) * 100).toFixed(1)}%"></div></div>` +
        `<div class="bar-val">${num(x.reqs)}</div></div>`
      ).join("") : `<div class="card-sub">none</div>`;
      return `<div class="src-box"><h4>${esc(title)}</h4>${body}</div>`;
    }).join("");
  }

  function renderAll() {
    const slice = DATA.slices[state.app] || DATA.slices.all;
    renderKPIs(slice);
    renderStackedBars("chart-daily-watches", slice["01_uniq_devices_month"] || [], "dt", "Old", "New", "Total");
    renderDailyTraffic(slice["13_daily_traffic_range"] || []);
    renderMonthly(slice["11_monthly_history"] || []);
    renderHourly(slice["03_uniq_devices_hourly"] || []);
    renderMap(slice["08_locations_range"] || []);
    renderHBarList("chart-countries", slice["09_countries_range"] || [],
      (r) => `${r.country_name || r.country_code || "unknown"}${r.country_code ? " (" + r.country_code + ")" : ""}`, "devices", 14);

    const devRows = slice[state.devMode === "range" ? "04_devices_range" : "05_devices_total"] || [];
    renderHBarList("chart-devices", devRows, (r) => r.device_name, "devices", 10);
    renderTable("tbl-devices", [{ key: "device_name", label: "Device Model" }, { key: "devices", label: "Distinct Device IDs", num: true, fmt: num }], devRows, state.devFilter);

    const verRows = slice[state.verMode === "range" ? "06_versions_range" : "07_versions_total"] || [];
    renderHBarList("chart-versions", verRows, (r) => r.face_version, "devices", 10);
    renderTable("tbl-versions", [{ key: "face_version", label: "Version" }, { key: "devices", label: "Distinct Device IDs", num: true, fmt: num }], verRows, state.verFilter);

    renderTable("tbl-locations", [
      { key: "location_display_name", label: "Location Display Name" },
      { key: "country_code", label: "Code" },
      { key: "devices", label: "Distinct Device IDs", num: true, fmt: num },
      { key: "avg_lat", label: "Lat", num: true },
      { key: "avg_lon", label: "Lon", num: true },
    ], slice["08_locations_range"] || [], state.locFilter);

    renderHBarList("chart-fx", slice["12_currency_pairs_range"] || [],
      (r) => r.pair, "devices", 12, (r) => `${num(r.devices)} IDs · ${num(r.requests)} reqs`);

    renderSources(slice["10_apps_and_sources"] || []);
  }

  function bindSeg(id, key) {
    const seg = document.getElementById(id);
    seg.querySelectorAll("button").forEach((b) => {
      b.addEventListener("click", () => {
        seg.querySelectorAll("button").forEach((x) => x.classList.remove("active"));
        b.classList.add("active");
        state[key] = b.dataset.app || b.dataset.mode;
        renderAll();
      });
    });
  }

  bindSeg("app-tabs", "app");
  bindSeg("monthly-mode", "monthlyMode");
  bindSeg("dev-mode", "devMode");
  bindSeg("ver-mode", "verMode");

  document.getElementById("app-tabs").querySelectorAll("button").forEach((b) => {
    b.classList.toggle("active", b.dataset.app === state.app);
  });

  document.getElementById("search-devices").addEventListener("input", (e) => { state.devFilter = e.target.value; renderAll(); });
  document.getElementById("search-versions").addEventListener("input", (e) => { state.verFilter = e.target.value; renderAll(); });
  document.getElementById("search-locations").addEventListener("input", (e) => { state.locFilter = e.target.value; renderAll(); });

  document.getElementById("map-zoom-in").addEventListener("click", () => zoomMapAt(1.6, 0.5, 0.5));
  document.getElementById("map-zoom-out").addEventListener("click", () => zoomMapAt(1 / 1.6, 0.5, 0.5));
  document.getElementById("map-zoom-reset").addEventListener("click", () => {
    state.mapView = { x: 0, y: 0, w: MAP_W, h: MAP_H };
    applyMapView();
  });

  const themeBtn = document.getElementById("theme-btn");
  function syncThemeLabel() {
    const cur = document.documentElement.getAttribute("data-theme");
    const isDark = cur === "dark" || (!cur && window.matchMedia("(prefers-color-scheme: dark)").matches);
    themeBtn.textContent = isDark ? "Light" : "Dark";
  }
  themeBtn.addEventListener("click", () => {
    const cur = document.documentElement.getAttribute("data-theme");
    const isDark = cur === "dark" || (!cur && window.matchMedia("(prefers-color-scheme: dark)").matches);
    document.documentElement.setAttribute("data-theme", isDark ? "light" : "dark");
    syncThemeLabel();
  });

  syncThemeLabel();
  renderMeta();
  renderAll();
})();
</script>
</body>
</html>
"""


def main() -> int:
    if len(sys.argv) != 3:
        print(f"Usage: {sys.argv[0]} <json-dir> <out.html>", file=sys.stderr)
        return 2

    data_dir = Path(sys.argv[1])
    out_path = Path(sys.argv[2])

    payload = load_payload(data_dir)
    meta = payload["meta"]
    title = f"wf-proxy Watch Usage Analytics ({meta['from_date']} to {meta['to_date']})"

    # Escape </ so embedded JSON cannot terminate the <script> element.
    json_blob = json.dumps(payload, separators=(",", ":"), ensure_ascii=False).replace("</", "<\\/")
    world_paths = build_world_svg_paths()

    rendered = (
        HTML_TEMPLATE
        .replace("__TITLE__", html.escape(title))
        .replace("__JSON_DATA__", json_blob)
        .replace("__WORLD_PATHS__", world_paths)
    )

    out_path.parent.mkdir(parents=True, exist_ok=True)
    out_path.write_text(rendered, encoding="utf-8")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
