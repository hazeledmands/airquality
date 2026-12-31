// The Battery section: a latest-values strip over charge, power and voltage
// panels (plus temperature when the monitor measures it) for each Victron
// battery monitor, on the dashboard's shared time axis.
import { cToF, insertGaps } from './data.js';
import { CHART_ANIMATION_MS, MUTED_TEXT, Y_AXIS_PADDING } from './config.js';
import { xTickCallback } from './charts.js';
import { METRIC_COLORS } from './room-charts.js';
import { computeYRange, syncYAxes } from './axis-sync.js';
import { createDragHandle, createChartBox, sizeChartBox } from './chart-card.js';
import { isCompact, sizeOptions, sizingFor, niceRange, roundTick } from './layout.js';
import { renderKeyRow } from './key-row.js';
import { getParam } from './url-state.js';
import { parseHidden } from './tempest.js';
import { axis, addStripToggle, legendClickFor, tooltipLabel } from './tempest-card.js';

const PREFIX = '__battery__/';
const HIDDEN_PARAM = 'batteryHidden';
// Current follows power almost exactly, so it starts hidden.
const DEFAULT_HIDDEN = ['current'];

const COLORS = {
    charge: '#4ade80',
    power: '#fbbf24',
    current: '#38bdf8',
    voltage: '#cbd5e1',
    starter: '#a78bfa',
    midpoint: '#f472b6',
};

const LABELS = {
    charge: 'Charge · %',
    power: 'Power · watts, charging above zero, using below (band: extremes)',
    voltage: 'Voltage · V',
    temperature: 'Battery temperature · °F',
};

const measured = (rows, field) => rows.some(r => r[field] != null);

export function batteryPanelIds(device) {
    const panels = ['charge', 'power', 'voltage'];
    if (measured(device.readings, 'temp_c')) panels.push('temperature');
    return panels.map(p => `${PREFIX}${device.name}/${p}`);
}

const panelOf = (id) => id.slice(id.lastIndexOf('/') + 1);

// Ids the section renders, used to tell when the page must be rebuilt.
export function batteryLayout(battery) {
    if (!battery?.enabled) return [];
    if (!battery.devices.length) return ['__battery_empty__'];
    return battery.devices.flatMap(batteryPanelIds);
}

// "+2.0", "−8.0": charging or using.
function signed(v) {
    const text = Math.abs(v).toFixed(1);
    if (text === '0.0') return text;
    return (v < 0 ? '−' : '+') + text;
}

const usedAh = (ah) => `${Math.abs(ah).toFixed(1)} Ah used`;

// Datasets for one panel. key names a dataset in ?batteryHidden.
export function buildBatteryDatasets(panel, rows, stepMs = 0) {
    // Raw rows are one minute apart, so gaps show at any zoom.
    const line = (fn) => insertGaps(rows.map(r => ({ x: r.timestamp, y: null, ...fn(r) })), stepMs || 60_000);
    const field = (name) => line(r => ({ y: r[name] }));
    const volts = (key, label, name) => ({
        key, label, data: field(name), yAxisID: 'yVolt', borderColor: COLORS[key], fill: false, noPeaks: true, tooltipDigits: 2, unit: 'V',
    });
    switch (panel) {
    case 'charge':
        return [{
            key: 'charge', label: 'Charge', data: line(r => ({ y: r.soc_percent, used: r.consumed_ah })), yAxisID: 'yCharge',
            borderColor: COLORS.charge, borderWidth: 2, fill: false, noPeaks: true,
            tooltipFormat: (v, raw) => `${v.toFixed(1)}%${raw.used != null ? ` (${usedAh(raw.used)})` : ''}`,
        }];
    case 'power':
        return [
            { key: 'power', label: 'Power', data: field('power_w'), yAxisID: 'yPower', borderColor: COLORS.power, borderWidth: 2, fill: false, noPeaks: true, tooltipDigits: 0, unit: 'W' },
            { key: 'high', label: 'Highest', data: field('power_max_w'), yAxisID: 'yPower', borderColor: COLORS.power + '60', borderWidth: 1, fill: false, noPeaks: true, tooltipDigits: 0, unit: 'W' },
            { key: 'low', label: 'Lowest', data: field('power_min_w'), yAxisID: 'yPower', borderColor: COLORS.power + '60', borderWidth: 1, fill: 1, backgroundColor: COLORS.power + '22', noPeaks: true, tooltipDigits: 0, unit: 'W' },
            {
                key: 'current', label: 'Current', data: line(r => ({ y: r.current_a, lo: r.current_min_a, hi: r.current_max_a, volts: r.voltage_v })),
                yAxisID: 'yAmps', borderColor: COLORS.current, borderWidth: 1, fill: false, noPeaks: true,
                tooltipFormat: (v, raw) => `${signed(v)} A${raw.lo != null && raw.hi != null ? ` (${signed(raw.lo)} to ${signed(raw.hi)})` : ''}`,
            },
        ];
    case 'voltage': {
        const out = [volts('voltage', 'Battery', 'voltage_v')];
        if (measured(rows, 'starter_v')) out.push(volts('starter', 'Starter', 'starter_v'));
        if (measured(rows, 'midpoint_v')) out.push(volts('midpoint', 'Midpoint', 'midpoint_v'));
        return out;
    }
    case 'temperature':
        return [{
            key: 'temperature', label: 'Temperature', data: line(r => ({ y: r.temp_c == null ? null : cToF(r.temp_c) })), yAxisID: 'y',
            borderColor: METRIC_COLORS.temp, borderWidth: 2, fill: false, peakUnit: '°F', unit: '°F',
        }];
    }
    return [];
}

