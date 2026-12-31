// @vitest-environment jsdom
import { describe, it, expect, vi, beforeEach } from 'vitest';

vi.mock('../charts.js', () => ({ xTickCallback: vi.fn() }));

import {
    batteryPanelIds, batteryLayout, formatBatteryLatest, powerRange,
    buildBatterySections, updateBatterySections, buildBatteryDatasets,
} from '../battery.js';

class FakeChart {
    constructor(canvas, cfg) {
        this.canvas = canvas;
        this.data = cfg.data;
        this.options = cfg.options;
    }
    isDatasetVisible(i) { return !(this.data.datasets[i]?.hidden); }
    setDatasetVisibility(i, v) { this.data.datasets[i].hidden = !v; }
    update() {}
}

const T0 = Date.parse('2026-12-31T12:00:00Z');
const row = (min, f = {}) => ({
    timestamp: new Date(T0 + min * 60_000).toISOString(),
    voltage_v: 13.7, current_a: 2, current_min_a: -8, current_max_a: 4, power_w: 27, power_min_w: -110, power_max_w: 55,
    soc_percent: 80, consumed_ah: -20, temp_c: null, starter_v: null, midpoint_v: null, ...f,
});
const device = (f = {}, rows = [row(0), row(1)]) => ({ name: 'house', room: 'house', readings: rows, latest: rows[rows.length - 1], ...f });
const text = (html) => { const d = document.createElement('div'); d.innerHTML = html; return d.textContent; };

beforeEach(() => {
    globalThis.Chart = FakeChart;
    document.body.innerHTML = '';
    history.replaceState(null, '', '/');
});

function render(battery, stepMs = 60_000) {
    const { sections, panels } = buildBatterySections(battery, 4);
    sections.forEach(s => document.body.appendChild(s));
    updateBatterySections(panels, battery, stepMs);
    return { sections, panels };
}

describe('batteryPanelIds', () => {
    it('has charge, power and voltage, and temperature only when measured', () => {
        expect(batteryPanelIds(device())).toEqual(['__battery__/house/charge', '__battery__/house/power', '__battery__/house/voltage']);
        expect(batteryPanelIds(device({}, [row(0), row(1, { temp_c: 20 })]))).toContain('__battery__/house/temperature');
    });
});

describe('batteryLayout', () => {
    it('is empty when recording is off, and a placeholder when the range is empty', () => {
        expect(batteryLayout(null)).toEqual([]);
        expect(batteryLayout({ enabled: false, devices: [] })).toEqual([]);
        expect(batteryLayout({ enabled: true, devices: [] })).toEqual(['__battery_empty__']);
    });
    it('covers every device', () => {
        const ids = batteryLayout({ enabled: true, devices: [device(), device({ name: 'van' })] });
        expect(ids).toHaveLength(6);
        expect(ids).toContain('__battery__/van/power');
    });
});

describe('formatBatteryLatest', () => {
    it('says which way the power flows', () => {
        expect(text(formatBatteryLatest(row(0), T0))).toContain('charging at 27 W');
        expect(text(formatBatteryLatest(row(0, { power_w: -45 }), T0))).toContain('using 45 W');
        expect(text(formatBatteryLatest(row(0, { power_w: 0.2 }), T0))).toContain('idle');
    });
    it('shows charge, voltage, current and what was used', () => {
        const t = text(formatBatteryLatest(row(0), T0));
        expect(t).toContain('80.0% charged');
        expect(t).toContain('13.70 V');
        expect(t).toContain('+2.0 A');
        expect(t).toContain('20.0 Ah used');
    });
    it('marks old readings and shows only measured auxiliary values', () => {
        expect(text(formatBatteryLatest(row(0), T0))).not.toMatch(/as of|starter|midpoint/);
        const t = text(formatBatteryLatest(row(0, { starter_v: 12.6 }), T0 + 10 * 60_000));
        expect(t).toContain('as of');
        expect(t).toContain('starter 12.60 V');
    });
    it('leaves out missing values', () => {
        expect(text(formatBatteryLatest(row(0, { soc_percent: null, power_w: null }), T0))).not.toMatch(/charged|idle|NaN|null/);
        expect(formatBatteryLatest(null)).toBe('');
    });
});

