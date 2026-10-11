(() => {
  "use strict";

  const state = {
    currentView: "overview",
    cluster: null,
    activeRun: null,
    runs: [],
    selectedRunId: "",
    compareLeftId: "",
    compareRightId: "",
    benchmarkEvents: [],
    k8sEvents: [],
    sseConnected: false,
    lastSseAt: null,
    lab: {
      requestedAgents: 10,
      strategy: "warm-pool",
      concurrency: 10,
      warmPoolTarget: 5,
      mode: "sandbox-only",
      readyTimeoutSec: 180,
      execTimeoutSec: 30,
      staggerMs: 0,
      title: "",
    },
  };

  // Utility helpers
  const $ = (id) => document.getElementById(id);
  const esc = (s) =>
    String(s ?? "")
      .replace(/&/g, "&amp;")
      .replace(/</g, "&lt;")
      .replace(/>/g, "&gt;")
      .replace(/"/g, "&quot;");

  const fmtMs = (ms) => {
    if (ms === null || ms === undefined || Number.isNaN(Number(ms))) return "—";
    const n = Number(ms);
    if (n === 0) return "0 ms";
    if (n < 1000) return `${Math.round(n)} ms`;
    return `${(n / 1000).toFixed(2)} s`;
  };

  const fmtTime = (iso) => {
    if (!iso) return "—";
    const d = new Date(iso);
    if (Number.isNaN(d.getTime()) || d.getFullYear() < 2000) return "—";
    return d.toISOString().replace("T", " ").replace("Z", " UTC");
  };

  const fmtShortTime = (iso) => {
    if (!iso) return "—";
    const d = new Date(iso);
    if (Number.isNaN(d.getTime()) || d.getFullYear() < 2000) return "—";
    return d.toISOString().slice(11, 23);
  };

  const fmtWorkload = (wl) => {
    if (!wl) return "0/0";
    if (typeof wl === "string") return wl;
    return `${wl.ready_replicas ?? 0}/${wl.total_replicas ?? 0}`;
  };

  const strategyBadge = (strat) => {
    switch (strat) {
      case "warm-pool":
        return `<span class="tag tag-emerald">WARM POOL</span>`;
      case "cold-start":
        return `<span class="tag tag-cyan">COLD START</span>`;
      case "mixed":
        return `<span class="tag tag-indigo">MIXED 50/50</span>`;
      default:
        return `<span class="tag tag-slate">${esc(strat || "unknown")}</span>`;
    }
  };

  const launchBadge = (lt) => {
    if (lt === "warm" || lt === "pool") return `<span class="tag tag-emerald">${esc(lt.toUpperCase())}</span>`;
    if (lt === "cold") return `<span class="tag tag-cyan">COLD</span>`;
    return `<span class="tag tag-slate">${esc(lt || "pending")}</span>`;
  };

  const statusBadge = (st) => {
    switch (st) {
      case "success":
      case "completed":
        return `<span class="tag tag-emerald">${esc(st.toUpperCase())}</span>`;
      case "executing":
      case "running":
        return `<span class="tag tag-indigo">${esc(st.toUpperCase())}</span>`;
      case "provisioning":
        return `<span class="tag tag-cyan">PROVISIONING</span>`;
      case "queued":
        return `<span class="tag tag-slate">QUEUED</span>`;
      case "canceled":
      case "canceling":
        return `<span class="tag tag-amber">${esc(st.toUpperCase())}</span>`;
      default:
        return `<span class="tag tag-rose">${esc((st || "failed").toUpperCase())}</span>`;
    }
  };

  const lifecycleStateBadge = (ls) => {
    switch (ls) {
      case "warm-idle":
      case "warm_idle":
        return `<span class="tag tag-emerald">WARM POOL READY</span>`;
      case "claimed-warm":
      case "claimed_warm":
        return `<span class="tag tag-indigo">CLAIMED (WARM)</span>`;
      case "claimed-cold":
      case "claimed_cold":
        return `<span class="tag tag-cyan">CLAIMED (COLD)</span>`;
      case "replenishing":
        return `<span class="tag tag-amber">REPLENISHING</span>`;
      case "provisioning-cold":
      case "cold_provisioning":
        return `<span class="tag tag-cyan">COLD PROVISIONING</span>`;
      default:
        return `<span class="tag tag-slate">${esc(ls)}</span>`;
    }
  };

  // Report field accessors compatible with loadtest.StageReport JSON tags
  const repProv = (rep) => (rep && (rep.sandbox_provisioning_latency_ms || rep.provisioning_latency)) || {};
  const repWarmProv = (rep) => (rep && (rep.warm_provisioning_latency_ms || rep.warm_provisioning_latency)) || {};
  const repColdProv = (rep) => (rep && (rep.cold_provisioning_latency_ms || rep.cold_provisioning_latency)) || {};
  const repQueue = (rep) => (rep && (rep.queue_wait_latency_ms || rep.queue_wait_latency)) || {};
  const repExec = (rep) => (rep && (rep.code_execution_latency_ms || rep.execution_latency)) || {};
  const repClean = (rep) => (rep && (rep.sandbox_cleanup_latency_ms || rep.cleanup_latency)) || {};
  const repE2EAll = (rep) => (rep && (rep.end_to_end_latency_all_ms || rep.end_to_end_latency_all)) || {};
  const repE2ESucc = (rep) => (rep && (rep.end_to_end_latency_success_ms || rep.end_to_end_latency_success)) || {};
  const repReq = (rep) => (rep && (rep.requested_tasks ?? rep.requested)) || 0;
  const repWall = (rep) => (rep && (rep.wall_clock_duration_ms ?? rep.wall_clock_ms)) || 0;
  const repPeak = (rep) => (rep && (rep.observed_max_in_flight ?? rep.peak_in_flight)) || 0;

  // Setup Dialog light-dismiss fallback for browsers without native HTMLDialogElement.prototype.closedBy
  function initDialogLightDismiss() {
    const dialog = $("detailDrawer");
    if (!dialog) return;
    if (!("closedBy" in HTMLDialogElement.prototype)) {
      dialog.addEventListener("click", (event) => {
        if (event.target !== dialog) return;
        const rect = dialog.getBoundingClientRect();
        const isDialogContent =
          rect.top <= event.clientY &&
          event.clientY <= rect.top + rect.height &&
          rect.left <= event.clientX &&
          event.clientX <= rect.left + rect.width;
        if (isDialogContent) return;
        dialog.close();
      });
    }
  }

  function switchView(viewName) {
    state.currentView = viewName;
    document.querySelectorAll(".nav-tab").forEach((btn) => {
      btn.classList.toggle("active", btn.dataset.view === viewName);
    });
    document.querySelectorAll(".view-panel").forEach((panel) => {
      panel.classList.toggle("active", panel.id === `view-${viewName}`);
    });
    renderAll();
  }

  // API Fetching & SSE Stream
  async function fetchInitialData() {
    try {
      const [clusterRes, benchRes, eventsRes] = await Promise.all([
        fetch("/api/v1/cluster/overview"),
        fetch("/api/v1/benchmarks"),
        fetch("/api/v1/events"),
      ]);
      if (clusterRes.ok) {
        state.cluster = await clusterRes.json();
      }
      if (benchRes.ok) {
        const bData = await benchRes.json();
        state.activeRun = bData.active_run || null;
        state.runs = bData.runs || [];
        ensureSelectedRuns();
      }
      if (eventsRes.ok) {
        const eData = await eventsRes.json();
        state.k8sEvents = eData.kubernetes_events || [];
        state.benchmarkEvents = eData.benchmark_events || [];
      }
      renderAll();
      scrapePrometheusMetrics();
    } catch (err) {
      console.error("Failed initial fetch:", err);
    }
  }

  function ensureSelectedRuns() {
    if (state.activeRun && state.activeRun.status === "running") {
      state.selectedRunId = state.activeRun.id;
    } else if (!state.selectedRunId && state.runs.length > 0) {
      state.selectedRunId = state.runs[0].id;
    }
    if (state.runs.length >= 2) {
      if (!state.compareLeftId) {
        const baseline = state.runs.find((r) => r.id.startsWith("baseline-")) || state.runs[state.runs.length - 1];
        state.compareLeftId = baseline.id;
      }
      if (!state.compareRightId) {
        const candidate = state.runs.find((r) => r.id !== state.compareLeftId) || state.runs[0];
        state.compareRightId = candidate.id;
      }
    } else if (state.runs.length === 1) {
      state.compareLeftId = state.runs[0].id;
      state.compareRightId = state.runs[0].id;
    }
  }

  function upsertRunInList(run) {
    if (!run) return;
    const idx = state.runs.findIndex((r) => r.id === run.id);
    if (idx >= 0) {
      state.runs[idx] = run;
    } else {
      state.runs.unshift(run);
    }
  }

  function connectSSE() {
    const es = new EventSource("/api/v1/stream");
    es.onopen = () => {
      state.sseConnected = true;
      state.lastSseAt = new Date();
      renderHeader();
    };
    es.onmessage = (evt) => {
      state.sseConnected = true;
      state.lastSseAt = new Date();
      try {
        const env = JSON.parse(evt.data);
        if (env.cluster) {
          state.cluster = env.cluster;
          if (env.cluster.recent_events) {
            state.k8sEvents = env.cluster.recent_events;
          }
        }
        if (env.active_run) {
          const prevStatus = state.activeRun ? state.activeRun.status : null;
          state.activeRun = env.active_run;
          upsertRunInList(env.active_run);
          if (env.active_run.status === "running") {
            state.selectedRunId = env.active_run.id;
          } else if (prevStatus === "running" && env.active_run.status !== "running") {
            fetch("/api/v1/benchmarks")
              .then((r) => r.json())
              .then((d) => {
                state.runs = d.runs || state.runs;
                ensureSelectedRuns();
                renderAll();
              })
              .catch(() => {});
          }
        }
        if (env.event) {
          state.benchmarkEvents.unshift(env.event);
          if (state.benchmarkEvents.length > 200) {
            state.benchmarkEvents.length = 200;
          }
        }
        renderAll();
      } catch (e) {
        console.error("SSE parse error:", e);
      }
    };
    es.onerror = () => {
      state.sseConnected = false;
      renderHeader();
    };
  }

  // Render Top Header & Active Banner
  function renderHeader() {
    const cl = state.cluster;
    if (cl) {
      const projLabel = cl.project_id || (cl.mode === "local-runtime" ? "local-runtime" : "project-unconfigured");
      $("headerClusterMeta").textContent = `${projLabel} • ${cl.location || "us-central1"} • ${cl.cluster_name || "adk-sandbox-autopilot"} • ns/${cl.namespace || "agent-sandbox"}`;
      const dot = $("clusterHealthDot");
      const routerOk = cl.router_deployment && cl.router_deployment.healthy;
      const isHealthy = cl.connected && routerOk;
      dot.className = `status-dot ${isHealthy ? "healthy" : cl.connected ? "degraded" : "error"}`;
      $("clusterHealthLabel").textContent = isHealthy ? "GKE HEALTHY" : cl.connected ? "GKE CONNECTED" : "DISCONNECTED";

      const wp = (cl.warm_pools || []).find((w) => w.pool_role === "warm-pool") || (cl.warm_pools || [])[0];
      if (wp) {
        $("headerWarmPoolVal").textContent = `${wp.ready} / ${wp.desired} Ready`;
      }
      $("navSandboxCount").textContent = String((cl.sandboxes || []).length);
    }

    const sseDot = $("ssePulseDot");
    const sseLabel = $("sseStatusLabel");
    if (state.sseConnected) {
      sseDot.className = "pulse-dot emerald";
      sseLabel.textContent = "LIVE 1s SSE";
    } else {
      sseDot.className = "pulse-dot amber";
      sseLabel.textContent = "SSE RECONNECTING";
    }

    $("navHistoryCount").textContent = String(state.runs.length);

    const active = state.activeRun && state.activeRun.status === "running" ? state.activeRun : null;
    const banner = $("globalActiveBanner");
    const navBadge = $("navLiveBadge");
    const btnCancelLab = $("btnLabCancelBenchmark");

    if (active) {
      banner.classList.remove("hidden");
      navBadge.classList.remove("hidden");
      btnCancelLab.classList.remove("hidden");
      const c = active.counters || {};
      const pct = c.requested > 0 ? Math.round((c.completed / c.requested) * 100) : 0;
      $("bannerRunTitle").textContent = `${active.id} — ${active.title}`;
      $("bannerRunMeta").textContent = `Strategy: ${active.strategy} • Concurrency: ${active.concurrency} • In-flight: ${c.running || 0} (Provisioning: ${c.provisioning || 0}, Executing: ${c.executing || 0})`;
      $("bannerProgressFill").style.width = `${pct}%`;
      $("bannerProgressText").textContent = `${c.completed || 0} / ${c.requested || 0} (${pct}%) • ${((active.elapsed_ms || 0) / 1000).toFixed(1)}s`;
    } else {
      banner.classList.add("hidden");
      navBadge.classList.add("hidden");
      btnCancelLab.classList.add("hidden");
    }
  }

  // VIEW 1: OVERVIEW
  function renderOverview() {
    const cl = state.cluster;
    const sum = (cl && cl.sandbox_summary) || {
      total_sandboxes: 0,
      warm_idle: 0,
      claimed_warm: 0,
      claimed_cold: 0,
      replenishing: 0,
      provisioning_cold: 0,
      active_claims: 0,
    };
    const wp = ((cl && cl.warm_pools) || []).find((w) => w.pool_role === "warm-pool") || {
      name: "go-runtime-warmpool",
      desired: 5,
      ready: 0,
    };

    const latestRun = state.activeRun || state.runs[0] || null;
    const latestRep = latestRun && latestRun.report ? latestRun.report : null;

    $("overviewNsCode").textContent = (cl && cl.namespace) || "agent-sandbox";

    // Top 4 KPI Cards
    $("overviewTopCards").innerHTML = `
      <div class="kpi-card">
        <div class="kpi-head">
          <span>GKE Cluster &amp; Router</span>
          <span class="tag ${cl && cl.connected ? "tag-emerald" : "tag-rose"}">${cl && cl.connected ? "CONNECTED" : "OFFLINE"}</span>
        </div>
        <div class="kpi-value">${esc((cl && cl.cluster_name) || "adk-sandbox-autopilot")}</div>
        <div class="kpi-sub">
          <span>Router: <code>${esc(fmtWorkload(cl && cl.router_deployment))}</code></span>
          <span>•</span>
          <span>Agent: <code>${esc(fmtWorkload(cl && cl.agent_deployment))}</code></span>
        </div>
      </div>

      <div class="kpi-card">
        <div class="kpi-head">
          <span>Warm Pool Capacity</span>
          <span class="tag tag-emerald">${esc(wp.name)}</span>
        </div>
        <div class="kpi-value">${wp.ready} <span style="font-size:15px;color:var(--text-secondary)">/ ${wp.desired} Ready</span></div>
        <div class="kpi-sub">
          <span>Available Idle: <strong>${sum.warm_idle}</strong></span>
          <span>•</span>
          <span>Replenishing: <strong>${sum.replenishing}</strong></span>
        </div>
      </div>

      <div class="kpi-card">
        <div class="kpi-head">
          <span>Active Sandboxes &amp; Claims</span>
          <span class="tag tag-indigo">v1beta1 CRDs</span>
        </div>
        <div class="kpi-value">${sum.claimed_warm + sum.claimed_cold} <span style="font-size:15px;color:var(--text-secondary)">In Use (${sum.total_sandboxes} Total)</span></div>
        <div class="kpi-sub">
          <span>Warm-Claimed: <strong>${sum.claimed_warm}</strong></span>
          <span>•</span>
          <span>Cold-Claimed: <strong>${sum.claimed_cold}</strong></span>
        </div>
      </div>

      <div class="kpi-card">
        <div class="kpi-head">
          <span>Latest Benchmark Telemetry</span>
          ${latestRun ? strategyBadge(latestRun.strategy) : `<span class="tag tag-slate">NO RUNS</span>`}
        </div>
        <div class="kpi-value">
          ${latestRep ? `${latestRep.success_rate_pct.toFixed(1)}% <span style="font-size:15px;color:var(--text-secondary)">(${latestRep.successful_tasks}/${repReq(latestRep)})</span>` : latestRun ? `${latestRun.counters.completed}/${latestRun.counters.requested}` : "—"}
        </div>
        <div class="kpi-sub">
          ${
            latestRep
              ? `<span>Claim p50: <strong>${fmtMs(repProv(latestRep).p50_ms)}</strong></span> • <span>E2E p50: <strong>${fmtMs(repE2EAll(latestRep).p50_ms)}</strong></span>`
              : `<span>Select Benchmark Lab to run workload</span>`
          }
        </div>
      </div>
    `;

    // Stacked bar & 5 mutually exclusive state cards
    const coldProvCount = sum.provisioning_cold ?? sum.cold_provisioning ?? 0;
    const total = Math.max(sum.total_sandboxes, 1);
    const pct = (n) => ((n / total) * 100).toFixed(1);
    $("sandboxStateStackedBar").innerHTML = `
      <div class="stacked-segment" style="width:${pct(sum.warm_idle)}%;background:var(--emerald)" title="Warm Pool Ready: ${sum.warm_idle}"></div>
      <div class="stacked-segment" style="width:${pct(sum.claimed_warm)}%;background:var(--indigo)" title="Claimed (Warm): ${sum.claimed_warm}"></div>
      <div class="stacked-segment" style="width:${pct(sum.claimed_cold)}%;background:var(--cyan)" title="Claimed (Cold): ${sum.claimed_cold}"></div>
      <div class="stacked-segment" style="width:${pct(sum.replenishing)}%;background:var(--amber)" title="Warm Pool Replenishing: ${sum.replenishing}"></div>
      <div class="stacked-segment" style="width:${pct(coldProvCount)}%;background:#ec4899" title="Provisioning (Cold): ${coldProvCount}"></div>
    `;

    $("sandboxStateCards").innerHTML = `
      <div class="state-box emerald">
        <div class="state-box-top">
          <span class="state-box-title">1. Warm Pool Ready</span>
          <span class="state-box-count" style="color:var(--emerald)">${sum.warm_idle}</span>
        </div>
        <p class="state-box-desc">Pre-warmed sandboxes owned by <code>go-runtime-warmpool</code> with <code>Ready=True</code> awaiting instant claim.</p>
      </div>

      <div class="state-box indigo">
        <div class="state-box-top">
          <span class="state-box-title">2. Claimed (Warm-Backed)</span>
          <span class="state-box-count" style="color:#a5b4fc">${sum.claimed_warm}</span>
        </div>
        <p class="state-box-desc">Active agent sandboxes adopted from the warm pool via <code>SandboxClaim</code> handoff (~35–90ms).</p>
      </div>

      <div class="state-box cyan">
        <div class="state-box-top">
          <span class="state-box-title">3. Claimed (Cold-Started)</span>
          <span class="state-box-count" style="color:var(--cyan)">${sum.claimed_cold}</span>
        </div>
        <p class="state-box-desc">Active agent sandboxes provisioned on-demand from <code>go-runtime-template</code> without warm pool.</p>
      </div>

      <div class="state-box amber">
        <div class="state-box-top">
          <span class="state-box-title">4. Warm Pool Replenishing</span>
          <span class="state-box-count" style="color:var(--amber)">${sum.replenishing}</span>
        </div>
        <p class="state-box-desc">Replacement warm-pool pods currently scheduling/initializing to restore target replica count.</p>
      </div>

      <div class="state-box slate">
        <div class="state-box-top">
          <span class="state-box-title">5. Provisioning (Cold)</span>
          <span class="state-box-count" style="color:#f472b6">${coldProvCount}</span>
        </div>
        <p class="state-box-desc">Unready cold-start sandboxes currently awaiting Pod scheduling and container readiness.</p>
      </div>
    `;

    // Bottleneck Diagnosis & Warm vs Cold Architecture Summary
    $("overviewArchitectureComparison").innerHTML = `
      <div style="display:flex;flex-direction:column;gap:10px;font-size:12.5px">
        <div class="state-box emerald">
          <strong>Root Cause #1 Fixed: Decoupled Provisioning vs. Execution Timeouts</strong>
          <p class="state-box-desc" style="margin-top:3px">
            Previously, a single 30s context governed both <code>CreateAndWait</code> and <code>sb.Run(go build)</code>, causing 50% failure at <code>C=10</code> when warm pool size was 2 and 8 tasks waited on cold pod creation. Provisioning now uses a dedicated <code>ReadyTimeout</code> (180s) while code compilation/execution receives a fresh <code>ExecTimeout</code> (30s).
          </p>
        </div>
        <div class="state-box indigo">
          <strong>Root Cause #2 Fixed: Shared Kubernetes Client (100 QPS / 200 Burst)</strong>
          <p class="state-box-desc" style="margin-top:3px">
            Previously, client-go defaulted to <code>5 QPS / 10 Burst</code>, throttling concurrent <code>SandboxClaim</code> watchers at <code>C &ge; 10</code>. Observatory shares a high-throughput <code>K8sHelper</code> configured at <code>100 QPS / 200 Burst</code>.
          </p>
        </div>
        <div class="state-box cyan">
          <strong>Root Cause #3 Fixed: Bounded Worker Pool + Warm Pool Scaling (5+ Replicas)</strong>
          <p class="state-box-desc" style="margin-top:3px">
            <code>RequestedAgents</code> (up to 100) is decoupled from <code>Concurrency</code> (1–50 workers), and <code>go-runtime-warmpool</code> vs <code>go-runtime-coldpool</code> allow true head-to-head Warm Pool vs Cold Start benchmarking.
          </p>
        </div>
      </div>
    `;

    // Recent Benchmark Runs Table
    const tbody = $("overviewRunsTbody");
    tbody.innerHTML = state.runs
      .slice(0, 8)
      .map((r) => {
        const rep = r.report;
        const succ = rep ? `${rep.success_rate_pct.toFixed(0)}% (${rep.successful_tasks}/${repReq(rep)})` : `${r.counters.succeeded}/${r.counters.requested}`;
        const provP50 = rep ? fmtMs(repProv(rep).p50_ms) : "—";
        const e2eP50 = rep ? fmtMs(repE2EAll(rep).p50_ms) : "—";
        return `
          <tr class="clickable-row" data-run-id="${esc(r.id)}">
            <td>
              <div class="mono" style="font-weight:700;color:var(--text-primary)">${esc(r.id)}</div>
              <div style="font-size:11.5px;color:var(--text-secondary)">${esc(r.title)}</div>
            </td>
            <td>${strategyBadge(r.strategy)}</td>
            <td class="mono">${r.requested_agents} tasks / C=${r.concurrency}</td>
            <td>${statusBadge(r.status)} <span class="mono" style="margin-left:4px">${succ}</span></td>
            <td class="mono">${provP50}</td>
            <td class="mono">${e2eP50}</td>
            <td><button type="button" class="btn btn-ghost btn-xs" data-inspect-run="${esc(r.id)}">Inspect</button></td>
          </tr>
        `;
      })
      .join("");
  }

  // VIEW 2: BENCHMARK LAB CAPACITY ADVISOR
  function renderLabAdvisor() {
    const cl = state.cluster;
    const warmIdle = (cl && cl.sandbox_summary && cl.sandbox_summary.warm_idle) || 0;
    const { requestedAgents, concurrency, strategy, warmPoolTarget, mode } = state.lab;
    const waves = Math.ceil(requestedAgents / Math.max(concurrency, 1));
    const effectiveWarm = Math.max(warmIdle, warmPoolTarget);

    let immediateWarm = 0;
    let coldOrReplenish = 0;
    if (strategy === "warm-pool") {
      immediateWarm = Math.min(requestedAgents, effectiveWarm);
      coldOrReplenish = Math.max(0, requestedAgents - immediateWarm);
    } else if (strategy === "cold-start") {
      immediateWarm = 0;
      coldOrReplenish = requestedAgents;
    } else {
      const warmHalf = Math.ceil(requestedAgents / 2);
      immediateWarm = Math.min(warmHalf, effectiveWarm);
      coldOrReplenish = requestedAgents - immediateWarm;
    }

    $("labCapacityAdvisor").innerHTML = `
      <div style="display:flex;flex-direction:column;gap:12px;font-size:12.5px">
        <div class="state-box emerald">
          <div class="state-box-top">
            <span class="state-box-title">Execution Plan Summary</span>
            <span class="tag tag-emerald">${waves} Wave${waves > 1 ? "s" : ""}</span>
          </div>
          <p class="state-box-desc">
            Executing <strong>${requestedAgents}</strong> total agent tasks across a bounded pool of <strong>${concurrency}</strong> concurrent workers in <code>${esc(mode)}</code> mode.
          </p>
        </div>

        <div class="state-box indigo">
          <div class="state-box-top">
            <span class="state-box-title">Expected Warm Pool Hits</span>
            <span class="mono" style="font-weight:700;color:#6ee7b7">${immediateWarm} tasks</span>
          </div>
          <p class="state-box-desc">
            Tasks that will immediately adopt a pre-warmed Pod from <code>go-runtime-warmpool</code> (~35–90ms claim latency).
          </p>
        </div>

        <div class="state-box cyan">
          <div class="state-box-top">
            <span class="state-box-title">Expected Cold / Replenished Claims</span>
            <span class="mono" style="font-weight:700;color:var(--cyan)">${coldOrReplenish} tasks</span>
          </div>
          <p class="state-box-desc">
            Tasks that will trigger fresh Pod creation or wait for warm-pool replenishment (~1.2s–4.5s on warmed node, longer if GKE Autopilot scales new nodes).
          </p>
        </div>
      </div>
    `;
  }

  // VIEW 3: LIVE RUN & STAGES
  function getSelectedRun() {
    if (state.activeRun && state.activeRun.id === state.selectedRunId) {
      return state.activeRun;
    }
    return state.runs.find((r) => r.id === state.selectedRunId) || state.activeRun || state.runs[0] || null;
  }

  function renderLiveRun() {
    const sel = $("liveRunSelector");
    const currentId = state.selectedRunId;
    sel.innerHTML = state.runs
      .map(
        (r) =>
          `<option value="${esc(r.id)}" ${r.id === currentId ? "selected" : ""}>[${esc(r.status.toUpperCase())}] ${esc(r.id)} — ${esc(r.title)}</option>`
      )
      .join("");

    const run = getSelectedRun();
    if (!run) {
      $("liveCountersGrid").innerHTML = `<p style="color:var(--text-secondary)">No benchmark run selected.</p>`;
      return;
    }

    const c = run.counters || {};
    const rep = run.report;
    $("liveRunHeaderMeta").innerHTML = `
      <div style="display:flex;align-items:center;gap:10px;flex-wrap:wrap">
        ${strategyBadge(run.strategy)}
        ${statusBadge(run.status)}
        <span class="tag tag-slate">Mode: ${esc(run.mode)}</span>
        <span class="tag tag-slate">Concurrency: ${run.concurrency}</span>
        <span class="tag tag-slate">Elapsed: ${((run.elapsed_ms || 0) / 1000).toFixed(2)}s</span>
        <span class="tag tag-emerald">Throughput: ${(run.throughput_tasks_per_sec || 0).toFixed(2)} tasks/s</span>
      </div>
    `;

    const tiles = [
      { label: "Requested", val: c.requested || 0, color: "var(--text-primary)" },
      { label: "Queued", val: c.queued || 0, color: "var(--text-secondary)" },
      { label: "Started", val: c.started || 0, color: "#a5b4fc" },
      { label: "Provisioning", val: c.provisioning || 0, color: "var(--cyan)" },
      { label: "Executing", val: c.executing || 0, color: "var(--indigo)" },
      { label: "Completed", val: c.completed || 0, color: "var(--text-primary)" },
      { label: "Succeeded", val: c.succeeded || 0, color: "var(--emerald)" },
      { label: "Failed", val: c.failed || 0, color: c.failed > 0 ? "var(--rose)" : "var(--text-muted)" },
      { label: "Warm Claimed", val: c.warm_claimed || 0, color: "#6ee7b7" },
      { label: "Cold Claimed", val: c.cold_claimed || 0, color: "#67e8f9" },
    ];

    $("liveCountersGrid").innerHTML = tiles
      .map(
        (t) => `
      <div class="counter-tile">
        <div class="counter-tile-label">${esc(t.label)}</div>
        <div class="counter-tile-val" style="color:${t.color}">${t.val}</div>
      </div>
    `
      )
      .join("");

    renderTimelineSVG(run);
    renderStageLatencySVG(run, rep);
    renderTasksTable(run);
  }

  function renderTimelineSVG(run) {
    const container = $("liveTimelineChart");
    const samples = run.timeline || [];
    if (samples.length === 0) {
      const rep = run.report;
      container.innerHTML = `
        <div style="padding:18px;text-align:center;color:var(--text-secondary)">
          <div style="font-weight:600;color:var(--text-primary);margin-bottom:6px">
            ${rep ? `Completed ${rep.successful_tasks}/${repReq(rep)} tasks in ${(repWall(rep) / 1000).toFixed(2)}s (Observed Max In-Flight: ${repPeak(rep)})` : "Waiting for 1-second timeline samples..."}
          </div>
          <div style="font-size:12px">
            Warm Tasks: <strong>${rep ? rep.warm_tasks : run.counters.warm_claimed}</strong> • Cold Tasks: <strong>${rep ? rep.cold_tasks : run.counters.cold_claimed}</strong>
          </div>
        </div>
      `;
      return;
    }

    const w = 640;
    const h = 210;
    const padL = 40;
    const padR = 16;
    const padT = 16;
    const padB = 28;
    const plotW = w - padL - padR;
    const plotH = h - padT - padB;

    const maxY = Math.max(
      run.requested_agents || 10,
      ...samples.map((s) => Math.max(s.completed || 0, (s.provisioning || 0) + (s.executing || 0), s.warm_idle || 0))
    );

    const xFor = (i) => padL + (samples.length <= 1 ? plotW / 2 : (i / (samples.length - 1)) * plotW);
    const yFor = (v) => padT + plotH - (Math.min(v, maxY) / Math.max(maxY, 1)) * plotH;

    const poly = (getter, stroke) => {
      const pts = samples.map((s, i) => `${xFor(i).toFixed(1)},${yFor(getter(s)).toFixed(1)}`).join(" ");
      return `<polyline fill="none" stroke="${stroke}" stroke-width="2.2" points="${pts}" />`;
    };

    container.innerHTML = `
      <svg viewBox="0 0 ${w} ${h}" width="100%" height="215" role="img" aria-label="1-Second Concurrency Timeline">
        <line x1="${padL}" y1="${padT}" x2="${padL}" y2="${padT + plotH}" stroke="#334155" />
        <line x1="${padL}" y1="${padT + plotH}" x2="${padL + plotW}" y2="${padT + plotH}" stroke="#334155" />
        <text x="${padL - 6}" y="${padT + 8}" fill="#94a3b8" font-size="10" text-anchor="end">${maxY}</text>
        <text x="${padL - 6}" y="${padT + plotH}" fill="#94a3b8" font-size="10" text-anchor="end">0</text>
        ${poly((s) => s.completed || 0, "#10b981")}
        ${poly((s) => s.executing || 0, "#6366f1")}
        ${poly((s) => s.provisioning || 0, "#06b6d4")}
        ${poly((s) => s.warm_idle || 0, "#f59e0b")}
      </svg>
      <div style="display:flex;gap:14px;justify-content:center;font-size:11.5px;color:var(--text-secondary)">
        <span><strong style="color:#10b981">&bull;</strong> Completed Tasks</span>
        <span><strong style="color:#6366f1">&bull;</strong> Executing</span>
        <span><strong style="color:#06b6d4">&bull;</strong> Provisioning</span>
        <span><strong style="color:#f59e0b">&bull;</strong> Warm Pool Idle</span>
      </div>
    `;
  }

  function renderStageLatencySVG(run, rep) {
    const container = $("liveStageLatencyChart");
    if (!rep) {
      container.innerHTML = `<div style="text-align:center;color:var(--text-secondary);padding:24px">Stage latency percentiles are computed as tasks complete...</div>`;
      return;
    }

    const stages = [
      { name: "Queue Wait", stats: repQueue(rep), color: "#94a3b8" },
      { name: "Warm Claim (Ready Pool)", stats: repWarmProv(rep), color: "#10b981" },
      { name: "Cold Provision (Pod Init)", stats: repColdProv(rep), color: "#06b6d4" },
      { name: "All Claims (Combined)", stats: repProv(rep), color: "#818cf8" },
      { name: "Go Compile & Run", stats: repExec(rep), color: "#6366f1" },
      { name: "Claim Cleanup", stats: repClean(rep), color: "#f59e0b" },
      { name: "Total End-to-End (Success)", stats: repE2ESucc(rep), color: "#34d399" },
    ].filter((s) => s.stats && s.stats.count > 0);

    const maxMs = Math.max(100, ...stages.map((s) => s.stats.p99_ms || s.stats.max_ms || 100));

    container.innerHTML = `
      <div style="display:flex;flex-direction:column;gap:8px">
        ${stages
          .map((st) => {
            const p50W = Math.min(100, Math.max(2, (st.stats.p50_ms / maxMs) * 100)).toFixed(1);
            const p95W = Math.min(100, Math.max(2, (st.stats.p95_ms / maxMs) * 100)).toFixed(1);
            return `
              <div style="display:grid;grid-template-columns:175px 1fr 225px;align-items:center;gap:10px;font-size:12px">
                <div>
                  <strong style="color:var(--text-primary)">${esc(st.name)}</strong>
                  <span class="mono" style="color:var(--text-muted);font-size:11px"> (n=${st.stats.count})</span>
                </div>
                <div style="height:12px;background:var(--bg-elevated);border-radius:4px;position:relative;overflow:hidden">
                  <div style="position:absolute;left:0;top:0;bottom:0;width:${p95W}%;background:${st.color};opacity:0.32"></div>
                  <div style="position:absolute;left:0;top:0;bottom:0;width:${p50W}%;background:${st.color}"></div>
                </div>
                <div class="mono" style="text-align:right;font-size:11.5px">
                  p50: <strong>${fmtMs(st.stats.p50_ms)}</strong> • p95: ${fmtMs(st.stats.p95_ms)} • p99: ${fmtMs(st.stats.p99_ms)}
                </div>
              </div>
            `;
          })
          .join("")}
      </div>
    `;
  }

  function renderTasksTable(run) {
    const statusFilter = $("taskStatusFilter").value;
    const launchFilter = $("taskLaunchFilter").value;
    const tasks = (run.tasks || []).filter((t) => {
      if (statusFilter === "running" && t.final_status !== "provisioning" && t.final_status !== "executing") return false;
      if (statusFilter === "queued" && t.final_status !== "queued") return false;
      if (statusFilter === "success" && t.final_status !== "success") return false;
      if (
        statusFilter === "failed" &&
        ["queued", "provisioning", "executing", "success"].includes(t.final_status)
      ) {
        return false;
      }
      if (launchFilter !== "all" && t.launch_type !== launchFilter) return false;
      return true;
    });

    $("liveTasksTbody").innerHTML = tasks
      .map(
        (t) => `
      <tr class="clickable-row" data-task-idx="${t.task_index}">
        <td class="mono" style="font-weight:700">${esc(t.task_id)}</td>
        <td>${statusBadge(t.final_status)}</td>
        <td>${launchBadge(t.launch_type)}</td>
        <td class="mono">${esc(t.sandbox_name || t.claim_name || "—")}</td>
        <td class="mono" style="font-size:11.5px;color:var(--text-secondary)">
          ${esc(t.pod_name || "—")}${t.node_name ? `<br/><span style="color:var(--text-muted)">${esc(t.node_name)}</span>` : ""}
        </td>
        <td class="mono">${fmtMs(t.queue_wait_duration_ms)}</td>
        <td class="mono" style="font-weight:600;color:${t.launch_type === "warm" ? "#6ee7b7" : "#67e8f9"}">${fmtMs(t.provisioning_duration_ms)}</td>
        <td class="mono">${fmtMs(t.code_execution_duration_ms ?? t.sandbox_exec_duration_ms)}</td>
        <td class="mono">${fmtMs(t.cleanup_duration_ms)}</td>
        <td class="mono" style="font-weight:700">${fmtMs(t.end_to_end_duration_ms)}</td>
        <td>
          <button type="button" class="btn btn-secondary btn-xs" data-open-task="${t.task_index}">12-Stage Trace</button>
        </td>
      </tr>
    `
      )
      .join("");
  }

  // VIEW 4: SANDBOX EXPLORER
  function renderSandboxExplorer() {
    const cl = state.cluster;
    if (!cl) return;

    const poolsHtml = (cl.warm_pools || [])
      .map(
        (wp) => `
      <div class="kpi-card">
        <div class="kpi-head">
          <span>SandboxWarmPool</span>
          <span class="tag ${wp.pool_role === "warm-pool" ? "tag-emerald" : "tag-cyan"}">${esc((wp.pool_role || "").toUpperCase())}</span>
        </div>
        <div class="kpi-value">${esc(wp.name)}</div>
        <div class="kpi-sub">
          <span>Ready: <strong>${wp.ready} / ${wp.desired}</strong></span>
          <span>•</span>
          <span>Template: <code>${esc(wp.template_name || wp.template_ref || "go-runtime-template")}</code></span>
        </div>
      </div>
    `
      )
      .join("");

    const tmplHtml = (cl.templates || [])
      .map(
        (tm) => `
      <div class="kpi-card">
        <div class="kpi-head">
          <span>SandboxTemplate</span>
          <span class="tag tag-indigo">${esc(tm.cpu_request)} / ${esc(tm.memory_request)}</span>
        </div>
        <div class="kpi-value">${esc(tm.name)}</div>
        <div class="kpi-sub">
          <span>Limits: <code>${esc(tm.cpu_limit)} / ${esc(tm.memory_limit)}</code></span>
          <span>•</span>
          <span>NonRoot + Seccomp</span>
        </div>
      </div>
    `
      )
      .join("");

    $("explorerPoolsAndTemplates").innerHTML = poolsHtml + tmplHtml;

    const stateFilter = $("explorerStateFilter").value;
    const launchFilter = $("explorerLaunchFilter").value;
    const query = ($("explorerSearchInput").value || "").trim().toLowerCase();

    const sandboxes = (cl.sandboxes || []).filter((sb) => {
      if (stateFilter !== "all" && sb.lifecycle_state !== stateFilter) return false;
      if (launchFilter !== "all") {
        if (launchFilter === "warm" && sb.launch_type !== "warm" && sb.launch_type !== "pool") return false;
        if (launchFilter === "cold" && sb.launch_type !== "cold") return false;
      }
      if (query) {
        const hay = `${sb.name} ${sb.claim_name || ""} ${sb.pod_name || ""} ${sb.node_name || ""} ${sb.task_id || ""} ${sb.run_id || ""}`.toLowerCase();
        if (!hay.includes(query)) return false;
      }
      return true;
    });

    $("explorerSandboxesTbody").innerHTML = sandboxes
      .map((sb) => {
        const ageSec = Math.max(0, Math.round(sb.age_sec ?? (Date.now() - new Date(sb.created_at).getTime()) / 1000));
        const ageStr = ageSec < 60 ? `${ageSec}s` : `${Math.floor(ageSec / 60)}m ${ageSec % 60}s`;
        return `
        <tr class="clickable-row" data-sb-name="${esc(sb.name)}">
          <td class="mono" style="font-weight:700">${esc(sb.name)}</td>
          <td>${lifecycleStateBadge(sb.lifecycle_state)}</td>
          <td>${launchBadge(sb.launch_type)}</td>
          <td class="mono">${esc(sb.claim_name || "— (unclaimed warm pod)")}</td>
          <td class="mono">${esc(sb.pod_name || sb.name)}</td>
          <td class="mono">${esc(sb.pod_phase || "—")} ${sb.pod_ip ? `<span style="color:var(--text-muted)">(${esc(sb.pod_ip)})</span>` : ""}</td>
          <td class="mono" style="font-size:11.5px;color:var(--text-secondary)">${esc(sb.node_name || "—")}</td>
          <td class="mono">${sb.task_id ? `<span class="tag tag-indigo">${esc(sb.task_id)}</span>` : `<span style="color:var(--text-muted)">pool</span>`}</td>
          <td class="mono">${ageStr}</td>
          <td><button type="button" class="btn btn-secondary btn-xs" data-open-sb="${esc(sb.name)}">Inspect K8s</button></td>
        </tr>
      `;
      })
      .join("");
  }

  // VIEW 5: HISTORY & COMPARISON
  function renderHistoryAndComparison() {
    const leftSel = $("compareLeftSelect");
    const rightSel = $("compareRightSelect");

    const optsHtml = (selectedId) =>
      state.runs
        .map(
          (r) =>
            `<option value="${esc(r.id)}" ${r.id === selectedId ? "selected" : ""}>${esc(r.id)} — ${esc(r.title)} (${r.strategy}, C=${r.concurrency})</option>`
        )
        .join("");

    leftSel.innerHTML = optsHtml(state.compareLeftId);
    rightSel.innerHTML = optsHtml(state.compareRightId);

    const left = state.runs.find((r) => r.id === state.compareLeftId);
    const right = state.runs.find((r) => r.id === state.compareRightId);

    if (left && right && left.report && right.report) {
      const lr = left.report;
      const rr = right.report;
      const lProv = repProv(lr);
      const rProv = repProv(rr);
      const lExec = repExec(lr);
      const rExec = repExec(rr);
      const lClean = repClean(lr);
      const rClean = repClean(rr);
      const lE2E = repE2EAll(lr);
      const rE2E = repE2EAll(rr);

      const succDelta = (rr.success_rate_pct - lr.success_rate_pct).toFixed(1);
      const provSpeedup =
        lProv.p50_ms > 0 && rProv.p50_ms > 0 ? (lProv.p50_ms / rProv.p50_ms).toFixed(2) : "—";
      const e2eSpeedup =
        lE2E.p50_ms > 0 && rE2E.p50_ms > 0 ? (lE2E.p50_ms / rE2E.p50_ms).toFixed(2) : "—";

      $("comparisonSummaryContainer").innerHTML = `
        <div class="kpi-grid-4" style="margin-bottom:14px">
          <div class="kpi-card">
            <div class="kpi-head"><span>Success Rate Delta</span></div>
            <div class="kpi-value" style="color:${Number(succDelta) >= 0 ? "var(--emerald)" : "var(--rose)"}">
              ${Number(succDelta) >= 0 ? `+${succDelta}%` : `${succDelta}%`}
            </div>
            <div class="kpi-sub">Run A: ${lr.success_rate_pct.toFixed(1)}% &rarr; Run B: ${rr.success_rate_pct.toFixed(1)}%</div>
          </div>

          <div class="kpi-card">
            <div class="kpi-head"><span>Claim / Provisioning p50 Speedup</span></div>
            <div class="kpi-value" style="color:var(--emerald)">${provSpeedup}x</div>
            <div class="kpi-sub">Run A: ${fmtMs(lProv.p50_ms)} vs Run B: ${fmtMs(rProv.p50_ms)}</div>
          </div>

          <div class="kpi-card">
            <div class="kpi-head"><span>End-to-End p50 Speedup</span></div>
            <div class="kpi-value" style="color:var(--cyan)">${e2eSpeedup}x</div>
            <div class="kpi-sub">Run A: ${fmtMs(lE2E.p50_ms)} vs Run B: ${fmtMs(rE2E.p50_ms)}</div>
          </div>

          <div class="kpi-card">
            <div class="kpi-head"><span>Warm vs. Cold Allocation Split</span></div>
            <div class="kpi-value">${rr.warm_tasks}W / ${rr.cold_tasks}C</div>
            <div class="kpi-sub">Run A: ${lr.warm_tasks}W / ${lr.cold_tasks}C • Run B: ${rr.warm_tasks}W / ${rr.cold_tasks}C</div>
          </div>
        </div>

        <div class="table-wrap">
          <table class="data-table compact">
            <thead>
              <tr>
                <th>Metric / Lifecycle Stage</th>
                <th>Run A (${esc(left.id)}) p50 / p95 / p99</th>
                <th>Run B (${esc(right.id)}) p50 / p95 / p99</th>
                <th>Sample Note</th>
              </tr>
            </thead>
            <tbody>
              <tr>
                <td><strong>Sandbox Claim / Provisioning</strong></td>
                <td class="mono">${fmtMs(lProv.p50_ms)} / ${fmtMs(lProv.p95_ms)} / ${fmtMs(lProv.p99_ms)}</td>
                <td class="mono" style="color:var(--emerald);font-weight:700">${fmtMs(rProv.p50_ms)} / ${fmtMs(rProv.p95_ms)} / ${fmtMs(rProv.p99_ms)}</td>
                <td style="font-size:11.5px;color:var(--text-secondary)">${esc(rProv.sample_size_note || `n=${rProv.count || 0} samples`)}</td>
              </tr>
              <tr>
                <td><strong>Go Compile &amp; Execution (sb.Write+sb.Run)</strong></td>
                <td class="mono">${fmtMs(lExec.p50_ms)} / ${fmtMs(lExec.p95_ms)} / ${fmtMs(lExec.p99_ms)}</td>
                <td class="mono">${fmtMs(rExec.p50_ms)} / ${fmtMs(rExec.p95_ms)} / ${fmtMs(rExec.p99_ms)}</td>
                <td style="font-size:11.5px;color:var(--text-secondary)">${esc(rExec.sample_size_note || `n=${rExec.count || 0} samples`)}</td>
              </tr>
              <tr>
                <td><strong>SandboxClaim Cleanup</strong></td>
                <td class="mono">${fmtMs(lClean.p50_ms)} / ${fmtMs(lClean.p95_ms)} / ${fmtMs(lClean.p99_ms)}</td>
                <td class="mono">${fmtMs(rClean.p50_ms)} / ${fmtMs(rClean.p95_ms)} / ${fmtMs(rClean.p99_ms)}</td>
                <td style="font-size:11.5px;color:var(--text-secondary)">${esc(rClean.sample_size_note || `n=${rClean.count || 0} samples`)}</td>
              </tr>
              <tr>
                <td><strong>End-to-End Task Completion (All)</strong></td>
                <td class="mono">${fmtMs(lE2E.p50_ms)} / ${fmtMs(lE2E.p95_ms)} / ${fmtMs(lE2E.p99_ms)}</td>
                <td class="mono" style="color:var(--cyan);font-weight:700">${fmtMs(rE2E.p50_ms)} / ${fmtMs(rE2E.p95_ms)} / ${fmtMs(rE2E.p99_ms)}</td>
                <td style="font-size:11.5px;color:var(--text-secondary)">${esc(rE2E.sample_size_note || `n=${rE2E.count || 0} samples`)}</td>
              </tr>
            </tbody>
          </table>
        </div>
      `;
    }

    $("historyRunsTbody").innerHTML = state.runs
      .map((r) => {
        const rep = r.report;
        const prov = repProv(rep);
        const e2e = repE2EAll(rep);
        return `
        <tr>
          <td class="mono" style="font-weight:700">${esc(r.id)}</td>
          <td>${esc(r.title)}</td>
          <td>${strategyBadge(r.strategy)}</td>
          <td class="mono">${esc(r.mode)}</td>
          <td class="mono">${r.requested_agents} / C=${r.concurrency}</td>
          <td class="mono">${rep ? `${rep.success_rate_pct.toFixed(1)}% (${rep.successful_tasks}/${repReq(rep)})` : statusBadge(r.status)}</td>
          <td class="mono">${rep ? `${rep.warm_tasks}W / ${rep.cold_tasks}C` : `${r.counters.warm_claimed}W / ${r.counters.cold_claimed}C`}</td>
          <td class="mono">${rep ? `${fmtMs(prov.p50_ms)} / ${fmtMs(prov.p95_ms)}` : "—"}</td>
          <td class="mono">${rep ? `${fmtMs(e2e.p50_ms)} / ${fmtMs(e2e.p95_ms)} / ${fmtMs(e2e.p99_ms)}` : "—"}</td>
          <td class="mono">${(r.throughput_tasks_per_sec || 0).toFixed(2)}/s</td>
          <td>
            <div style="display:flex;gap:5px">
              <button type="button" class="btn btn-secondary btn-xs" data-inspect-run="${esc(r.id)}">Details</button>
              <button type="button" class="btn btn-ghost btn-xs" data-set-left="${esc(r.id)}">Set A</button>
              <button type="button" class="btn btn-ghost btn-xs" data-set-right="${esc(r.id)}">Set B</button>
            </div>
          </td>
        </tr>
      `;
      })
      .join("");
  }

  // VIEW 6: EVENTS & OBSERVABILITY
  function renderObservability() {
    $("obsBenchmarkEvents").innerHTML =
      state.benchmarkEvents.length === 0
        ? `<div style="color:var(--text-secondary);padding:12px">No benchmark events recorded yet in this session.</div>`
        : state.benchmarkEvents
            .slice(0, 40)
            .map(
              (ev) => `
          <div class="event-item">
            <div>
              <span class="tag ${ev.level === "error" ? "tag-rose" : ev.level === "warn" ? "tag-amber" : ev.level === "success" ? "tag-emerald" : "tag-indigo"}">${esc((ev.phase || ev.level || "info").toUpperCase())}</span>
              <span style="margin-left:8px">${esc(ev.message)}</span>
            </div>
            <span class="mono" style="color:var(--text-muted);white-space:nowrap">${fmtShortTime(ev.timestamp)}</span>
          </div>
        `
            )
            .join("");

    $("obsK8sEvents").innerHTML =
      state.k8sEvents.length === 0
        ? `<div style="color:var(--text-secondary);padding:12px">No recent Kubernetes events in namespace.</div>`
        : state.k8sEvents
            .slice(0, 40)
            .map(
              (ev) => `
          <div class="event-item">
            <div>
              <span class="tag ${ev.type === "Warning" ? "tag-amber" : "tag-slate"}">${esc(ev.object_kind)}/${esc(ev.object_name)}</span>
              <strong style="margin-left:6px;color:var(--text-primary)">${esc(ev.reason)}</strong>:
              <span style="color:var(--text-secondary)">${esc(ev.message)}</span>
            </div>
            <span class="mono" style="color:var(--text-muted);white-space:nowrap">${fmtShortTime(ev.timestamp)}</span>
          </div>
        `
            )
            .join("");

    const ns = (state.cluster && state.cluster.namespace) || "agent-sandbox";
    const proj = (state.cluster && state.cluster.project_id) || "";
    const projQuery = proj ? `?project=${encodeURIComponent(proj)}` : "";
    const cmds = [
      { label: "Inspect Warm Pools, Sandboxes, Claims & Pods", cmd: `kubectl -n ${ns} get sandboxwarmpool,sandboxtemplate,sandbox,sandboxclaim,pod -o wide` },
      { label: "Watch Live Sandbox Claims During Benchmark", cmd: `kubectl -n ${ns} get sandboxclaim,sandbox,pod -w` },
      { label: "Filter Sandboxes by Benchmark Run Label", cmd: `kubectl -n ${ns} get sandboxclaim,sandbox -l observatory.adk.dev/strategy` },
      { label: "Stream Sandbox Router Structured Logs", cmd: `kubectl -n ${ns} logs -l app.kubernetes.io/name=sandbox-router --tail=50 -f` },
      { label: "Run CLI Smoke Benchmark (5 Agents Warm vs Cold)", cmd: `make benchmark-smoke` },
    ];

    $("obsKubectlCommands").innerHTML = cmds
      .map(
        (c) => `
      <div class="cli-cmd-box">
        <div>
          <div style="font-size:11.5px;color:var(--text-secondary);margin-bottom:2px">${esc(c.label)}</div>
          <code>${esc(c.cmd)}</code>
        </div>
        <button type="button" class="btn btn-ghost btn-xs" data-copy-cmd="${esc(c.cmd)}">Copy</button>
      </div>
    `
      )
      .join("");

    $("obsMonitoringLinks").innerHTML = `
      <div style="display:flex;gap:10px;flex-wrap:wrap;margin-bottom:8px">
        <a class="btn btn-secondary btn-xs" href="https://console.cloud.google.com/monitoring/dashboards${projQuery}" target="_blank" rel="noopener">
          Open Google Cloud Monitoring Dashboard &nearr;
        </a>
        <a class="btn btn-ghost btn-xs" href="https://console.cloud.google.com/logs/query${projQuery}" target="_blank" rel="noopener">
          Open Cloud Logging Explorer &nearr;
        </a>
        <a class="btn btn-ghost btn-xs" href="/metrics" target="_blank" rel="noopener">
          Raw /metrics Endpoint &nearr;
        </a>
      </div>
    `;
  }

  async function scrapePrometheusMetrics() {
    try {
      const res = await fetch("/metrics");
      if (!res.ok) return;
      const text = await res.text();
      const relevant = text
        .split("\n")
        .filter((line) => line.startsWith("adk_sandbox_") || line.startsWith("# HELP adk_sandbox_"))
        .join("\n");
      $("obsPrometheusPreview").textContent = relevant || text.slice(0, 2000);
    } catch (e) {
      $("obsPrometheusPreview").textContent = `Failed to scrape /metrics: ${e}`;
    }
  }

  // DRAWER 1: 12-STAGE LIFECYCLE TASK INSPECTOR
  function openTaskDrawer(taskIndex) {
    const run = getSelectedRun();
    if (!run) return;
    const t = (run.tasks || []).find((x) => x.task_index === Number(taskIndex));
    if (!t) return;

    $("drawerBadge").className = `tag ${t.final_status === "success" ? "tag-emerald" : "tag-rose"}`;
    $("drawerBadge").textContent = `TASK ${t.task_id} • ${(t.launch_type || "unknown").toUpperCase()}`;
    $("drawerTitle").textContent = `${t.sandbox_name || t.claim_name || t.task_id}`;
    $("drawerSubtitle").textContent = `Run ${run.id} • Strategy: ${t.strategy} • Pod: ${t.pod_name || "—"} • Node: ${t.node_name || "—"}`;

    const execMs = t.code_execution_duration_ms ?? t.sandbox_exec_duration_ms;
    const stages = [
      { idx: "01", name: "Benchmark Request Accepted", ts: t.accepted_at, delta: "" },
      { idx: "02", name: "Agent Task Queued", ts: t.queued_at, delta: t.queue_wait_duration_ms ? `Queue wait: ${fmtMs(t.queue_wait_duration_ms)}` : "0 ms" },
      { idx: "03", name: "Worker Dequeued Task", ts: t.started_at, delta: "" },
      { idx: "04", name: "SandboxClaim API Requested", ts: t.claim_requested_at, delta: "" },
      { idx: "05", name: "K8s SandboxClaim Created", ts: t.claim_created_at, delta: "" },
      { idx: "06", name: "Backing Pod Scheduled", ts: t.pod_scheduled_at, delta: t.node_name ? `Node: ${t.node_name}` : "" },
      { idx: "07", name: "Container Runtime Initialized", ts: t.container_ready_at, delta: t.pod_ip ? `Pod IP: ${t.pod_ip}` : "" },
      { idx: "08", name: "Sandbox CR Ready=True", ts: t.sandbox_ready_at, delta: t.launch_type === "warm" ? "Pre-warmed in pool" : "Cold pod ready" },
      { idx: "09", name: "Claim Fulfilled & Allocated", ts: t.claim_fulfilled_at || t.claim_ready_at, delta: `Claim latency: ${fmtMs(t.provisioning_duration_ms)}` },
      { idx: "10", name: "Go Source Write & Compile Start", ts: t.exec_started_at, delta: "" },
      { idx: "11", name: "Hello-World Binary Completed", ts: t.exec_completed_at, delta: `Exec latency: ${fmtMs(execMs)}` },
      { idx: "12", name: "Claim Deleted & Recorded", ts: t.cleanup_completed_at || t.completed_at, delta: `Cleanup: ${fmtMs(t.cleanup_duration_ms)} • Total: ${fmtMs(t.end_to_end_duration_ms)}` },
    ];

    $("drawerBody").innerHTML = `
      <div>
        <h3 style="font-size:13px;margin-bottom:8px;color:var(--text-secondary);text-transform:uppercase">12-Stage Lifecycle Timestamp Waterfall</h3>
        <div class="waterfall-list">
          ${stages
            .map(
              (s) => `
            <div class="waterfall-row">
              <span class="waterfall-idx">${s.idx}</span>
              <strong>${esc(s.name)}</strong>
              <span class="mono" style="color:var(--emerald);font-size:11.5px">${esc(s.delta || "")}</span>
              <span class="waterfall-ts">${fmtShortTime(s.ts)}</span>
            </div>
          `
            )
            .join("")}
        </div>
      </div>

      ${
        t.failure_reason
          ? `<div class="state-box" style="border-left-color:var(--rose)">
              <strong style="color:var(--rose)">Failure Reason (${esc(t.error_category || t.final_status)})</strong>
              <p class="mono" style="margin-top:4px">${esc(t.failure_reason)}</p>
            </div>`
          : ""
      }

      <div>
        <h3 style="font-size:13px;margin-bottom:6px;color:var(--text-secondary);text-transform:uppercase">Sandbox Execution Output (Exit Code: ${t.exit_code})</h3>
        <pre class="code-block">${esc(t.stdout || "(empty stdout)")}${t.stderr ? `\n--- STDERR ---\n${esc(t.stderr)}` : ""}</pre>
      </div>

      <div>
        <h3 style="font-size:13px;margin-bottom:6px;color:var(--text-secondary);text-transform:uppercase">Executed Go Source Code (main.go)</h3>
        <pre class="code-block">${esc(t.generated_source || t.generated_code || "// Deterministic Go benchmark program")}</pre>
      </div>
    `;

    const dialog = $("detailDrawer");
    if (!dialog.open) dialog.showModal();
  }

  // DRAWER 2: KUBERNETES SANDBOX / CLAIM / POD INSPECTOR
  async function openSandboxDrawer(name) {
    try {
      const res = await fetch(`/api/v1/sandboxes/${encodeURIComponent(name)}`);
      if (!res.ok) return;
      const d = await res.json();

      $("drawerBadge").className = "tag tag-indigo";
      $("drawerBadge").textContent = d.resource_kind || "K8S RESOURCE";
      $("drawerTitle").textContent = d.name;
      $("drawerSubtitle").textContent = `Namespace: ${d.namespace}`;

      const sb = d.sandbox;
      const pod = d.pod;

      $("drawerBody").innerHTML = `
        ${
          sb
            ? `
          <div class="state-box emerald">
            <div class="state-box-top">
              <strong>Sandbox CR (<code>sandboxes.agents.x-k8s.io/v1beta1</code>)</strong>
              ${lifecycleStateBadge(sb.lifecycle_state)}
            </div>
            <div class="mono" style="margin-top:6px;font-size:12px;display:grid;grid-template-columns:1fr 1fr;gap:6px">
              <div>Origin: <strong>${esc(sb.launch_type)}</strong></div>
              <div>Ready: <strong>${sb.ready}</strong> (${esc(sb.status_label || "—")})</div>
              <div>Claim: <strong>${esc(sb.claim_name || "unclaimed")}</strong></div>
              <div>WarmPool Owner: <strong>${esc(sb.warm_pool_name || "—")}</strong></div>
              <div>Pod: <strong>${esc(sb.pod_name || "—")}</strong> (${esc(sb.pod_ip || "—")})</div>
              <div>Node: <strong>${esc(sb.node_name || "—")}</strong></div>
            </div>
          </div>
        `
            : ""
        }

        ${
          pod
            ? `
          <div>
            <h3 style="font-size:13px;margin-bottom:6px;color:var(--text-secondary);text-transform:uppercase">Backing Pod Timestamps &amp; Labels</h3>
            <pre class="code-block">Created:    ${fmtTime(pod.created_at)}\nScheduled:  ${fmtTime(pod.pod_scheduled_at)}\nReady:      ${fmtTime(pod.container_ready_at)}\nRestarts:   ${pod.restarts}\nLabels:     ${JSON.stringify(pod.labels || {}, null, 2)}</pre>
          </div>
        `
            : ""
        }

        <div>
          <h3 style="font-size:13px;margin-bottom:6px;color:var(--text-secondary);text-transform:uppercase">Direct kubectl Inspection Commands</h3>
          <div class="cli-command-list">
            ${(d.kubectl_commands || [])
              .map(
                (cmd) => `
              <div class="cli-cmd-box">
                <code>${esc(cmd)}</code>
                <button type="button" class="btn btn-ghost btn-xs" data-copy-cmd="${esc(cmd)}">Copy</button>
              </div>
            `
              )
              .join("")}
          </div>
        </div>

        <div>
          <h3 style="font-size:13px;margin-bottom:6px;color:var(--text-secondary);text-transform:uppercase">Correlated Kubernetes Events</h3>
          <div class="event-feed">
            ${
              (d.events || []).length === 0
                ? `<div style="color:var(--text-secondary)">No recent events for this object.</div>`
                : d.events
                    .map(
                      (ev) => `
                  <div class="event-item">
                    <div><strong>${esc(ev.reason)}</strong>: ${esc(ev.message)}</div>
                    <span class="mono">${fmtShortTime(ev.timestamp)}</span>
                  </div>
                `
                    )
                    .join("")
            }
          </div>
        </div>
      `;

      const dialog = $("detailDrawer");
      if (!dialog.open) dialog.showModal();
    } catch (e) {
      console.error("Failed to inspect sandbox:", e);
    }
  }

  function renderAll() {
    renderHeader();
    if (state.currentView === "overview") renderOverview();
    if (state.currentView === "lab") renderLabAdvisor();
    if (state.currentView === "live") renderLiveRun();
    if (state.currentView === "explorer") renderSandboxExplorer();
    if (state.currentView === "history") renderHistoryAndComparison();
    if (state.currentView === "observability") renderObservability();
  }

  // Event Listeners Wiring
  function bindEvents() {
    document.querySelectorAll(".nav-tab").forEach((btn) => {
      btn.addEventListener("click", () => switchView(btn.dataset.view));
    });

    $("btnHeaderLaunchLab").addEventListener("click", () => switchView("lab"));
    $("btnOverviewNewRun").addEventListener("click", () => switchView("lab"));
    $("btnOverviewGoCompare").addEventListener("click", () => switchView("history"));
    $("btnBannerInspect").addEventListener("click", () => {
      if (state.activeRun) state.selectedRunId = state.activeRun.id;
      switchView("live");
    });

    $("btnRefreshCluster").addEventListener("click", async () => {
      const res = await fetch("/api/v1/cluster/overview?refresh=true");
      if (res.ok) {
        state.cluster = await res.json();
        renderAll();
      }
    });

    $("btnQuickWarmScale").addEventListener("click", async () => {
      const replicas = Number($("quickWarmScaleInput").value);
      const res = await fetch("/api/v1/warmpool/scale", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ pool_name: "go-runtime-warmpool", replicas }),
      });
      if (res.ok) {
        const d = await res.json();
        if (d.cluster) state.cluster = d.cluster;
        renderAll();
      }
    });

    // Benchmark Lab controls
    document.querySelectorAll("#agentCountPresets .preset-btn").forEach((btn) => {
      btn.addEventListener("click", () => {
        document.querySelectorAll("#agentCountPresets .preset-btn").forEach((b) => b.classList.remove("active"));
        btn.classList.add("active");
        const count = Number(btn.dataset.agents);
        state.lab.requestedAgents = count;
        const suggestedC = Math.min(count, 25);
        state.lab.concurrency = suggestedC;
        $("labConcurrencySlider").value = String(suggestedC);
        $("labConcurrencyInput").value = String(suggestedC);
        renderLabAdvisor();
      });
    });

    document.querySelectorAll("#strategyCards .strategy-card").forEach((card) => {
      card.addEventListener("click", () => {
        document.querySelectorAll("#strategyCards .strategy-card").forEach((c) => c.classList.remove("selected"));
        card.classList.add("selected");
        const strat = card.dataset.strategy;
        card.querySelector('input[type="radio"]').checked = true;
        state.lab.strategy = strat;
        renderLabAdvisor();
      });
    });

    const syncConcurrency = (val) => {
      const n = Math.max(1, Math.min(50, Number(val) || 1));
      state.lab.concurrency = n;
      $("labConcurrencySlider").value = String(n);
      $("labConcurrencyInput").value = String(n);
      renderLabAdvisor();
    };
    $("labConcurrencySlider").addEventListener("input", (e) => syncConcurrency(e.target.value));
    $("labConcurrencyInput").addEventListener("change", (e) => syncConcurrency(e.target.value));

    const syncWarmPool = (val) => {
      const n = Math.max(0, Math.min(25, Number(val) || 0));
      state.lab.warmPoolTarget = n;
      $("labWarmPoolSlider").value = String(n);
      $("labWarmPoolInput").value = String(n);
      renderLabAdvisor();
    };
    $("labWarmPoolSlider").addEventListener("input", (e) => syncWarmPool(e.target.value));
    $("labWarmPoolInput").addEventListener("change", (e) => syncWarmPool(e.target.value));

    $("labModeSelect").addEventListener("change", (e) => {
      state.lab.mode = e.target.value;
      renderLabAdvisor();
    });

    // Quick Scenario Presets
    document.querySelectorAll(".quick-scenario-btn").forEach((btn) => {
      btn.addEventListener("click", () => {
        const p = btn.dataset.preset;
        if (p === "smoke-warm") applyLabPreset(5, "warm-pool", 5, 5, "Warm Pool Instant Claim (5 Agents)");
        if (p === "smoke-cold") applyLabPreset(5, "cold-start", 5, 5, "Pure Cold Start Baseline (5 Agents)");
        if (p === "mixed-10") applyLabPreset(10, "mixed", 10, 5, "Head-to-Head Mixed 50/50 (10 Agents)");
        if (p === "burst-25") applyLabPreset(25, "warm-pool", 10, 5, "Warm Pool Depletion & Replenishment (25 Agents)");
        if (p === "scale-100") applyLabPreset(100, "warm-pool", 25, 10, "100-Agent High-Scale Benchmark (C=25)");
      });
    });

    $("benchmarkForm").addEventListener("submit", async (e) => {
      e.preventDefault();
      const errBox = $("labFormError");
      errBox.classList.add("hidden");

      const payload = {
        title: $("labTitleInput").value.trim(),
        requested_agents: state.lab.requestedAgents,
        concurrency: Number($("labConcurrencyInput").value),
        strategy: state.lab.strategy,
        mode: $("labModeSelect").value,
        warm_pool_target: Number($("labWarmPoolInput").value),
        ready_timeout_sec: Number($("labReadyTimeout").value),
        exec_timeout_sec: Number($("labExecTimeout").value),
        stagger_ms: Number($("labStaggerInput").value),
      };

      const res = await fetch("/api/v1/benchmarks", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(payload),
      });
      const data = await res.json();
      if (!res.ok) {
        errBox.textContent = data.error || "Failed to start benchmark";
        errBox.classList.remove("hidden");
        return;
      }
      state.activeRun = data;
      state.selectedRunId = data.id;
      upsertRunInList(data);
      switchView("live");
    });

    const cancelActive = async () => {
      if (!state.activeRun) return;
      await fetch(`/api/v1/benchmarks/${encodeURIComponent(state.activeRun.id)}/cancel`, { method: "POST" });
    };
    $("btnBannerCancel").addEventListener("click", cancelActive);
    $("btnLabCancelBenchmark").addEventListener("click", cancelActive);

    // Live Run & Explorer filters
    $("liveRunSelector").addEventListener("change", (e) => {
      state.selectedRunId = e.target.value;
      renderLiveRun();
    });
    $("taskStatusFilter").addEventListener("change", () => renderLiveRun());
    $("taskLaunchFilter").addEventListener("change", () => renderLiveRun());

    $("explorerStateFilter").addEventListener("change", () => renderSandboxExplorer());
    $("explorerLaunchFilter").addEventListener("change", () => renderSandboxExplorer());
    $("explorerSearchInput").addEventListener("input", () => renderSandboxExplorer());

    $("compareLeftSelect").addEventListener("change", (e) => {
      state.compareLeftId = e.target.value;
      renderHistoryAndComparison();
    });
    $("compareRightSelect").addEventListener("change", (e) => {
      state.compareRightId = e.target.value;
      renderHistoryAndComparison();
    });

    $("btnRefreshMetrics").addEventListener("click", scrapePrometheusMetrics);

    // Delegated click handlers for tables & copy buttons
    document.body.addEventListener("click", (e) => {
      const inspectRunBtn = e.target.closest("[data-inspect-run]");
      if (inspectRunBtn) {
        state.selectedRunId = inspectRunBtn.dataset.inspectRun;
        switchView("live");
        return;
      }
      const runRow = e.target.closest("tr[data-run-id]");
      if (runRow) {
        state.selectedRunId = runRow.dataset.runId;
        switchView("live");
        return;
      }
      const taskRow = e.target.closest("[data-open-task], tr[data-task-idx]");
      if (taskRow) {
        const idx = taskRow.dataset.openTask || taskRow.dataset.taskIdx;
        openTaskDrawer(idx);
        return;
      }
      const sbRow = e.target.closest("[data-open-sb], tr[data-sb-name]");
      if (sbRow) {
        const name = sbRow.dataset.openSb || sbRow.dataset.sbName;
        openSandboxDrawer(name);
        return;
      }
      const setLeft = e.target.closest("[data-set-left]");
      if (setLeft) {
        state.compareLeftId = setLeft.dataset.setLeft;
        renderHistoryAndComparison();
        return;
      }
      const setRight = e.target.closest("[data-set-right]");
      if (setRight) {
        state.compareRightId = setRight.dataset.setRight;
        renderHistoryAndComparison();
        return;
      }
      const copyBtn = e.target.closest("[data-copy-cmd]");
      if (copyBtn) {
        navigator.clipboard.writeText(copyBtn.dataset.copyCmd || "").then(() => {
          const orig = copyBtn.textContent;
          copyBtn.textContent = "Copied!";
          setTimeout(() => {
            copyBtn.textContent = orig;
          }, 1200);
        });
      }
    });
  }

  function applyLabPreset(agents, strategy, concurrency, warmPool, title) {
    state.lab.requestedAgents = agents;
    document.querySelectorAll("#agentCountPresets .preset-btn").forEach((b) => {
      b.classList.toggle("active", Number(b.dataset.agents) === agents);
    });
    state.lab.strategy = strategy;
    document.querySelectorAll("#strategyCards .strategy-card").forEach((c) => {
      const match = c.dataset.strategy === strategy;
      c.classList.toggle("selected", match);
      c.querySelector('input[type="radio"]').checked = match;
    });
    state.lab.concurrency = concurrency;
    $("labConcurrencySlider").value = String(concurrency);
    $("labConcurrencyInput").value = String(concurrency);
    state.lab.warmPoolTarget = warmPool;
    $("labWarmPoolSlider").value = String(warmPool);
    $("labWarmPoolInput").value = String(warmPool);
    $("labTitleInput").value = title;
    renderLabAdvisor();
  }

  document.addEventListener("DOMContentLoaded", () => {
    initDialogLightDismiss();
    bindEvents();
    fetchInitialData();
    connectSSE();
  });
})();
