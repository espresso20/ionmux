(() => {
  'use strict';

  const esc = (s) => String(s == null ? '' : s)
    .replace(/&/g, '&amp;')
    .replace(/</g, '&lt;')
    .replace(/>/g, '&gt;')
    .replace(/"/g, '&quot;');

  async function api(path, opts = {}) {
    const headers = Object.assign({ 'X-Ionmux-Request': '1' }, opts.headers || {});
    if (opts.body && !headers['Content-Type']) headers['Content-Type'] = 'application/json';
    const res = await fetch(path, Object.assign({}, opts, { headers }));
    if (!res.ok) {
      const txt = await res.text();
      throw new Error((txt || res.statusText).trim());
    }
    return res.json();
  }

  function setSelectOrAdd(sel, val, suffix = '') {
    if (!sel) return;
    const str = String(val);
    if (!Array.from(sel.options).some((o) => o.value === str)) {
      const opt = document.createElement('option');
      opt.value = str;
      opt.textContent = str + suffix;
      sel.appendChild(opt);
    }
    sel.value = str;
  }

  const swGuard = document.getElementById('sw-guard-chk');
  const swCap = document.getElementById('sw-cap-sel');
  const swRam = document.getElementById('sw-ram-sel');
  const topoCanvas = document.getElementById('sw-canvas');
  const arcCanvas = document.getElementById('sw-arc-canvas');
  const waveCanvas = document.getElementById('sw-wave-canvas');
  const ttftCanvas = document.getElementById('sw-ttft-canvas');

  let swErrTimer = null;
  let swInFlight = false;
  let lastFrameAt = 0;
  let lastJobsHTML = '';
  let lastEventsHTML = '';

  const showSwarmError = (msg) => {
    const el = document.getElementById('sw-err-banner');
    if (!el) return;
    el.textContent = msg;
    el.classList.add('visible');
    clearTimeout(swErrTimer);
    swErrTimer = setTimeout(() => { el.classList.remove('visible'); }, 4000);
  };

  const swState = {
    runN: 0, qN: 0, window: 1, maxWindow: 1, ramPct: 0, ramCeil: 85,
    brake: 'nominal', reorders: 0, pools: [], jobs: [], records: [],
    waveRun: new Array(48).fill(0), waveQueue: new Array(48).fill(0),
    particles: [], ripples: [], lastEventRaw: '', animT: 0, cacheFlash: 0,
  };

  function sizeHiDPI(canvas) {
    const dpr = window.devicePixelRatio || 1;
    const rect = canvas.getBoundingClientRect();
    if (rect.width <= 0 || rect.height <= 0) return null;
    const tw = Math.round(rect.width * dpr);
    const th = Math.round(rect.height * dpr);
    if (canvas.width !== tw || canvas.height !== th) {
      canvas.width = tw;
      canvas.height = th;
    }
    const ctx = canvas.getContext('2d');
    ctx.setTransform(dpr, 0, 0, dpr, 0, 0);
    return { ctx, w: rect.width, h: rect.height };
  }

  function quadPt(p0, p1, p2, t) {
    const inv = 1 - t;
    return {
      x: inv * inv * p0.x + 2 * inv * t * p1.x + t * t * p2.x,
      y: inv * inv * p0.y + 2 * inv * t * p1.y + t * t * p2.y,
    };
  }

  function drawConduitsAndParticles(ctx, cx, cy, srcPos, poolPos, active) {
    srcPos.forEach((sp) => {
      const hot = sp.count > 0;
      ctx.beginPath();
      ctx.moveTo(sp.x + 56, sp.y);
      ctx.quadraticCurveTo((sp.x + cx) * 0.5, sp.y, cx - 44, cy);
      ctx.strokeStyle = hot ? sp.color : 'rgba(148,163,184,0.16)';
      ctx.lineWidth = hot ? 2.4 : 1.1;
      ctx.stroke();
      if (hot && Math.random() < 0.35) {
        swState.particles.push({
          p0: { x: sp.x + 56, y: sp.y }, p1: { x: (sp.x + cx) * 0.5, y: sp.y }, p2: { x: cx - 44, y: cy },
          t: 0, speed: 0.022 + Math.random() * 0.015, color: sp.color, r: 3.2,
        });
      }
    });

    poolPos.forEach((pp) => {
      const hot = pp.busy > 0;
      ctx.beginPath();
      ctx.moveTo(cx + 44, cy);
      ctx.quadraticCurveTo((cx + pp.x) * 0.5, pp.y, pp.x - 74, pp.y);
      ctx.strokeStyle = hot ? '#34d399' : (pp.available ? 'rgba(52,211,153,0.22)' : 'rgba(148,163,184,0.1)');
      ctx.lineWidth = hot ? 2.8 : 1.1;
      ctx.stroke();
      if (hot && Math.random() < 0.45) {
        swState.particles.push({
          p0: { x: cx + 44, y: cy }, p1: { x: (cx + pp.x) * 0.5, y: pp.y }, p2: { x: pp.x - 74, y: pp.y },
          t: 0, speed: 0.026 + Math.random() * 0.016, color: '#34d399', r: 3.6,
        });
      }
    });

    if (!active && Math.random() < 0.04 && poolPos[0] && poolPos[0].available) {
      const sp = srcPos[Math.floor(Math.random() * srcPos.length)];
      swState.particles.push({
        p0: { x: sp.x + 56, y: sp.y }, p1: { x: (sp.x + cx) * 0.5, y: sp.y }, p2: { x: cx - 44, y: cy },
        t: 0, speed: 0.012, color: 'rgba(192,132,252,0.55)', r: 2.0,
      });
    }

    swState.particles = swState.particles.filter((pt) => {
      pt.t += pt.speed;
      if (pt.t >= 1) return false;
      const pos = quadPt(pt.p0, pt.p1, pt.p2, pt.t);
      const prev = quadPt(pt.p0, pt.p1, pt.p2, Math.max(0, pt.t - 0.08));
      ctx.beginPath();
      ctx.moveTo(prev.x, prev.y);
      ctx.lineTo(pos.x, pos.y);
      ctx.strokeStyle = pt.color;
      ctx.lineWidth = pt.r * 1.1;
      ctx.lineCap = 'round';
      ctx.stroke();

      ctx.beginPath();
      ctx.arc(pos.x, pos.y, pt.r, 0, Math.PI * 2);
      ctx.fillStyle = '#ffffff';
      ctx.shadowColor = pt.color;
      ctx.shadowBlur = 12;
      ctx.fill();
      ctx.shadowBlur = 0;
      return true;
    });
  }

  function drawControlHub(ctx, cx, cy, active) {
    const glowR = active ? 58 + Math.sin(swState.animT * 2.5) * 6 : 48;
    const radGrad = ctx.createRadialGradient(cx, cy, 8, cx, cy, glowR);
    radGrad.addColorStop(0, active ? 'rgba(192,132,252,0.38)' : 'rgba(139,92,246,0.16)');
    radGrad.addColorStop(1, 'rgba(0,0,0,0)');
    ctx.fillStyle = radGrad;
    ctx.beginPath();
    ctx.arc(cx, cy, glowR, 0, Math.PI * 2);
    ctx.fill();

    ctx.save();
    ctx.translate(cx, cy);
    ctx.rotate(swState.animT);
    ctx.strokeStyle = swState.cacheFlash > 0 ? '#34d399' : '#c084fc';
    ctx.lineWidth = 2.4;
    for (let seg = 0; seg < 4; seg++) {
      ctx.beginPath();
      ctx.arc(0, 0, 42, seg * Math.PI * 0.5 + 0.18, (seg + 1) * Math.PI * 0.5 - 0.18);
      ctx.stroke();
    }
    ctx.rotate(-swState.animT * 2.1);
    ctx.strokeStyle = '#38bdf8';
    ctx.lineWidth = 1.6;
    for (let seg = 0; seg < 3; seg++) {
      ctx.beginPath();
      ctx.arc(0, 0, 32, seg * (Math.PI * 2 / 3) + 0.25, (seg + 1) * (Math.PI * 2 / 3) - 0.25);
      ctx.stroke();
    }
    ctx.restore();

    const qSat = Math.min(16, swState.qN);
    for (let i = 0; i < qSat; i++) {
      const ang = swState.animT * 1.3 + (i * Math.PI * 2) / Math.max(1, qSat);
      ctx.beginPath();
      ctx.arc(cx + Math.cos(ang) * 53, cy + Math.sin(ang) * 53, 4.2, 0, Math.PI * 2);
      ctx.fillStyle = '#fbbf24';
      ctx.shadowColor = '#f59e0b';
      ctx.shadowBlur = 10;
      ctx.fill();
      ctx.shadowBlur = 0;
    }

    ctx.beginPath();
    ctx.arc(cx, cy, 26, 0, Math.PI * 2);
    ctx.fillStyle = '#0d1324';
    ctx.fill();
    ctx.strokeStyle = active ? '#34d399' : 'rgba(192,132,252,0.5)';
    ctx.lineWidth = 1.5;
    ctx.stroke();

    ctx.fillStyle = '#ffffff';
    ctx.font = '700 12px ui-monospace, SFMono-Regular, monospace';
    ctx.textAlign = 'center';
    ctx.fillText(active ? `${swState.runN}/${swState.window}` : '⑂ MUX', cx, cy + 1);
    ctx.fillStyle = active ? '#fbbf24' : '#64748b';
    ctx.font = '600 9px ui-monospace, SFMono-Regular, monospace';
    ctx.fillText(swState.qN > 0 ? `Q:${swState.qN}` : (active ? 'RUN' : 'READY'), cx, cy + 13);
  }

  function drawSourceNodes(ctx, srcPos) {
    srcPos.forEach((sp) => {
      const hot = sp.count > 0;
      ctx.fillStyle = hot ? 'rgba(30, 41, 68, 0.96)' : 'rgba(14, 19, 34, 0.85)';
      ctx.strokeStyle = hot ? sp.color : 'rgba(148,163,184,0.22)';
      ctx.lineWidth = hot ? 1.8 : 1;
      ctx.beginPath();
      ctx.roundRect(sp.x - 56, sp.y - 16, 112, 32, 8);
      ctx.fill();
      ctx.stroke();

      ctx.fillStyle = hot ? '#ffffff' : '#94a3b8';
      ctx.font = '700 10.5px ui-monospace, SFMono-Regular, monospace';
      ctx.textAlign = 'center';
      ctx.fillText(sp.label, sp.x, sp.y + (hot ? -1 : 4));
      if (hot) {
        ctx.fillStyle = sp.color;
        ctx.font = '700 9.5px ui-monospace, SFMono-Regular, monospace';
        ctx.fillText(`● ${sp.count} ACTIVE`, sp.x, sp.y + 11);
      }
    });
  }

  function drawPoolNodes(ctx, poolPos) {
    poolPos.forEach((pp) => {
      const hot = pp.busy > 0;
      const bw = 152;
      const bh = 48;
      if (hot) {
        ctx.shadowColor = '#34d399';
        ctx.shadowBlur = 18;
      }
      ctx.fillStyle = hot ? 'rgba(16, 38, 36, 0.95)' : 'rgba(14, 20, 34, 0.9)';
      ctx.strokeStyle = hot ? '#34d399' : (pp.available ? 'rgba(52,211,153,0.45)' : 'rgba(100,116,139,0.25)');
      ctx.lineWidth = hot ? 2 : 1.1;
      ctx.beginPath();
      ctx.roundRect(pp.x - bw / 2, pp.y - bh / 2, bw, bh, 9);
      ctx.fill();
      ctx.stroke();
      ctx.shadowBlur = 0;

      ctx.textAlign = 'left';
      ctx.fillStyle = hot ? '#34d399' : (pp.available ? '#e2e8f0' : '#64748b');
      ctx.font = '700 11px ui-monospace, SFMono-Regular, monospace';
      const dot = hot ? '⚡' : (pp.available ? '●' : '○');
      ctx.fillText(`${dot} ${pp.id}`, pp.x - bw / 2 + 10, pp.y - 5);

      ctx.fillStyle = '#94a3b8';
      ctx.font = '500 9.5px ui-monospace, SFMono-Regular, monospace';
      ctx.fillText((pp.model || '').split('/').pop().slice(0, 20), pp.x - bw / 2 + 10, pp.y + 10);

      if (hot) {
        ctx.fillStyle = '#fbbf24';
        ctx.textAlign = 'right';
        ctx.font = '700 9.5px ui-monospace, SFMono-Regular, monospace';
        ctx.fillText(`${pp.busy} RUN`, pp.x + bw / 2 - 10, pp.y - 5);
      }
    });
  }

  function drawTopology() {
    const s = sizeHiDPI(topoCanvas);
    if (!s) return;
    const { ctx, w, h } = s;
    const active = swState.runN > 0 || swState.qN > 0;
    swState.animT += active ? 0.055 : 0.015;
    if (swState.cacheFlash > 0) swState.cacheFlash = Math.max(0, swState.cacheFlash - 0.03);

    ctx.clearRect(0, 0, w, h);
    ctx.fillStyle = 'rgba(148, 163, 184, 0.10)';
    for (let gx = 20; gx < w; gx += 28) {
      for (let gy = 30; gy < h; gy += 28) ctx.fillRect(gx, gy, 1.2, 1.2);
    }

    const cx = w * 0.50;
    const cy = h * 0.54;
    const sources = [
      { id: 'mcp',   label: 'MCP SWARM',   color: '#c084fc' },
      { id: 'bench', label: 'BENCH / CLI', color: '#38bdf8' },
      { id: 'web',   label: 'SWARM DASH',  color: '#34d399' },
      { id: 'tui',   label: 'TERMINAL UI', color: '#60a5fa' },
    ];
    const pools = swState.pools.length ? swState.pools : [
      { id: 'local-gpu', model: 'waiting for telemetry', available: false, allowed_tiers: ['code', 'reason'] },
    ];

    const srcBusy = {};
    const poolBusy = {};
    swState.jobs.forEach((j) => {
      let k = (j.source || 'bench').toLowerCase();
      if (k === 'dash') k = 'tui';
      if (k === 'cli') k = 'bench';
      srcBusy[k] = (srcBusy[k] || 0) + 1;
      if (j.state === 'running') poolBusy[j.worker_pool] = (poolBusy[j.worker_pool] || 0) + 1;
    });

    const srcPos = sources.map((src, i) => ({
      ...src,
      x: Math.max(96, w * 0.14),
      y: 54 + i * ((h - 86) / Math.max(1, sources.length - 1)),
      count: srcBusy[src.id] || 0,
    }));
    const poolPos = pools.slice(0, 4).map((p, i, arr) => ({
      ...p,
      x: Math.min(w - 110, w * 0.85),
      y: arr.length === 1 ? cy : (60 + i * ((h - 96) / Math.max(1, arr.length - 1))),
      busy: poolBusy[p.id] || 0,
    }));

    drawConduitsAndParticles(ctx, cx, cy, srcPos, poolPos, active);
    drawControlHub(ctx, cx, cy, active);
    drawSourceNodes(ctx, srcPos);
    drawPoolNodes(ctx, poolPos);

    swState.ripples = swState.ripples.filter((rp) => {
      rp.r += 2.2;
      rp.a -= 0.032;
      if (rp.a <= 0) return false;
      ctx.beginPath();
      ctx.arc(rp.x, rp.y, rp.r, 0, Math.PI * 2);
      ctx.strokeStyle = `rgba(52, 211, 153, ${rp.a.toFixed(2)})`;
      ctx.lineWidth = 2;
      ctx.stroke();
      return true;
    });
  }

  function drawArcGauge() {
    const s = sizeHiDPI(arcCanvas);
    if (!s) return;
    const { ctx, w, h } = s;
    ctx.clearRect(0, 0, w, h);
    const cx = w / 2;
    const cy = h - 10;
    const r = Math.min(w * 0.42, h - 18);
    const pct = Math.max(0, Math.min(100, swState.ramPct));
    const ceil = Math.max(50, Math.min(99, swState.ramCeil));

    ctx.beginPath();
    ctx.arc(cx, cy, r, Math.PI, 0);
    ctx.strokeStyle = 'rgba(148,163,184,0.16)';
    ctx.lineWidth = 11;
    ctx.lineCap = 'round';
    ctx.stroke();

    const endAng = Math.PI + (Math.PI * pct / 100);
    const col = pct >= ceil ? '#f87171' : (pct >= ceil - 10 ? '#fbbf24' : '#34d399');
    ctx.beginPath();
    ctx.arc(cx, cy, r, Math.PI, endAng);
    ctx.strokeStyle = col;
    ctx.lineWidth = 11;
    ctx.lineCap = 'round';
    ctx.shadowColor = col;
    ctx.shadowBlur = 10;
    ctx.stroke();
    ctx.shadowBlur = 0;

    const cAng = Math.PI + (Math.PI * ceil / 100);
    ctx.beginPath();
    ctx.moveTo(cx + Math.cos(cAng) * (r - 9), cy + Math.sin(cAng) * (r - 9));
    ctx.lineTo(cx + Math.cos(cAng) * (r + 9), cy + Math.sin(cAng) * (r + 9));
    ctx.strokeStyle = '#f87171';
    ctx.lineWidth = 2.5;
    ctx.stroke();

    ctx.fillStyle = '#ffffff';
    ctx.font = '800 20px ui-monospace, SFMono-Regular, monospace';
    ctx.textAlign = 'center';
    ctx.fillText(`${pct.toFixed(0)}%`, cx, cy - 16);
    ctx.fillStyle = '#94a3b8';
    ctx.font = '600 9.5px ui-monospace, SFMono-Regular, monospace';
    ctx.fillText(`BRAKE @ ${ceil}%`, cx, cy - 2);
  }

  function drawWaveChart() {
    const s = sizeHiDPI(waveCanvas);
    if (!s) return;
    const { ctx, w, h } = s;
    ctx.clearRect(0, 0, w, h);
    const n = swState.waveRun.length;
    let maxV = 2;
    for (let i = 0; i < n; i++) maxV = Math.max(maxV, swState.waveRun[i] + swState.waveQueue[i]);

    const drawArea = (series, stroke, fillTop) => {
      ctx.beginPath();
      for (let i = 0; i < n; i++) {
        const x = (i / (n - 1)) * w;
        const y = h - 6 - (series[i] / maxV) * (h - 14);
        if (i === 0) ctx.moveTo(x, y);
        else ctx.lineTo(x, y);
      }
      ctx.strokeStyle = stroke;
      ctx.lineWidth = 2;
      ctx.stroke();
      ctx.lineTo(w, h);
      ctx.lineTo(0, h);
      ctx.closePath();
      const g = ctx.createLinearGradient(0, 0, 0, h);
      g.addColorStop(0, fillTop);
      g.addColorStop(1, 'rgba(0,0,0,0)');
      ctx.fillStyle = g;
      ctx.fill();
    };

    const total = swState.waveRun.map((r, i) => r + swState.waveQueue[i]);
    drawArea(total, '#f59e0b', 'rgba(245,158,11,0.28)');
    drawArea(swState.waveRun, '#c084fc', 'rgba(192,132,252,0.42)');
  }

  function drawTTFTChart() {
    const s = sizeHiDPI(ttftCanvas);
    if (!s) return;
    const { ctx, w, h } = s;
    ctx.clearRect(0, 0, w, h);
    const evs = swState.records.slice(-26);
    if (!evs.length) {
      ctx.fillStyle = '#64748b';
      ctx.font = '600 11px ui-monospace, SFMono-Regular, monospace';
      ctx.textAlign = 'center';
      ctx.fillText('No delegations logged yet', w / 2, h / 2);
      return;
    }
    let maxT = 500;
    evs.forEach((e) => { if (e.ttft_ms > maxT) maxT = e.ttft_ms; });
    const gap = 3;
    const bw = Math.max(4, (w - gap * (evs.length - 1)) / evs.length);
    evs.forEach((e, i) => {
      const bh = e.cache_hit ? 6 : Math.max(6, ((e.ttft_ms || 0) / maxT) * (h - 14));
      const x = i * (bw + gap);
      const y = h - bh;
      ctx.fillStyle = e.error ? '#f87171'
        : (e.cache_hit ? '#34d399' : ((e.ttft_ms || 0) < 350 ? '#38bdf8' : ((e.ttft_ms || 0) > 3000 ? '#fbbf24' : '#c084fc')));
      ctx.beginPath();
      ctx.roundRect(x, y, bw, bh, [3, 3, 0, 0]);
      ctx.fill();
    });
  }

  function animLoop(ts) {
    const active = swState.runN + swState.qN > 0 || swState.ripples.length > 0 || swState.cacheFlash > 0.02;
    if (!document.hidden && (active || !lastFrameAt || ts - lastFrameAt >= 100)) {
      lastFrameAt = ts;
      drawTopology();
    }
    requestAnimationFrame(animLoop);
  }

  function ingestTelemetry(data) {
    const st = data.status || {};
    const sw = st.swarm || {};
    const m = data.metrics || {};
    const jobs = st.active_jobs || [];
    const pools = st.local_workers || [];
    const cfg = data.config || {};
    const recs = data.event_records || [];

    const runN = jobs.filter((j) => j.state === 'running').length || sw.active || 0;
    const qN = jobs.filter((j) => j.state !== 'running').length || sw.queued || 0;

    const latestRec = recs.length ? recs[recs.length - 1] : null;
    const tailRaw = latestRec ? latestRec.raw : '';
    if (tailRaw && swState.lastEventRaw && tailRaw !== swState.lastEventRaw) {
      if (latestRec.cache_hit) swState.cacheFlash = 1.0;
      const rect = topoCanvas.getBoundingClientRect();
      swState.ripples.push({ x: Math.min(rect.width - 110, rect.width * 0.85), y: rect.height * 0.54, r: 20, a: 0.9 });
    }
    if (tailRaw) swState.lastEventRaw = tailRaw;

    swState.runN = runN;
    swState.qN = qN;
    swState.window = sw.window || 1;
    swState.maxWindow = sw.max_window || 1;
    swState.ramPct = (!m.unified_memory && m.vram_percent > 0) ? m.vram_percent : (m.ram_percent || 0);
    swState.ramCeil = sw.ram_ceiling_pct || 85;
    swState.brake = sw.brake_reason || 'nominal';
    swState.reorders = sw.total_affinity_reorders || 0;
    swState.pools = pools;
    swState.jobs = jobs;
    swState.records = recs;

    swState.waveRun.push(runN); if (swState.waveRun.length > 48) swState.waveRun.shift();
    swState.waveQueue.push(qN); if (swState.waveQueue.length > 48) swState.waveQueue.shift();

    const livePill = document.getElementById('sw-live-pill');
    if (runN + qN > 0) {
      livePill.className = 'sw-pill live';
      livePill.textContent = `● SWARM LIVE · ${runN} RUN · ${qN} QUEUED`;
    } else {
      livePill.className = 'sw-pill idle';
      livePill.textContent = '○ STANDBY';
    }

    const brk = document.getElementById('sw-brake-pill');
    const brakeArmed = Boolean(cfg.swarm_guard_enabled) && sw.hardware_tier !== 'remote' && swState.ramPct >= swState.ramCeil;
    if (brakeArmed && (swState.brake === 'nominal' || swState.brake === 'manual-cap')) {
      brk.textContent = 'RAM-BRAKE ARMED (1x)';
      brk.className = 'sw-pill hot';
    } else {
      const brkTxt = swState.brake.toUpperCase();
      brk.textContent = brkTxt;
      const isHot = brkTxt.includes('PRESSURE') || brkTxt.includes('ERR') || brkTxt.includes('SPIKE');
      brk.className = 'sw-pill ' + (brkTxt === 'NOMINAL' ? 'live' : (isHot ? 'hot' : 'warn'));
    }

    const memStr = (!m.unified_memory && m.total_vram_gb > 0)
      ? `${(m.used_vram_gb || 0).toFixed(1)}/${m.total_vram_gb.toFixed(0)} GB VRAM`
      : `${(m.used_ram_gb || 0).toFixed(1)}/${(m.total_ram_gb || 0).toFixed(0)} GB RAM`;
    document.getElementById('sw-gpu-line').textContent = `${m.gpu_name || sw.hardware_tier || 'Local'} · ${sw.hardware_tier || 'compact'}`;
    document.getElementById('sw-mem-txt').textContent = memStr;
    const reorderTxt = swState.reorders > 0 ? ` · ${swState.reorders} KV-reorders` : '';
    document.getElementById('sw-slots-txt').textContent = `AIMD Window ${swState.window}/${swState.maxWindow} · Q-Cap ${sw.max_queue || 32}${reorderTxt}`;
    document.getElementById('sw-totals-kpi').textContent = `${runN} run · ${qN} queued · ${recs.length} recent`;

    const caches = recs.filter((e) => e.cache_hit).length;
    const nonZeroTTFT = recs.filter((e) => (e.ttft_ms || 0) > 0);
    const avgTTFT = nonZeroTTFT.length ? Math.round(nonZeroTTFT.reduce((a, b) => a + b.ttft_ms, 0) / nonZeroTTFT.length) : 0;
    document.getElementById('sw-ttft-kpi').textContent = `Avg ${avgTTFT}ms · ${caches} 0ms cache hits`;
    document.getElementById('sw-cache-kpi').textContent = `${recs.length} recent turns`;

    if (document.activeElement !== swGuard) swGuard.checked = !!cfg.swarm_guard_enabled;
    if (document.activeElement !== swCap) setSelectOrAdd(swCap, String(cfg.swarm_max_concurrent || 0));
    if (document.activeElement !== swRam) setSelectOrAdd(swRam, String(cfg.swarm_ram_ceiling_pct || 85), '%');

    const jobsHTML = jobs.length === 0
      ? '<div class="mono-muted-sm sw-empty-msg">Standing by across mcp / tui / bench / dash.<br/><br/>Click <b>⚡ 4x Swarm</b> or <b>🔥 8x Stress</b> above, or run <code>ionmux bench --swarm 12</code> in any terminal, to watch the swarm light up in real time.</div>'
      : jobs.map((j) => {
        const isRun = j.state === 'running';
        const elSec = Math.max(0, (Date.now() - Date.parse(j.started_at || '')) / 1000).toFixed(1);
        return `<div class="sw-job-card ${isRun ? 'running' : 'queued'}">
          <div class="sw-job-head">
            <span>${isRun ? '<span class="sw-job-state-run">● RUNNING</span>' : '<span class="sw-job-state-q">◷ QUEUED</span>'} <span class="sw-job-src">[${esc((j.source || 'cli').toUpperCase())}]</span> <b>${esc(j.worker_pool || '')}</b></span>
            <span class="sw-job-age">${Number.isNaN(parseFloat(elSec)) ? '' : elSec + 's'}</span>
          </div>
          <div class="sw-job-preview">${esc(j.prompt_preview || '')}</div>
          ${isRun ? '<div class="sw-job-sweep"></div>' : ''}
        </div>`;
      }).join('');
    if (jobsHTML !== lastJobsHTML) {
      lastJobsHTML = jobsHTML;
      document.getElementById('sw-jobs').innerHTML = jobsHTML;
    }

    const evBox = document.getElementById('sw-events');
    const nearBottom = (evBox.scrollHeight - evBox.scrollTop - evBox.clientHeight) < 28;
    const eventsHTML = recs.length === 0
      ? '<div class="mono-muted-sm sw-empty-msg-sm">No delegation events logged yet.</div>'
      : recs.slice(-30).map((e) => {
        const isErr = Boolean(e.error);
        const cls = isErr ? 'err' : (e.cache_hit ? 'cache' : (e.lane === 'cloud' ? 'cloud' : 'local'));
        const lbl = isErr ? 'ERR' : (e.cache_hit ? 'CACHE 0ms' : (e.lane === 'cloud' ? 'CLOUD' : 'LOCAL'));
        const mdlShort = (e.model || '').split('/').pop();
        const detail = isErr
          ? `<span class="sw-ev-err" title="${esc(e.error)}">${esc(e.error)}</span>`
          : `<span class="sw-ev-model" title="${esc(e.model || '')}">${esc(mdlShort)}</span>`;
        const latCls = (!isErr && (e.ttft_ms || 0) < 350) ? 'sw-ev-lat-hot' : 'sw-ev-lat';
        return `<div class="sw-ev-row">
          <span class="sw-ev-time">${esc(e.time_short || '')}</span>
          <span class="sw-tag ${cls}">${lbl}</span>
          <span class="sw-ev-prov">${esc(e.provider || e.lane)}</span>
          ${detail}
          <span class="${latCls}">TTFT ${e.ttft_ms || 0}ms · ${((e.total_ms || 0) / 1000).toFixed(2)}s</span>
        </div>`;
      }).join('');
    if (eventsHTML !== lastEventsHTML) {
      lastEventsHTML = eventsHTML;
      evBox.innerHTML = eventsHTML;
      if (nearBottom) evBox.scrollTop = evBox.scrollHeight;
    }

    drawArcGauge();
    drawWaveChart();
    drawTTFTChart();
  }

  async function pollNow() {
    if (document.hidden || swInFlight) return;
    swInFlight = true;
    try {
      const data = await api('/api/swarm/telemetry');
      ingestTelemetry(data);
    } catch (err) {
      swState.runN = 0;
      swState.qN = 0;
      const livePill = document.getElementById('sw-live-pill');
      livePill.className = 'sw-pill hot';
      livePill.textContent = '✕ OFFLINE';
      const brk = document.getElementById('sw-brake-pill');
      brk.className = 'sw-pill idle';
      brk.textContent = 'DISCONNECTED';
      showSwarmError('Telemetry offline: ' + err.message);
    } finally {
      swInFlight = false;
    }
  }

  async function saveSwarmPolicy(patch) {
    try {
      await api('/api/swarm/policy', {
        method: 'PUT',
        body: JSON.stringify(patch),
      });
      pollNow();
    } catch (err) {
      showSwarmError('Policy error: ' + err.message);
    }
  }

  swGuard.onchange = () => saveSwarmPolicy({ swarm_guard_enabled: swGuard.checked });
  swCap.onchange = () => saveSwarmPolicy({ swarm_max_concurrent: parseInt(swCap.value, 10) || 0 });
  swRam.onchange = () => saveSwarmPolicy({ swarm_ram_ceiling_pct: parseInt(swRam.value, 10) || 85 });

  const wireFireButton = (btnId, n, label) => {
    const btn = document.getElementById(btnId);
    btn.onclick = async () => {
      btn.disabled = true;
      try {
        await api('/api/swarm/test?n=' + n, { method: 'POST' });
        pollNow();
      } catch (err) {
        showSwarmError(label + ' error: ' + err.message);
      } finally { btn.disabled = false; }
    };
  };
  wireFireButton('sw-fire-4', 4, '4x Swarm');
  wireFireButton('sw-fire-8', 8, '8x Stress');

  document.getElementById('sw-kill').onclick = async () => {
    const btn = document.getElementById('sw-kill');
    btn.disabled = true;
    btn.textContent = '🛑 Killing...';
    try {
      await api('/api/swarm/kill', { method: 'POST' });
      swState.particles = [];
      pollNow();
      btn.textContent = '✓ Killed';
    } catch (err) {
      btn.textContent = '✕ Kill Failed';
      showSwarmError('Kill failed: ' + err.message);
    } finally {
      setTimeout(() => { btn.textContent = '🛑 Kill Swarm'; btn.disabled = false; }, 900);
    }
  };

  pollNow();
  setInterval(pollNow, 500);
  requestAnimationFrame(animLoop);
})();