function panelOpts(panel, ar) {
    // An empty right axis keeps the plot area aligned with the other charts.
    const spacer = axis('right', '', { ticks: { display: false } });
    const scales = {
        x: {
            type: 'time',
            time: { tooltipFormat: 'ff' },
            ticks: { color: MUTED_TEXT, autoSkip: true, maxTicksLimit: 8, maxRotation: 0, callback: xTickCallback, major: { enabled: true } },
            grid: { color: '#ffffff06' },
        },
        yRight: spacer,
    };
    switch (panel) {
    case 'charge':
        scales.yCharge = axis('left', '%', { min: 0, max: 100 });
        break;
    case 'power':
        scales.yPower = axis('left', 'W', { grid: { color: (ctx) => (ctx.tick?.value === 0 ? '#ffffff40' : '#ffffff06') } });
        scales.yAmps = { type: 'linear', display: false };
        break;
    case 'voltage':
        scales.yVolt = axis('left', 'V', { ticks: { color: '#888', maxTicksLimit: 4, callback: (v) => Number(v).toFixed(1) } });
        break;
    case 'temperature':
        scales.y = axis('left', '°F', { ticks: { color: '#888', maxTicksLimit: 4, callback: roundTick } });
        break;
    }
    // One line needs no legend: the panel label names it.
    const single = panel === 'charge' || panel === 'temperature';
    const opts = {
        responsive: true,
        animation: { duration: CHART_ANIMATION_MS },
        interaction: { mode: 'index', intersect: false },
        scales,
        plugins: {
            legend: {
                display: !single,
                keyRow: single ? false : undefined,
                position: 'bottom',
                onClick: legendClickFor(HIDDEN_PARAM, DEFAULT_HIDDEN),
                labels: {
                    color: MUTED_TEXT, boxWidth: 16, boxHeight: 1, padding: 10, font: { size: 10 },
                    // Voltage has one line unless the auxiliary input measures another.
                    filter: (_item, data) => data.datasets.length > 1,
                },
            },
            tooltip: {
                backgroundColor: '#1e1e30', titleColor: '#ccc', bodyColor: '#aaa', borderColor: '#333', borderWidth: 1,
                callbacks: { label: tooltipLabel },
            },
            humidityHighlight: { enabled: false },
        },
        elements: { point: { radius: 0, hoverRadius: 4 }, line: { borderWidth: 1.5, tension: 0 } },
    };
    return sizeOptions(opts, 'secondary', isCompact(), ar);
}

// The power axis for all charts: always includes zero, so charging and using
// can be told apart, and spans at least 20 W, so noise stays small.
export function powerRange(charts) {
    const r = computeYRange(charts, 'yPower');
    if (!r) return null;
    const min = Math.min(0, r.min);
    const max = Math.max(0, r.max);
    const pad = (max - min) * Y_AXIS_PADDING;
    const step = [[2000, 500], [400, 100], [100, 50]].find(([span]) => max - min > span)?.[1] ?? 10;
    const range = niceRange({ min: min && min - pad, max: max && max + pad }, step);
    if (range.max - range.min < 20) range.max = range.min + 20;
    return range;
}

// Shares the power and voltage axes across battery charts.
export function syncBatteryAxes(charts) {
    const power = powerRange(charts);
    syncYAxes(charts, 'yPower', power);
    for (const chart of charts) {
        // Amps on the watt axis's scale at this battery's voltage, so both
        // lines have the same zero.
        const v = chart.data.datasets.find(d => d.key === 'current')?.data.find(p => p.volts > 0)?.volts;
        if (power && v) syncYAxes([chart], 'yAmps', { min: power.min / v, max: power.max / v });
    }
    syncYAxes(charts, 'yVolt', niceRange(computeYRange(charts, 'yVolt', Y_AXIS_PADDING), 0.5, 0));
}

const v = (text) => `<span class="value">${text}</span>`;
const STALE_MS = 5 * 60_000;

