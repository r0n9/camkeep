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
    const el = {
        id,
        dataset: {},
        innerHTML: '',
        innerText: '',
        src: '',
        srcAssignments: [],
        poster: '',
        readyState: 0,
        videoWidth: 0,
        error: null,
        contentDocument: null,
        setAttribute: (name, value) => attrs.set(name, value),
        getAttribute: name => attrs.get(name),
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
            if (name === 'src') {
                el._src = '';
                el.srcAssignments.push('removeAttribute');
            }
        },
        pause() {},
        load() {},
        remove() {},
        play: async () => {},
        appendChild() {},
        canPlayType: type => (type.includes('mpegurl') ? 'maybe' : '')
    };
    let currentSrc = '';
    Object.defineProperty(el, '_src', {get: () => currentSrc, set: v => { currentSrc = v; }});
    Object.defineProperty(el, 'src', {
        get: () => currentSrc,
        set: v => {
            currentSrc = v;
            el.srcAssignments.push(v);
        }
    });
    return el;
}

function createHarness({ua = 'Mozilla/5.0', basePath = '', inIframe = false, hlsSupported = true, hevcSupported = true, mobile = false, storage = new Map()} = {}) {
    const nodes = new Map();
    const timeouts = [];
    const intervals = [];
    const docListeners = new Map();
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

    const doc = {
        readyState: 'loading',
        hidden: false,
        addEventListener(name, fn) {
            if (!docListeners.has(name)) docListeners.set(name, []);
            docListeners.get(name).push(fn);
        },
        dispatch(name) {
            (docListeners.get(name) || []).slice().forEach(fn => fn());
        },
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
    };

    const context = vm.createContext({
        window: win,
        navigator: {userAgent: ua, platform: mobile ? 'iPhone' : 'MacIntel', maxTouchPoints: mobile ? 5 : 0},
        document: doc,
        localStorage: {
            getItem: key => storage.get(key) || null,
            setItem: (key, value) => storage.set(key, value)
        },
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
        doc,
        storage,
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
    assert.ok(statusEl.innerHTML.includes("switchLiveMode(0, 'mjpeg', {ignoreOffline: true})"));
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

    // Stopping MJPEG must clear src before removeAttribute for WebKit/Safari compatibility
    mjpeg.srcAssignments.length = 0;
    h.run('stopCellPlayback(0);');
    assert.deepEqual(mjpeg.srcAssignments, ['', 'removeAttribute']);
});

test('audio codec error classifies separately and offers video-only / TS / FLAC options', () => {
    const h = createHarness({basePath: '/app/camkeep', mobile: true});
    h.run("cellData[0] = {source: 'cam-audio', isLive: true, title: '大华', camId: 'cam-audio'}; executePlayInCell(0, 'cam-audio', true, '大华');");

    const iframe = h.getEl('live-iframe-0');
    const statusEl = h.getEl('live-status-0');
    iframe.contentDocument = {
        querySelector: sel => sel !== 'video-stream' ? null : ({
            querySelector: inner => {
                if (inner === 'video') return {readyState: 0, videoWidth: 0, poster: '', error: null};
                if (inner === '.mode') return {innerText: 'error'};
                if (inner === '.status') return {innerText: 'mse: codecs not matched: audio:pcma'};
                return null;
            },
            ws: {readyState: 1}
        })
    };

    h.fireActiveInterval();
    assert.equal(statusEl.classList.contains('is-error'), true);
    assert.ok(statusEl.innerHTML.includes('音频编码不兼容'));
    assert.ok(statusEl.innerHTML.includes('纯视频'));
    assert.ok(statusEl.innerHTML.includes('音频转 FLAC'));
    assert.equal(h.run("buildLiveStreamUrl('/app/camkeep', 'cam-audio', 'mse', {videoOnly: true})"), '/app/camkeep/stream.html?src=cam-audio&mode=mse,hls,mjpeg&media=video');
    assert.equal(h.run("buildLiveStreamUrl('/app/camkeep', 'cam-audio', 'hls_ts')"), '/app/camkeep/api/stream.m3u8?src=cam-audio');
    assert.equal(h.run("buildLiveStreamUrl('/app/camkeep', 'cam-audio', 'hls', {hlsFlac: true})"), '/app/camkeep/api/stream.m3u8?src=cam-audio&mp4=flac');
});

test('runtime HLS stall after connection triggers visible disconnect overlay', () => {
    const h = createHarness({basePath: '/app/camkeep', mobile: true, hlsSupported: true});
    h.run("cellData[0] = {source: 'cam-rt', isLive: true, title: '门口', camId: 'cam-rt', liveMode: 'hls'}; executePlayInCell(0, 'cam-rt', true, '门口', false, null, {liveMode: 'hls'});");

    const nativePlayer = h.getEl('native-player-0');
    const statusEl = h.getEl('live-status-0');
    nativePlayer.dispatch('playing');
    assert.equal(statusEl.classList.contains('hidden'), true);

    nativePlayer.dispatch('stalled');
    h.fireNextTimeout();
    assert.equal(statusEl.classList.contains('is-error'), true);
    assert.ok(statusEl.innerHTML.includes('直播已中断'));
});

test('visibilitychange suspends live playback after delay and resumes on foreground', () => {
    const h = createHarness({basePath: '/app/camkeep', mobile: true});
    h.run("initLiveLifecycleListeners(); cellData[0] = {source: 'cam-vis', isLive: true, title: '车库', camId: 'cam-vis'}; executePlayInCell(0, 'cam-vis', true, '车库');");

    const statusEl = h.getEl('live-status-0');
    h.doc.hidden = true;
    h.doc.dispatch('visibilitychange');
    // Fire the hidden suspend timer
    const suspendTimer = [...h.timeouts].reverse().find(t => !t.cleared && t.ms === 8000);
    assert.ok(suspendTimer, 'expected visibility suspend timer');
    suspendTimer.cleared = true;
    suspendTimer.fn();
    assert.ok(statusEl.innerHTML.includes('直播已暂停'));

    h.doc.hidden = false;
    h.doc.dispatch('visibilitychange');
    assert.ok(statusEl.innerHTML.includes('正在连接直播'));
});

test('manual mode switch persists preference across sessions, auto fallback does not', () => {
    const storage = new Map();
    const first = createHarness({basePath: '/app/camkeep', mobile: true, storage});
    first.run("cellData[0] = {source: 'cam-p', isLive: true, title: '前门', camId: 'cam-p'}; executePlayInCell(0, 'cam-p', true, '前门'); switchLiveMode(0, 'hls_ts', {videoOnly: true});");

    const second = createHarness({basePath: '/app/camkeep', mobile: true, storage});
    second.run("cellData[0] = {source: 'cam-p2', isLive: true, title: '后门', camId: 'cam-p2'}; executePlayInCell(0, 'cam-p2', true, '后门');");
    assert.equal(second.getEl('native-player-0').src, '/app/camkeep/api/stream.m3u8?src=cam-p2');
    assert.ok(second.getEl('live-mode-btn-0').innerText.includes('TS'));
});

test('offline status short-circuits live playback immediately unless ignoreOffline is set', () => {
    const h = createHarness({basePath: '/app/camkeep', mobile: false});
    h.run("latestCameraStatusEntries = [{id: 'cam-off', cam: {stream_state: 'offline'}}]; cellData[0] = {source: 'cam-off', isLive: true, title: '离线设备', camId: 'cam-off'}; executePlayInCell(0, 'cam-off', true, '离线设备');");

    const statusEl = h.getEl('live-status-0');
    const iframe = h.getEl('live-iframe-0');
    assert.equal(statusEl.classList.contains('is-error'), true);
    assert.ok(statusEl.innerHTML.includes('摄像头当前离线'));
    assert.ok(statusEl.innerHTML.includes('仍尝试连接'));
    assert.equal(iframe.src, 'about:blank');

    h.run("switchLiveMode(0, 'mse', {ignoreOffline: true, persist: false});");
    assert.equal(iframe.src, '/stream.html?src=cam-off&mode=mse,hls,mjpeg'.replace('/stream.html', '/app/camkeep/stream.html'));
});

test('iOS WKWebView NotAllowedError switches to tap-to-play overlay and cancels timeout', async () => {
    const h = createHarness({
        ua: 'Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X) AppleWebKit/605.1.15 Mobile/15E148 fnOSApp',
        basePath: '/app/camkeep',
        inIframe: true,
        mobile: true,
        hlsSupported: true
    });
    const nativePlayer = h.getEl('native-player-0');
    let playAttempts = 0;
    nativePlayer.play = () => {
        playAttempts++;
        if (playAttempts === 1) {
            return Promise.reject(Object.assign(new Error('Autoplay blocked'), {name: 'NotAllowedError'}));
        }
        nativePlayer.readyState = 2;
        return Promise.resolve();
    };

    h.run("cellData[0] = {source: 'cam-ios', isLive: true, title: '门口', camId: 'cam-ios', liveMode: 'hls'}; executePlayInCell(0, 'cam-ios', true, '门口', false, null, {liveMode: 'hls'});");
    await new Promise(resolve => setTimeout(resolve, 0));

    const statusEl = h.getEl('live-status-0');
    assert.equal(statusEl.classList.contains('is-tap-to-play'), true);
    assert.ok(statusEl.innerHTML.includes('点击播放'));
    assert.ok(statusEl.innerHTML.includes('MJPEG'));
    assert.equal(h.timeouts.filter(t => !t.cleared).length, 0, 'timeout timer must be cleared when awaiting user gesture');

    h.run('resumeLiveFromUserGesture(0);');
    await new Promise(resolve => setTimeout(resolve, 0));
    assert.equal(playAttempts, 2);
    assert.equal(statusEl.classList.contains('hidden'), true);
});

test('stream.html iframe with readyState >= 1 and paused=true shows tap-to-play instead of looping', () => {
    const h = createHarness({
        ua: 'Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X) AppleWebKit/605.1.15 Mobile/15E148 fnOSApp',
        basePath: '/app/camkeep',
        inIframe: true,
        mobile: true
    });
    h.run("cellData[0] = {source: 'cam-ios-if', isLive: true, title: '大厅', camId: 'cam-ios-if'}; executePlayInCell(0, 'cam-ios-if', true, '大厅');");

    const iframe = h.getEl('live-iframe-0');
    const statusEl = h.getEl('live-status-0');
    iframe.contentDocument = {
        querySelector: sel => sel !== 'video-stream' ? null : ({
            querySelector: inner => {
                if (inner === 'video') return {readyState: 1, videoWidth: 0, paused: true, poster: '', error: null};
                if (inner === '.mode') return {innerText: 'HLS'};
                if (inner === '.status') return {innerText: ''};
                return null;
            },
            ws: {readyState: 1}
        })
    };

    h.fireActiveInterval();
    assert.equal(statusEl.classList.contains('is-tap-to-play'), true);
    assert.ok(statusEl.innerHTML.includes('点击播放'));
    assert.ok(statusEl.innerHTML.includes('MJPEG'));
});

test('stream.html iframe with autoplayBlocked=1 switches immediately even when readyState=0 and mode=loading', () => {
    const h = createHarness({
        ua: 'Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X) AppleWebKit/605.1.15 Mobile/15E148',
        basePath: '/app/camkeep',
        inIframe: true,
        mobile: true
    });
    h.run("cellData[0] = {source: 'cam-ios-blocked', isLive: true, title: '大门', camId: 'cam-ios-blocked'}; executePlayInCell(0, 'cam-ios-blocked', true, '大门');");

    const iframe = h.getEl('live-iframe-0');
    const statusEl = h.getEl('live-status-0');
    const innerVideo = {readyState: 0, videoWidth: 0, paused: true, poster: '', error: null, dataset: {autoplayBlocked: '1'}};
    iframe.contentDocument = {
        querySelector: sel => sel !== 'video-stream' ? null : ({
            querySelector: inner => {
                if (inner === 'video') return innerVideo;
                if (inner === '.mode') return {innerText: 'loading'};
                if (inner === '.status') return {innerText: ''};
                return null;
            },
            ws: {readyState: 1}
        })
    };

    h.fireActiveInterval();
    assert.equal(statusEl.classList.contains('is-tap-to-play'), true);
    assert.ok(statusEl.innerHTML.includes('点击播放'));

    // If user taps the native play button directly, polling clears the overlay once playing.
    innerVideo.paused = false;
    innerVideo.readyState = 2;
    h.fireActiveInterval();
    assert.equal(statusEl.classList.contains('hidden'), true);
});

test('RTC tap-to-play includes mode switches and transitions to failure if play() fails or times out', async () => {
    const h = createHarness({
        ua: 'Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X) AppleWebKit/605.1.15 Mobile/15E148',
        basePath: '/app/camkeep',
        inIframe: true,
        mobile: true
    });
    h.run("cellData[0] = {source: 'cam-rtc', isLive: true, title: '门口', camId: 'cam-rtc', liveMode: 'webrtc'}; executePlayInCell(0, 'cam-rtc', true, '门口', false, null, {liveMode: 'webrtc'});");

    const iframe = h.getEl('live-iframe-0');
    const statusEl = h.getEl('live-status-0');
    const innerVideo = {
        readyState: 0,
        videoWidth: 0,
        paused: true,
        poster: '',
        error: null,
        dataset: {autoplayBlocked: '1'},
        setAttribute() {},
        play: () => Promise.reject(new Error('No video track'))
    };
    iframe.contentDocument = {
        querySelector: sel => sel !== 'video-stream' ? null : ({
            querySelector: inner => {
                if (inner === 'video') return innerVideo;
                if (inner === '.mode') return {innerText: 'loading'};
                if (inner === '.status') return {innerText: ''};
                return null;
            },
            ws: {readyState: 1}
        })
    };

    h.fireActiveInterval();
    assert.equal(statusEl.classList.contains('is-tap-to-play'), true);
    assert.ok(statusEl.innerHTML.includes("switchLiveMode(0, 'mse'"));
    assert.ok(statusEl.innerHTML.includes("switchLiveMode(0, 'hls'"));

    h.run('resumeLiveFromUserGesture(0);');
    await new Promise(resolve => setTimeout(resolve, 0));
    assert.equal(statusEl.classList.contains('is-error'), true);
    assert.ok(statusEl.innerHTML.includes('WebRTC 连接失败'));
    assert.ok(statusEl.innerHTML.includes('No video track'));
});
