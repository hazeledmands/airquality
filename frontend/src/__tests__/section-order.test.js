// @vitest-environment jsdom
import { readFileSync } from 'node:fs';
import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';

vi.mock('../charts.js', () => ({ xTickCallback: vi.fn() }));

// Minimal Chart stand-in, enough for rooms.js to build and update the page.
class FakeChart {
    static register() {}
    constructor(canvas, cfg) {
        this.canvas = canvas;
        this.data = cfg.data;
        this.options = cfg.options;
        this.scales = {};
    }
    isDatasetVisible() { return true; }
    setDatasetVisibility() {}
    update() {}
    resize() {}
    destroy() {}
}

const timestamp = '2026-11-20T12:00:00Z';
const payload = {
    sensors: ['Bedroom', 'Office'].map(location => ({
        source: 'sensibo', sensor_id: location, location,
        readings: [{ timestamp, temp_c: 20, humidity: 40, dewpoint_c: 6, pm25: 0 }],
    })),
    weather: [{ timestamp, temp_c: 10, humidity: 80, wind_speed_kmh: 5, uv_index: 1, cloud_cover: 50, sunrise: '', sunset: '' }],
    outdoor_air: [{ timestamp, pm2_5: 4, us_aqi: 20 }],
    forecast: [],
    tempest: { enabled: true, station: { name: 'Roof' }, observations: [{ device_id: 1, timestamp, air_temp_c: 10 }], events: [] },
};

async function renderedOrder(search = '') {
    history.replaceState(null, '', '/' + search);
    await import('../rooms.js');
    await vi.waitFor(() => expect(document.querySelectorAll('.room-section').length).toBe(4));
    return [...document.querySelectorAll('.room-section')].map(el => el.dataset.chartId);
}

describe('dashboard section order', () => {
    beforeEach(() => {
        vi.resetModules();
        const html = readFileSync('rooms.html', 'utf8');
        document.body.innerHTML = new DOMParser().parseFromString(html, 'text/html').body.innerHTML;
        vi.stubGlobal('Chart', FakeChart);
        vi.stubGlobal('ResizeObserver', class { observe() {} });
        vi.stubGlobal('setInterval', () => 0);
        vi.stubGlobal('fetch', async (url) => ({
            ok: true, status: 200,
            json: async () => (String(url).startsWith('/api/data') ? payload : {}),
        }));
    });
    afterEach(() => vi.unstubAllGlobals());

    it('puts Open-Meteo last, after the Tempest and every room', async () => {
        expect(await renderedOrder()).toEqual(['__tempest__', 'Bedroom', 'Office', '__weather__']);
    });

    it('still honours an order saved in the URL', async () => {
        expect(await renderedOrder('?roomOrder=__weather__,Office,Bedroom,__tempest__'))
            .toEqual(['__weather__', 'Office', 'Bedroom', '__tempest__']);
    });
});