// HTML for the strip: charge, power flow and voltage, then "secondary" values
// phones hide until expanded.
export function formatBatteryLatest(latest, nowMs = Date.now()) {
    if (!latest) return '';
    const parts = [];
    const add = (html, cls = '') => parts.push(`<span${cls && ` class="${cls}"`}>${html}</span>`);
    const t = new Date(latest.timestamp).getTime();
    if (nowMs - t > STALE_MS) {
        // With the date when it isn't today's.
        const sameDay = new Date(t).toDateString() === new Date(nowMs).toDateString();
        const day = sameDay ? {} : { month: 'numeric', day: 'numeric' };
        add(`as of ${new Date(t).toLocaleString([], { ...day, hour: 'numeric', minute: '2-digit' })}`, 'devices');
    }
    if (latest.soc_percent != null) add(`${v(latest.soc_percent.toFixed(1) + '%')} charged`);
    if (latest.power_w != null) {
        const w = Math.round(Math.abs(latest.power_w));
        if (w === 0) add('idle'); else add(`${latest.power_w > 0 ? 'charging at' : 'using'} ${v(`${w} W`)}`);
    }
    if (latest.voltage_v != null) add(v(latest.voltage_v.toFixed(2) + ' V'));
    if (latest.current_a != null) add(v(signed(latest.current_a) + ' A'), 'secondary');
    if (latest.consumed_ah != null) add(v(usedAh(latest.consumed_ah).replace(' used', '')) + ' used', 'secondary');
    if (latest.temp_c != null) add(v(cToF(latest.temp_c).toFixed(1) + '°F'), 'secondary');
    if (latest.starter_v != null) add(`starter ${v(latest.starter_v.toFixed(2) + ' V')}`, 'secondary');
    if (latest.midpoint_v != null) add(`midpoint ${v(latest.midpoint_v.toFixed(2) + ' V')}`, 'secondary');
    return parts.join('');
}

function sectionFor(id, room) {
    const section = document.createElement('div');
    section.className = 'room-section battery-section';
    section.dataset.chartId = id;
    const h = document.createElement('h2');
    h.style.color = COLORS.charge;
    h.appendChild(createDragHandle());
    const named = room && room.toLowerCase() !== 'battery';
    h.appendChild(document.createTextNode(named ? `Battery · ${room}` : 'Battery'));
    section.appendChild(h);
    return section;
}

function panelLabel(text) {
    const label = document.createElement('div');
    label.className = 'panel-label';
    label.textContent = text;
    return label;
}

// Builds a section per battery monitor. Returns { sections, panels }, where
// panels are { room, device, chart, kind, box, keyRow }.
export function buildBatterySections(battery, ar) {
    if (!battery?.enabled) return { sections: [], panels: [] };
    if (!battery.devices.length) {
        const section = sectionFor('__battery__');
        section.appendChild(panelLabel('No battery readings in this range. New ones appear within two minutes of the Victron logger recording them.'));
        return { sections: [section], panels: [] };
    }
    const sections = [];
    const panels = [];
    for (const device of battery.devices) {
        const section = sectionFor(PREFIX + device.name, device.room);
        const strip = document.createElement('div');
        strip.className = 'room-latest battery-strip';
        strip.dataset.device = device.name;
        section.appendChild(strip);
        for (const id of batteryPanelIds(device)) {
            const panel = panelOf(id);
            const card = document.createElement('div');
            card.className = 'chart-card tempest-panel';
            card.appendChild(panelLabel(LABELS[panel]));
            const { box, canvas, keyRow } = createChartBox('secondary');
            sizeChartBox(box, sizingFor('secondary', isCompact(), ar).height);
            card.appendChild(box);
            card.appendChild(keyRow);
            section.appendChild(card);
            const chart = new Chart(canvas, { type: 'line', data: { datasets: [] }, options: panelOpts(panel, ar) });
            panels.push({ room: id, device: device.name, chart, kind: 'secondary', box, keyRow });
        }
        sections.push(section);
    }
    return { sections, panels };
}

// Sets every panel's datasets and the strips (no chart.update; the caller
// syncs axes first).
export function updateBatterySections(panels, battery, stepMs) {
    const hidden = parseHidden(getParam(HIDDEN_PARAM), DEFAULT_HIDDEN);
    for (const p of panels) {
        const device = battery.devices.find(d => d.name === p.device);
        const datasets = buildBatteryDatasets(panelOf(p.room), device?.readings || [], stepMs);
        for (const d of datasets) d.hidden = hidden.has(d.key);
        p.chart.data.datasets = datasets;
        if (p.keyRow) renderKeyRow(p.keyRow, p.chart);
    }
    for (const strip of document.querySelectorAll('.battery-strip')) {
        strip.innerHTML = formatBatteryLatest(battery?.devices.find(d => d.name === strip.dataset.device)?.latest);
        addStripToggle(strip);
    }
}
