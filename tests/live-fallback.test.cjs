// Run with: node --test tests/live-fallback.test.cjs
const assert = require('node:assert/strict');
const {readFileSync} = require('node:fs');
const {join} = require('node:path');
const {test} = require('node:test');
const vm = require('node:vm');

function makeElement(id) {
    const classes = new Set(['hidden']);
    const listeners = new Map();
    const attrs = new Map();
    return {
        id,
        dataset: {},
        innerHTML: '',
        innerText: '',
        src: '',
        poster: '',
        readyState: 0,
        videoWidth: 0,
        error: null,
        contentDocument: null,
        classList: {
            add: (...names) => names.forEach(n => classes.add(n)),
            remove: (...names) => names.forEach(n => classes.delete(n)),
            toggle: (n, force) => (force === undefined ? (classes.has(n) ? classes.delete(n) : classes.add(n)) : (force ? classes.add(n) : classes.delete(n))),
            contains: n => classes.has(n)
        },
        addEventListener: (name, fn) => {
            if (!listeners.has(name)) listeners.set(name, []);
            listeners.get(name).push(fn);
        },
        removeEventListener: (name, fn) => {
            if (!listeners.has(name)) return;
            listeners.set(name, listeners.get(name).filter(item => item !== fn));
        },
        dispatch: name => {
            (listeners.get(name) || []).slice().forEach(fn => fn());
        },
        removeAttribute: name => {
            attrs.delete(name);
            if (name === 'src') this.src = '';
        },
        pause() {},
        load() {},
        remove() {},
        play: async () => {},
        appendChild() {},
        canPlayType: type => (type.includes('mpegurl') ? 'maybe' : '')
    };
}

function createHarness({ua = 'Mozilla/5.0', basePath = '', inIframe = false, hlsSupported = true, hevcSupported = true, mobile = false} = {}) {
    const nodes = new Map();
    const timeouts = [];
    const intervals = [];
    let timerId = 0;

    const getEl = id => {
        if (String(id).startsWith('cell-warning-')) return null;
        if (!nodes.has(id)) nodes.set(id, makeElement(id));
        return nodes.get(id);
    };

    const win = {
        innerWidth: mobile ? 390 : 1280,
        __BASE_PATH__: basePath,
        CAMKEEP_AUTH: {user: {username: 'admin', source: 'local', role: 'admin'}},
        matchMedia: query => ({matches: mobile && query.includes('max-width')}),
        addEventListener() {}
    };
    win.self = win;
    win.top = inIframe ? {} : win;

    const context = vm.createContext({
        window: win,
        navigator: {userAgent: ua, platform: mobile ? 'iPhone' : 'MacIntel', maxTouchPoints: mobile ? 5 : 0},
        document: {
            readyState: 'loading',
            addEventListener() {},
            getElementById: getEl,
            createElement: tag => {
                if (tag === 'video') {
                    return {
                        canPlayType: type => {
                            if (type.includes('mpegurl')) return hlsSupported ? 'maybe' : '';
                            if (type.includes('hvc1') || type.includes('hev1')) return hevcSupported ? 'probably' : '';
                            return '';
                        }
                    };
                }
                return makeElement(tag);
            }
        },
        localStorage: {getItem: () => null, setItem() {}},
        console: {error() {}, warn() {}, log() {}},
        setTimeout: (fn, ms) => {
            const id = ++timerId;
            timeouts.push({id, fn, ms, cleared: false});
            return id;
        },
        clearTimeout: id => {
            const t = timeouts.find(item => item.id === id);
            if (t) t.cleared = true;
        },
        setInterval: (fn, ms) => {
            const id = ++timerId;
            intervals.push({id, fn, ms, cleared: false});
            return id;
        },
        clearInterval: id => {
            const t = intervals.find(item => item.id === id);
            if (t) t.cleared = true;
        },
        escapeHtml: s => String(s ?? '').replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;').replace(/"/g, '&quot;').replace(/'/g, '&#39;')
    });

    vm.runInContext(readFileSync(join(__dirname, '../static/js/index.js'), 'utf8'), context, {filename: 'index.js'});
    vm.runInContext('refreshOnvifEventOverlay = function () {}; refreshPTZPanel = function () {};', context);

    return {
        context,
        getEl,
        timeouts,
        intervals,
        run: code => vm.runInContext(code, context),
        fireNextTimeout: () => {
            const next = timeouts.find(t => !t.cleared);
            assert.ok(next, 'expected active timeout');
            next.cleared = true;
            next.fn();
        },
        fireActiveInterval: () => {
            const next = [...intervals].reverse().find(t => !t.cleared);
            assert.ok(next, 'expected active interval');
            next.fn();
        }
    };
}