describe('powerRange', () => {
    const chart = (ys) => ({ data: { datasets: [{ yAxisID: 'yPower', data: ys.map((y, i) => ({ x: i, y })) }] } });
    it('always includes zero, so the sign can be read', () => {
        const up = powerRange([chart([20, 90])]);
        expect(up.min).toBe(0);
        expect(up.max).toBeGreaterThanOrEqual(90);
        const down = powerRange([chart([-90, -20])]);
        expect(down.max).toBe(0);
        expect(down.min).toBeLessThanOrEqual(-90);
    });
    it('does not blow noise up to full height', () => {
        const r = powerRange([chart([-0.1, 0.2])]);
        expect(r.max - r.min).toBeGreaterThanOrEqual(20);
    });
    it('is null without data', () => { expect(powerRange([chart([])])).toBeNull(); });
});

describe('Battery section', () => {
    it('titles the section and marks it for reordering', () => {
        const { sections, panels } = render({ enabled: true, devices: [device()] });
        expect(sections).toHaveLength(1);
        expect(sections[0].querySelector('h2').textContent).toContain('Battery · house');
        expect(sections[0].dataset.chartId).toBe('__battery__/house');
        expect(panels).toHaveLength(3);
        expect(sections[0].querySelector('.room-latest').textContent).toContain('80.0% charged');
    });
    it('explains an empty range', () => {
        const { sections, panels } = render({ enabled: true, devices: [] });
        expect(panels).toEqual([]);
        expect(sections[0].textContent).toContain('No battery readings in this range');
    });
    it('draws power extremes as a band and breaks lines across gaps', () => {
        const { panels } = render({ enabled: true, devices: [device({}, [row(0), row(9)])] });
        const power = panels.find(p => p.room.endsWith('/power')).chart.data.datasets;
        const by = (k) => power.find(d => d.key === k);
        expect(by('high').data[0].y).toBe(55);
        expect(by('low').data[0].y).toBe(-110);
        expect(by('power').data[1].y).toBeNull();
        expect(power[by('low').fill]).toBe(by('high'));
    });
    it('puts the current extremes in its tooltip', () => {
        const ds = buildBatteryDatasets('power', [row(0)], 0).find(d => d.key === 'current');
        expect(ds.tooltipFormat(ds.data[0].y, ds.data[0])).toBe('+2.0 A (−8.0 to +4.0)');
    });
    it('uses the shared °F axis for temperature', () => {
        const [ds] = buildBatteryDatasets('temperature', [row(0, { temp_c: 20 })], 0);
        expect(ds.yAxisID).toBe('y');
        expect(ds.data[0].y).toBe(68);
    });
    it('adds starter and midpoint voltage only when measured', () => {
        expect(buildBatteryDatasets('voltage', [row(0)], 0).map(d => d.key)).toEqual(['voltage']);
        expect(buildBatteryDatasets('voltage', [row(0, { starter_v: 12, midpoint_v: 6 })], 0).map(d => d.key)).toEqual(['voltage', 'starter', 'midpoint']);
    });
    it('shows a voltage legend only when there is something to tell apart', () => {
        const keys = (r) => [...render({ enabled: true, devices: [device({}, [r])] }).panels.find(p => p.room.endsWith('/voltage')).keyRow.children].map(b => b.textContent);
        expect(keys(row(0))).toEqual([]);
        expect(keys(row(0, { starter_v: 12 }))).toEqual(['Battery', 'Starter']);
    });
    it('hides current by default and restores legend state from the URL', () => {
        const power = (r) => r.panels.find(p => p.room.endsWith('/power')).chart;
        const hidden = (c) => c.data.datasets.filter(d => d.hidden).map(d => d.key);
        const battery = { enabled: true, devices: [device()] };
        const chart = power(render(battery));
        expect(hidden(chart)).toEqual(['current']);
        const click = (i) => chart.options.plugins.legend.onClick(null, { datasetIndex: i }, { chart });
        click(chart.data.datasets.findIndex(d => d.key === 'current'));
        expect(new URLSearchParams(location.search).get('batteryHidden')).toBe('');
        document.body.innerHTML = '';
        expect(hidden(power(render(battery)))).toEqual([]);
    });
});