test('constrained WebView / fnOS gateway defaults to mse mode without WebRTC', () => {
    const mobile = createHarness({ua: 'Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X) AppleWebKit/605.1.15 Mobile/15E148', basePath: '/app/camkeep', inIframe: true, mobile: true});
    assert.equal(mobile.run("buildLiveStreamUrl('/app/camkeep', 'front', resolveEffectiveLiveMode('auto'))"), '/app/camkeep/stream.html?src=front&mode=mse,hls,mjpeg');

    const desktop = createHarness({ua: 'Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) Chrome/120.0.0.0 Safari/537.36', basePath: '', inIframe: false, mobile: false});
    assert.equal(desktop.run("buildLiveStreamUrl('', 'front', resolveEffectiveLiveMode('auto'))"), '/stream.html?src=front');
});

test('mobile/WebView auto-falls back once from MSE timeout to native HLS, then shows error with controls', () => {
    const h = createHarness({ua: 'fnOSApp WebView Mobile/15E148', basePath: '/app/camkeep', inIframe: true, mobile: true, hlsSupported: true});
    h.run("cellData[0] = {source: 'cam1', isLive: true, title: '门口', camId: 'cam1'}; executePlayInCell(0, 'cam1', true, '门口');");

    const iframe = h.getEl('live-iframe-0');
    const nativePlayer = h.getEl('native-player-0');
    const statusEl = h.getEl('live-status-0');

    assert.equal(iframe.src, '/app/camkeep/stream.html?src=cam1&mode=mse,hls,mjpeg');
    assert.equal(statusEl.classList.contains('is-loading'), true);

    // First timeout auto-switches to HLS (bypassing WebSocket)
    h.fireNextTimeout();
    assert.equal(nativePlayer.src, '/app/camkeep/api/stream.m3u8?src=cam1&mp4');
    assert.equal(statusEl.classList.contains('is-loading'), true);
    assert.ok(statusEl.innerHTML.includes('HLS'));

    // Second failure shows clear error card with retry + mode switch buttons
    nativePlayer.error = {code: 4};
    nativePlayer.dispatch('error');
    assert.equal(statusEl.classList.contains('is-error'), true);
    assert.ok(statusEl.innerHTML.includes('HLS 直播加载失败'));
    assert.ok(statusEl.innerHTML.includes('switchLiveMode(0, \'mjpeg\')'));
    assert.ok(statusEl.innerHTML.includes('重试'));
});

test('H.265 codec error from go2rtc iframe shows explicit incompatibility notice without looping', () => {
    const h = createHarness({mobile: false, hevcSupported: false});
    h.run("cellData[0] = {source: 'cam2', isLive: true, title: '客厅', camId: 'cam2'}; executePlayInCell(0, 'cam2', true, '客厅');");

    const iframe = h.getEl('live-iframe-0');
    const statusEl = h.getEl('live-status-0');
    iframe.contentDocument = {
        querySelector: sel => {
            if (sel !== 'video-stream') return null;
            return {
                querySelector: inner => {
                    if (inner === 'video') return {readyState: 0, videoWidth: 0, poster: '', error: null};
                    if (inner === '.mode') return {innerText: 'error'};
                    if (inner === '.status') return {innerText: 'mse: codecs not matched: video:h265'};
                    return null;
                },
                ws: {readyState: 1}
            };
        }
    };

    h.fireActiveInterval();
    assert.equal(statusEl.classList.contains('is-error'), true);
    assert.ok(statusEl.innerHTML.includes('直播编码不兼容'));
    assert.ok(statusEl.innerHTML.includes('H.265'));
    assert.ok(statusEl.innerHTML.includes('video:h265'));
});

test('manual MJPEG fallback loads image stream and clears loading overlay on load', () => {
    const h = createHarness({basePath: '/app/camkeep', mobile: true});
    h.run("cellData[0] = {source: 'cam3', isLive: true, title: '院子', camId: 'cam3'}; executePlayInCell(0, 'cam3', true, '院子'); switchLiveMode(0, 'mjpeg');");

    const mjpeg = h.getEl('live-mjpeg-0');
    const statusEl = h.getEl('live-status-0');
    assert.equal(mjpeg.src, '/app/camkeep/api/stream.mjpeg?src=cam3');
    assert.equal(statusEl.classList.contains('is-loading'), true);

    mjpeg.dispatch('load');
    assert.equal(statusEl.classList.contains('hidden'), true);
    assert.equal(statusEl.innerHTML, '');
});
