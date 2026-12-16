// Memlane 首装引导原型 v2（2026-12-11）
// 理念：先给建议、只问一个必须你决定的问题（项目授权），然后让你亲眼看到「说一句 → 记住 → 换个 Agent 也知道」。
// 流程：① 准备（本机扫描，零下载）→ ② 确认（一屏建议设置 → 一次应用）→ ③ 试一下（实时首条记忆 + 跨 Agent 召回）→ 主界面（开始清单 + 情境提示）
(() => {
  const $ = (s, el = document) => el.querySelector(s);
  const $$ = (s, el = document) => [...el.querySelectorAll(s)];
  const root = document.documentElement;
  const ICON_DIR = "../../../app/settings/agent_icons/";
  const BRAND = "../../../app/brand_icons/sidebar_brand.png";

  const svg = (d, sw = 1.8) => `<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="${sw}" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">${d}</svg>`;
  const I = {
    check: svg('<path d="M5 12.5l4.5 4.5L19 7.5"/>', 3),
    x: svg('<path d="M6 6l12 12M18 6L6 18"/>', 2.6),
    close: svg('<path d="M7 7l10 10M17 7L7 17"/>', 2),
    bang: svg('<path d="M12 6v8M12 18h.01"/>', 3),
    chev: svg('<path d="M9 6l6 6-6 6"/>', 2.2),
    refresh: svg('<path d="M20 11a8 8 0 10-2.3 5.7M20 4v7h-7"/>', 2),
    copy: svg('<rect x="9" y="9" width="11" height="11" rx="2"/><path d="M5 15V5a1 1 0 011-1h10"/>', 2),
    help: svg('<circle cx="12" cy="12" r="9"/><path d="M9.5 9.5a2.5 2.5 0 114 2c-.9.6-1.5 1.1-1.5 2.2M12 17h.01"/>', 2),
    capture: svg('<path d="M4 5h16v11H8l-4 4V5z"/><path d="M8 9.5h8M8 12.5h5"/>'),
    spark: svg('<path d="M12 3l1.8 5.2L19 10l-5.2 1.8L12 17l-1.8-5.2L5 10l5.2-1.8L12 3z"/>'),
    recall: svg('<path d="M3 12a9 9 0 109-9 9.7 9.7 0 00-6.7 2.8L3 8"/><path d="M3 3v5h5M12 7v5l3 2"/>'),
    clock: svg('<circle cx="12" cy="12" r="8.5"/><path d="M12 7.5V12l3 2"/>'),
    terminal: svg('<rect x="3" y="4" width="18" height="16" rx="2"/><path d="M7 9l3 3-3 3M13 15h4"/>'),
    api: svg('<path d="M8 7l-4.5 5L8 17M16 7l4.5 5L16 17M13.5 5l-3 14"/>'),
    engine: svg('<ellipse cx="12" cy="6" rx="7" ry="2.5"/><path d="M5 6v12c0 1.4 3.1 2.5 7 2.5s7-1.1 7-2.5V6M5 12c0 1.4 3.1 2.5 7 2.5s7-1.1 7-2.5"/>'),
    folder: svg('<path d="M3 6.5a1.5 1.5 0 011.5-1.5h4.6l2 2h8.4A1.5 1.5 0 0121 8.5v9a1.5 1.5 0 01-1.5 1.5h-15A1.5 1.5 0 013 17.5v-11z"/>'),
    folderPlus: svg('<path d="M3 6.5a1.5 1.5 0 011.5-1.5h4.6l2 2h8.4A1.5 1.5 0 0121 8.5v9a1.5 1.5 0 01-1.5 1.5h-15A1.5 1.5 0 013 17.5v-11z"/><path d="M12 10.5v5M9.5 13h5"/>'),
    plus: svg('<path d="M12 5v14M5 12h14"/>', 2),
    lock: svg('<rect x="5" y="10.5" width="14" height="9.5" rx="2"/><path d="M8.5 10.5V8a3.5 3.5 0 017 0v2.5"/>'),
    shield: svg('<path d="M12 3l7 3v5.5c0 4.4-3 8-7 9.5-4-1.5-7-5.1-7-9.5V6l7-3z"/><path d="M9 12l2 2 4-4"/>'),
    download: svg('<path d="M12 4v11M7 10l5 5 5-5M5 20h14"/>'),
    doc: svg('<path d="M14 3H6a1 1 0 00-1 1v16a1 1 0 001 1h12a1 1 0 001-1V8l-5-5z"/><path d="M14 3v5h5M8.5 13h7M8.5 16.5h5"/>'),
    home: svg('<path d="M4 10.5L12 4l8 6.5V19a1 1 0 01-1 1h-4.5v-5.5h-5V20H5a1 1 0 01-1-1v-8.5z"/>'),
    globe: svg('<circle cx="12" cy="12" r="8.5"/><path d="M3.5 12h17M12 3.5c2.5 2.6 3.5 5.4 3.5 8.5s-1 5.9-3.5 8.5c-2.5-2.6-3.5-5.4-3.5-8.5s1-5.9 3.5-8.5z"/>'),
    user: svg('<circle cx="12" cy="8.5" r="3.8"/><path d="M4.5 20c1.2-3.6 4-5.5 7.5-5.5s6.3 1.9 7.5 5.5"/>'),
    gear: svg('<circle cx="12" cy="12" r="3"/><path d="M12 2.5v3M12 18.5v3M2.5 12h3M18.5 12h3M5.3 5.3l2.1 2.1M16.6 16.6l2.1 2.1M5.3 18.7l2.1-2.1M16.6 7.4l2.1-2.1"/>'),
    search: svg('<circle cx="11" cy="11" r="6.5"/><path d="M20 20l-4.2-4.2"/>', 2),
  };

  const STAGES = ["scan", "review", "apply", "try", "app"];
  const PHASES = [{ id: "scan", label: "准备" }, { id: "review", label: "确认" }, { id: "try", label: "试一下" }];
  const SKILL_PATH = "~/.agents/skills/memlane-recall/SKILL.md";
  const BACKUP_DIR = "~/.memlane/library-native/backups/";
  const SAMPLE = "记住：预览服务统一用 4317 端口启动。";
  const RECALL_Q = "预览服务应该用哪个端口启动？";

  // 公测支持的 5 个编码 Agent（与 app/settings/connections_state.go isBetaSupportedAgentKind 一致）
  const AGENTS = [
    { id: "codex", name: "Codex", cliName: "Codex CLI", ver: "0.172.0", icon: "codex-color.svg", detected: true, cli: true,
      model: "gpt-5.1-codex", models: ["gpt-5.1-codex", "gpt-5.1-codex-mini", "gpt-5.1"], efforts: true,
      files: ["~/.codex/hooks.json", "~/.codex/config.toml"], get: { cmd: "npm i -g @openai/codex" } },
    { id: "trae_ide", name: "TRAE CN", ver: "3.4.24", icon: "trae.svg", detected: true, cli: false, restart: true,
      files: ["~/.trae-cn/hooks.json"], get: { url: "trae.cn", label: "下载" } },
    { id: "traex", name: "TRAE CLI", cliName: "TRAE CLI", ver: "1.2.0", icon: "trae.svg", detected: true, cli: true, legacy: true,
      model: "doubao-seed-code", models: ["doubao-seed-code", "kimi-k2", "deepseek-v3.2"], efforts: false,
      files: ["~/.trae/cli/hooks.json", "~/.trae/traecli.toml"], get: { cmd: "curl -fsSL https://lf-cdn.trae.com.cn/obj/trae-com-cn/pkg/cli/install.sh | bash" } },
    { id: "pi", name: "pi", cliName: "pi CLI", ver: "0.84.1", icon: "pi.svg", detected: true, cli: true,
      model: "anthropic/claude-sonnet-4.5", models: ["anthropic/claude-sonnet-4.5", "anthropic/claude-haiku-4.5", "openai/gpt-5.1"], efforts: true,
      files: ["~/.pi/agent/extensions/memlane/index.ts"], get: { cmd: "npm i -g @mariozechner/pi-coding-agent" } },
    { id: "antigravity", name: "Antigravity", cliName: "Antigravity CLI（agy）", ver: "", icon: "antigravity.svg", detected: false, cli: true,
      model: "gemini-3-pro", models: ["gemini-3-pro", "gemini-3-flash"], efforts: true,
      files: ["~/.gemini/config/hooks.json", "~/.gemini/config/mcp_config.json"], get: { url: "antigravity.google", label: "获取" } },
  ];
  const PROVIDERS = {
    "OpenAI": { base: "https://api.openai.com/v1", model: "gpt-4.1-mini" },
    "Anthropic": { base: "https://api.anthropic.com", model: "claude-sonnet-4-5" },
    "Gemini": { base: "https://generativelanguage.googleapis.com/v1beta", model: "gemini-2.5-flash" },
    "OpenAI 兼容": { base: "", model: "" },
    "Ollama": { base: "http://127.0.0.1:11434", model: "qwen2.5:14b" },
  };
  const EFFORTS = ["跟随默认", "低", "中", "高"];
  // 本机 Agent 近期对话 / 历史中出现过的项目（对齐 app/project_create.go discoveredWorkspaces）
  const DISCOVERED = [
    { id: "memlane", name: "memlane", path: "~/work/memlane", agent: "codex", src: "近期对话", when: "2 小时前", histSess: 316, histQA: 956 },
    { id: "api-gateway", name: "api-gateway", path: "~/work/api-gateway", agent: "trae_ide", src: "近期对话", when: "昨天", histSess: 128, histQA: 410 },
    { id: "design-system", name: "design-system", path: "~/work/design-system", agent: "pi", src: "本机历史", when: "3 天前", histSess: 64, histQA: 192 },
  ];
  const PICK_POOL = ["~/work/side-notes", "~/code/infra-terraform", "~/work/mobile-app", "~/work/data-pipeline"];
  const ORDER = ["waiting", "session", "captured", "queued", "processing", "publishing", "ready", "recalled"];

  const P = { theme: "light", engine: "ready", hosts: "some", cli: "yes", verify: "pass", discover: "some", history: "off", progress: "waiting", reduce: false };
  let S, timers = [], playTimer = null, histTimer = null, lastKey = null, seen = new Set();
  // 只在元素第一次出现时播放入场动效：整页重绘不会让已出现的勾、事件、卡片反复弹跳
  const fx = k => seen.has(k) ? "" : (seen.add(k), " fx");

  function fresh() {
    return {
      stage: "scan", engine: "idle", scanned: 0,
      agentsOn: new Set(), projects: [], projOn: new Set(), fresh: null, over: false, picks: 0,
      historyOn: P.history === "on", historyJob: null,
      proc: { mode: null, cli: null, cfg: {}, api: { provider: "OpenAI", ...PROVIDERS.OpenAI, key: "", temp: "", maxTok: "" } },
      apply: null,
      applied: { agents: new Set(), projects: new Set(), historyProjects: new Set(), proc: null, skill: false },
      tryAgent: null, view: "overview", coach: -1, guideHidden: false, starterHidden: false, sheet: null,
    };
  }

  /* ---------- 工具 ---------- */
  function later(fn, ms) { const t = setTimeout(fn, P.reduce ? Math.min(ms, 80) : ms); timers.push(t); return t; }
  function clearTimers() { timers.forEach(clearTimeout); timers = []; }
  const esc = s => String(s ?? "").replace(/[&<>"]/g, c => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;" }[c]));
  const A = id => AGENTS.find(a => a.id === id);
  const img = (file, size = 20) => `<img src="${ICON_DIR}${file}" width="${size}" height="${size}" alt="" />`;
  const detected = () => P.hosts === "none" ? [] : AGENTS.filter(a => a.detected);
  const clis = () => P.cli === "none" ? [] : detected().filter(a => a.cli);
  const appliedAgents = () => AGENTS.filter(a => S.applied.agents.has(a.id));
  const appliedProjects = () => S.projects.filter(p => S.applied.projects.has(p.id));
  const cfgOf = id => S.proc.cfg[id] || (S.proc.cfg[id] = { model: "", effort: "跟随默认" });
  function procLabel(proc = S.proc) {
    if (proc.mode === "agent" && proc.cli) { const a = A(proc.cli), c = proc.cfg[a.id] || {}; return `${a.cliName} · ${c.model || a.model}`; }
    if (proc.mode === "provider") return `${proc.api.provider} · ${proc.api.model || "未填写模型"}`;
    return "";
  }
  const procSig = () => S.proc.mode ? JSON.stringify([S.proc.mode, S.proc.cli, S.proc.cfg[S.proc.cli], S.proc.mode === "provider" ? S.proc.api : null]) : "";
  const historyTargets = () => S.projects.filter(p => (S.projOn.has(p.id) || S.applied.projects.has(p.id)) && !S.applied.historyProjects.has(p.id));
  const pending = () => {
    const hTargets = S.historyOn ? historyTargets() : [];
    return {
      agents: detected().filter(a => S.agentsOn.has(a.id) && !S.applied.agents.has(a.id)),
      projects: S.projects.filter(p => S.projOn.has(p.id) && !S.applied.projects.has(p.id)),
      history: hTargets,
      proc: !!S.proc.mode && (!S.applied.proc || S.applied.proc.sig !== procSig()),
    };
  };
  const hasPending = () => { const p = pending(); return p.agents.length || p.projects.length || p.history.length || p.proc; };
  function startHistoryJob(projectIDs, instant = false) {
    clearInterval(histTimer);
    const list = S.projects.filter(p => projectIDs.includes(p.id));
    projectIDs.forEach(id => S.applied.historyProjects.add(id));
    S.historyOn = false;
    const totalSessions = list.reduce((n, p) => n + (p.histSess || 180), 0) || 316;
    const totalQA = list.reduce((n, p) => n + (p.histQA || 520), 0) || 956;
    if (instant) {
      S.historyJob = { status: "done", doneSessions: totalSessions, totalSessions, doneQA: totalQA, totalQA, hidden: false };
      return;
    }
    const initSess = Math.min(totalSessions, Math.max(12, Math.round(totalSessions * 0.08)));
    S.historyJob = {
      status: "running",
      doneSessions: initSess,
      totalSessions,
      doneQA: Math.round(totalQA * (initSess / totalSessions)),
      totalQA,
      hidden: false,
    };
    histTimer = setInterval(() => {
      const j = S.historyJob;
      if (!j || j.status !== "running") { clearInterval(histTimer); return; }
      const step = Math.max(18, Math.round(j.totalSessions * 0.14));
      j.doneSessions = Math.min(j.totalSessions, j.doneSessions + step);
      j.doneQA = Math.round(j.totalQA * (j.doneSessions / j.totalSessions));
      if (j.doneSessions >= j.totalSessions) {
        j.status = "done";
        clearInterval(histTimer);
      }
      const apIt = S.apply?.items.find(x => x.kind === "history");
      if (apIt) {
        apIt.st = j.status === "done" ? "ok" : "bg";
        apIt.note = historyApplyNote(j);
      }
      if (["apply", "app"].includes(S.stage)) render();
    }, P.reduce ? 600 : 1200);
  }
  function historyApplyNote(j = S.historyJob) {
    if (!j) return "已在守护进程后台启动异步归档";
    if (j.status === "done") return `已归档 ${j.totalSessions} 个会话 · ${j.totalQA} 条问答（支持 ⌘K 搜索）`;
    return `已归档 ${j.doneSessions} / ${j.totalSessions} 个会话 · 约需几分钟，无需在此等待`;
  }
  const pIdx = () => ORDER.indexOf(P.progress);
  const tryAgent = () => appliedAgents().find(a => a.id === S.tryAgent) || appliedAgents()[0] || null;
  const recallAgent = () => { const t = tryAgent(); return appliedAgents().find(a => a !== t && a.id !== "trae_ide") || appliedAgents().find(a => a !== t) || t; };
  const firstProject = () => appliedProjects()[0] || null;
  const starter = () => [
    { id: "agents", label: "连接编码 Agent", done: S.applied.agents.size > 0, go: "review" },
    { id: "projects", label: "加入项目", done: S.applied.projects.size > 0, go: "review" },
    { id: "proc", label: "设置记忆提炼", done: !!S.applied.proc, go: "review" },
    { id: "first", label: "跑通第一条记忆", done: pIdx() >= 6, go: "try" },
  ];

  function toast(msg, ok = true) {
    const el = $("#obToast");
    el.innerHTML = `${ok ? I.check : ""}<span>${esc(msg)}</span>`;
    el.classList.add("show");
    clearTimeout(toast.t);
    toast.t = setTimeout(() => el.classList.remove("show"), 2200);
  }
  function copyText(text, msg) {
    try { navigator.clipboard?.writeText(text).catch(() => {}); } catch { /* 原型：复制失败不影响演示 */ }
    toast(msg);
  }

  /* ---------- ① 准备：本机扫描（真实状态驱动逐行出现） ---------- */
  function bootEngine() {
    S.engine = "starting"; S.scanned = 0; render();
    later(() => {
      if (P.engine === "starting") return;
      if (P.engine === "fail") { S.engine = "fail"; render(); return; }
      S.engine = "ready"; S.scanned = 1; render();
      const step = () => {
        S.scanned++;
        if (S.scanned >= 4) applyDefaults();
        render();
        if (S.scanned < 4) later(step, 420);
      };
      later(step, 420);
    }, 1100);
  }
  function applyDefaults() {
    detected().forEach(a => S.agentsOn.add(a.id));
    if (!S.proc.mode) {
      const c = clis()[0];
      if (c) Object.assign(S.proc, { mode: "agent", cli: c.id });
    }
  }
  function seedProjects() { S.projects = P.discover === "none" ? [] : DISCOVERED.map(p => ({ ...p })); }

  /* ---------- 导航 ---------- */
  function go(stage) {
    if (!STAGES.includes(stage)) return;
    S.stage = stage;
        S.sheet = null;
    render();
  }

  /* ---------- 顶栏 ---------- */
  function renderBar() {
    const bar = $("#obBar");
    const cur = S.stage === "apply" ? "review" : S.stage;
    const idx = PHASES.findIndex(p => p.id === cur);
    bar.className = "ob-bar" + (S.stage === "scan" ? "" : " has-line");
    const busy = S.apply?.running;
    bar.innerHTML = `
      <div class="ob-bar-left"><div class="traffic" aria-hidden="true"><i></i><i></i><i></i></div>
        <div class="brand"><img src="${BRAND}" alt="" />Memlane</div></div>
      <nav class="phases${S.stage === "scan" ? " is-hidden" : ""}" aria-label="设置进度">
        ${PHASES.map((p, i) => {
          const on = i === idx, done = i < idx || (p.id === "try" && pIdx() >= 6);
          const link = !on && p.id !== "scan" && !busy && (p.id === "review" || S.applied.agents.size || S.applied.projects.size);
          return `${i ? '<span class="phase-sep"></span>' : ""}<button class="phase${on ? " is-on" : ""}${done && !on ? " is-done" : ""}${link ? " is-link" : ""}" ${link ? `data-go="${p.id}"` : 'tabindex="-1"'} aria-current="${on ? "step" : "false"}"><i></i>${p.label}</button>`;
        }).join("")}
      </nav>
      <div class="ob-bar-right"><button class="btn btn--ghost btn--sm" id="btnHelp" aria-haspopup="menu">${I.help}遇到问题</button></div>`;
  }

  /* ---------- 页面：① 准备 ---------- */
  function pageScan() {
    const n = detected().length, np = S.projects.length, nc = clis().length;
    const row = (k, ic, label, valFn) => {
      const shown = S.scanned >= k;
      let st, val;
      if (k === 1 && S.engine === "fail") { st = `<span class="st fail${fx("scanf")}">${I.x}</span>`; val = `<span class="val fail">启动失败</span>`; }
      else if (shown) { st = `<span class="st ok${fx("scan" + k)}">${I.check}</span>`; val = valFn().replace("class=\"val\"", `class="val${fx("scanv" + k)}"`); }
      else if (S.engine === "fail") { st = `<span class="st wait"></span>`; val = `<span class="val dim">等待引擎</span>`; }
      else if (S.scanned === k - 1 || (k === 1 && S.engine === "starting")) { st = `<span class="st"><span class="spinner"></span></span>`; val = `<span class="val dim">检测中…</span>`; }
      else { st = `<span class="st wait"></span>`; val = `<span class="val dim">—</span>`; }
      return `<div class="gr" style="--i:${k}">${st}<div class="gr-ic tile">${ic}</div><div class="gr-main"><div class="gr-title">${label}</div></div>${val}</div>`;
    };
    const done = S.scanned >= 4;
    return `<div class="col narrow center"><div class="hello">
      <img class="mascot" src="${BRAND}" alt="Memlane 海獭" />
      <h1 class="h1">换个 Agent，接着做。</h1>
      <p class="lead">Memlane 为你的每个项目积累记忆。<br/>无论下次用哪个编码 Agent，都能接着上次的进度。</p>
      <div class="scan"><div class="group stg">
        ${row(1, I.engine, "本地记忆引擎", () => `<span class="val">内嵌 SQLite · 已启动</span>`)}
        ${row(2, I.terminal, "编码 Agent", () => n ? `<span class="val"><span class="icon-stack">${detected().map(a => img(a.icon, 16)).join("")}</span>${n} 个</span>` : `<span class="val">未检测到</span>`)}
        ${row(3, I.folder, "对话里出现过的项目", () => `<span class="val">${np ? `${np} 个` : "暂无"}</span>`)}
        ${row(4, I.spark, "可用于提炼的本机 CLI", () => `<span class="val">${nc ? clis().map(a => a.cliName).join("、") : "未检测到，可改用模型 API"}</span>`)}
      </div></div>
      ${S.engine === "fail" ? `<div class="group" style="width:100%;margin-top:var(--s3);text-align:left;background:var(--danger-soft);border-color:transparent">
        <div class="gr"><div class="gr-main"><div class="gr-title" style="color:var(--danger)">本地记忆服务未能启动</div>
          <div class="gr-desc danger" style="color:var(--text-2)">本机回环端口 <span class="mono">127.0.0.1:47811</span> 被其他进程占用。重试会自动改用空闲端口，不会影响已有数据。</div></div>
          <div class="gr-ctrl"><button class="btn btn--sm" data-act="copyDiag">${I.copy}复制诊断</button><button class="btn btn--sm btn--primary" data-act="retryEngine">${I.refresh}重试</button></div></div></div>` : ""}
      <div class="hello-cta">
        ${S.engine === "fail" ? "" : `<button class="btn btn--primary btn--lg" data-act="toReview" ${done ? "" : "disabled"}>${done ? "查看建议设置" : "正在检查这台 Mac…"} <span class="kbd">↵</span></button>`}
        <button class="btn btn--ghost btn--sm" data-act="defer">稍后设置，先进入 Memlane</button>
      </div>
      <span class="local-note">${I.lock}全程在本机完成，不需要下载任何组件</span>
    </div></div>`;
  }

  /* ---------- 页面：② 确认（一屏建议设置） ---------- */
  function pageReview() {
    const det = detected();
    const miss = AGENTS.filter(a => !det.includes(a));
    const on = S.projects.filter(p => S.projOn.has(p.id) || S.applied.projects.has(p.id)).length;
    const anyApplied = S.applied.agents.size || S.applied.projects.size || S.applied.proc;
    const projRow = (p, i) => {
      const ap = S.applied.projects.has(p.id), chk = S.projOn.has(p.id);
      const a = p.agent ? A(p.agent) : null;
      return `<div class="gr${ap ? "" : " is-click"}${S.fresh === p.id ? " is-new" : ""}" style="--i:${i}" ${ap ? "" : `data-proj="${p.id}" tabindex="0"`} role="checkbox" aria-checked="${ap || chk}">
        ${ap ? `<span class="st ok">${I.check}</span>` : `<span class="check${chk ? " on" : ""}">${I.check}</span>`}
        <div class="gr-ic${a ? "" : " tile"}">${a ? img(a.icon) : I.folder}</div>
        <div class="gr-main"><div class="gr-title">${esc(p.name)}<span class="ver">${esc(p.path)}</span></div>
          <div class="gr-desc">${a ? `${esc(a.name)} ${p.src}<span class="sep">·</span>${p.when}` : "手动添加"}</div></div>
        <div class="gr-ctrl">${ap ? `<span class="gr-state">已加入</span>` : ""}</div></div>`;
    };
    const agentRow = (a, i) => {
      const ap = S.applied.agents.has(a.id), onA = S.agentsOn.has(a.id);
      const desc = ap ? (a.restart ? `<div class="gr-desc warn">已连接 · 重启 TRAE CN 后生效</div>` : `<div class="gr-desc">已连接 · 新会话起生效</div>`)
        : a.legacy ? `<div class="gr-desc">将同时修复旧版 Hooks 条目</div>`
        : a.restart ? `<div class="gr-desc">连接后需重启一次 TRAE CN</div>`
        : `<div class="gr-desc">自动采集 · 按需召回${a.cli ? " · 也可用于提炼" : ""}</div>`;
      return `<div class="gr${ap ? "" : " is-click"}" style="--i:${i}" ${ap ? "" : `data-agent="${a.id}" tabindex="0"`} role="switch" aria-checked="${ap || onA}">
        <div class="gr-ic">${img(a.icon)}</div>
        <div class="gr-main"><div class="gr-title">${esc(a.name)}<span class="ver">${esc(a.ver)}</span></div>${desc}</div>
        <div class="gr-ctrl">${ap ? `<span class="st ok">${I.check}</span>` : `<span class="switch${onA ? " on" : ""}"></span>`}</div></div>`;
    };
    const missRow = (a, i) => `<div class="gr is-dim" style="--i:${i}"><div class="gr-ic">${img(a.icon)}</div>
      <div class="gr-main"><div class="gr-title">${esc(a.name)}</div><div class="gr-desc">未安装</div></div>
      <div class="gr-ctrl">${a.get.cmd ? `<button class="btn btn--sm" data-act="copy" data-text="${esc(a.get.cmd)}" data-msg="已复制 ${esc(a.name)} 安装命令">${I.copy}安装命令</button>` : `<button class="btn btn--sm" data-act="toast" data-text="已在浏览器打开 ${esc(a.get.url)}">${a.get.label}</button>`}</div></div>`;
    const p = S.proc;
    const procApplied = S.applied.proc && S.applied.proc.sig === procSig();
    let procRow;
    if (p.mode === "agent") {
      const a = A(p.cli), c = cfgOf(a.id);
      procRow = `<div class="gr tall proc-row"><div class="gr-ic">${img(a.icon)}</div>
        <div class="gr-main"><div class="gr-title">${esc(a.cliName)}<span class="ver">${esc(c.model || a.model)}</span></div>
          <div class="gr-desc">复用已登录账号，无需 API Key<span class="sep">·</span>${c.model ? "为提炼单独选择" : "跟随 CLI 设置"}${a.efforts && c.effort !== "跟随默认" ? `<span class="sep">·</span>思考强度 ${c.effort}` : ""}</div></div>
        <div class="gr-ctrl">${procApplied ? `<span class="gr-state"><span class="dot ok"></span>已启用</span>` : ""}<button class="btn btn--sm" data-act="procSheet">更改…</button></div></div>`;
    } else if (p.mode === "provider") {
      procRow = `<div class="gr tall proc-row"><div class="gr-ic tile">${I.api}</div>
        <div class="gr-main"><div class="gr-title">${esc(p.api.provider)}<span class="ver">${esc(p.api.model)}</span></div>
          <div class="gr-desc">直接调用模型 API<span class="sep">·</span><span class="mono">${esc(hostOf(p.api.base))}</span></div></div>
        <div class="gr-ctrl">${procApplied ? `<span class="gr-state"><span class="dot ok"></span>已启用</span>` : ""}<button class="btn btn--sm" data-act="procSheet">更改…</button></div></div>`;
    } else {
      procRow = `<div class="gr tall proc-row"><div class="gr-ic tile">${I.spark}</div>
        <div class="gr-main"><div class="gr-title">还没有选择提炼模型</div><div class="gr-desc">可接入 OpenAI、Anthropic、Gemini、兼容接口或本机 Ollama；不设置也会先保存原始记录</div></div>
        <div class="gr-ctrl"><button class="btn btn--sm" data-act="procSheet">选择…</button></div></div>`;
    }
    const over = S.over;
    const hTargets = historyTargets();
    const hJobRunning = S.historyJob?.status === "running";
    let histRow;
    if (!on) {
      histRow = `<div class="gr is-dim is-click" data-act="toggleHistory" style="--i:${S.projects.length + 2}">
        <div class="gr-ic tile">${I.clock}</div>
        <div class="gr-main"><div class="gr-title">同时导入本机已有的历史对话<span class="badge">默认关闭</span></div>
          <div class="gr-desc">先勾选要加入的项目 · 会话较多时约需几分钟，也可进入后在项目「管理」中按需导入</div></div>
        <div class="gr-ctrl"><span class="switch"></span></div></div>`;
    } else if (!hTargets.length && S.historyJob) {
      histRow = `<div class="gr" style="--i:${S.projects.length + 2}">
        <div class="gr-ic tile">${I.clock}</div>
        <div class="gr-main"><div class="gr-title">本机历史对话导入</div>
          <div class="gr-desc">${esc(historyApplyNote())}</div></div>
        <div class="gr-ctrl">${hJobRunning ? `<span class="badge badge--accent"><span class="spinner" style="width:10px;height:10px;border-width:1.5px"></span>后台运行中</span>` : `<span class="gr-state"><span class="dot ok"></span>已归档</span>`}</div></div>`;
    } else {
      histRow = `<div class="entry" style="--i:${S.projects.length + 2}">
        <div class="gr is-click" data-act="toggleHistory" tabindex="0" role="switch" aria-checked="${S.historyOn}">
          <div class="gr-ic tile">${I.clock}</div>
          <div class="gr-main"><div class="gr-title">同时导入所选项目的本机历史对话<span class="badge${S.historyOn ? " badge--warn" : ""}">${S.historyOn ? "约需几分钟 · 后台导入" : "默认关闭"}</span></div>
            <div class="gr-desc">归档 Codex、TRAE CLI、Claude Code、pi、Antigravity 已有会话供全文搜索，不消耗模型额度</div></div>
          <div class="gr-ctrl"><span class="switch${S.historyOn ? " on" : ""}"></span></div></div>
        ${S.historyOn ? `<div class="hist-warn${fx("hist-warn")}" role="note">${I.clock}<div><b>历史会话较多时约需几分钟，将在后台导入</b>仅在本地归档会话原文并建立全文索引，不调用大模型。点「应用」后交给守护进程在后台处理，不会阻塞向导；也可保持关闭，稍后在项目「管理」中按需导入。</div></div>` : ""}</div>`;
    }
    return `<div class="col">
      <h1 class="h1">${anyApplied ? "检查或补齐设置" : "确认一下，就可以开始"}</h1>
      <p class="lead">已经按这台 Mac 的情况填好建议。<b>只有项目需要你亲自勾选</b>——Memlane 不会读取你没选的目录。</p>

      <section class="sec"><div class="sec-head"><span class="t">项目</span><span class="d">${on ? `已选 <b>${on}</b> 个` : "选择要让 Memlane 记住的项目"}</span></div>
        <div class="group stg">
          ${S.projects.length ? S.projects.map(projRow).join("") : `<div class="gr"><div class="gr-ic tile">${I.folder}</div><div class="gr-main"><div class="gr-title">对话记录里还没有出现过项目</div><div class="gr-desc">选择一个本机文件夹开始</div></div></div>`}
          <div class="gr gr-drop${over ? " is-over" : ""}" id="dropRow" style="--i:${S.projects.length + 1}"><div class="gr-ic">${over ? I.download : I.folderPlus}</div>
            <div class="gr-main"><div class="gr-title">${over ? "松开以添加文件夹" : "添加其他文件夹"}</div><div class="gr-desc">${over ? "一次一个，加入后可在项目「管理」中改名" : "或把文件夹拖到这里"}</div></div>
            <div class="gr-ctrl"><button class="btn btn--sm" data-act="pickFolder">选择…</button></div></div>
          ${histRow}
        </div>
        <p class="note">${I.lock}<span>加入后，已连接的 Agent 默认可读写该项目的记忆；随时可在项目「管理」中改为只读或关闭。</span></p></section>

      <section class="sec"><div class="sec-head"><span class="t">编码 Agent</span><span class="d">${det.length ? "写入内置 Hooks 与 memlane-recall Skill，原配置自动备份" : "没有检测到已安装的 Agent，安装后回来重新检测"}</span>
        ${det.length ? `<button class="link" data-act="filesSheet">查看将写入的文件${I.chev}</button>` : `<button class="link" data-act="redetect">${I.refresh}重新检测</button>`}</div>
        <div class="group stg">${det.map(agentRow).join("")}${miss.map((a, i) => missRow(a, det.length + i)).join("")}</div></section>

      <section class="sec"><div class="sec-head"><span class="t">记忆提炼</span><span class="d">在后台把对话整理成可召回的记忆</span></div>
        <div class="group">${procRow}</div></section>
    </div>`;
  }
  function hostOf(base) { try { const u = new URL(base); return /^https?:$/.test(u.protocol) ? u.host : base; } catch { return base || "未填写地址"; } }

  /* ---------- 页面：② 应用 ---------- */
  function buildApply() {
    const p = pending(), items = [];
    if (p.agents.length && !S.applied.skill) items.push({ id: "skill", kind: "skill", label: "安装 memlane-recall Skill", sub: SKILL_PATH });
    p.agents.forEach(a => items.push({ id: "a-" + a.id, kind: "agent", ref: a.id, label: `连接 ${a.name}`, sub: `备份并写入 ${a.files.join(" · ")}` }));
    const nAgents = new Set([...S.applied.agents, ...p.agents.map(a => a.id)]).size;
    p.projects.forEach(pr => items.push({ id: "p-" + pr.id, kind: "project", ref: pr.id, label: `加入 ${pr.name}`, sub: `${pr.path} · 授权 ${nAgents} 个 Agent 读写` }));
    if (p.history.length) {
      items.push({ id: "history", kind: "history", refs: p.history.map(x => x.id), label: "导入所选项目的本机历史对话", sub: "转入守护进程后台异步归档并建立全文索引（零模型调用）" });
    }
    if (p.proc) {
      items.push({ id: "verify", kind: "verify", label: `验证 ${procLabel()}`, sub: "发送一次测试请求，检查连通性与结构化输出" });
      items.push({ id: "enable", kind: "enable", label: "启用记忆提炼", sub: "之后采集的对话会在后台自动整理" });
    }
    items.forEach(it => { it.st = "wait"; it.t = 0; });
    return { items, i: 0, running: true, done: false, failed: false, t: 0 };
  }
  function runApply() {
    S.apply = buildApply();
    if (!S.apply.items.length) { S.apply = null; go("try"); return; }
    go("apply");
    later(nextItem, 300);
  }
  function nextItem() {
    const ap = S.apply;
    if (!ap || !ap.running) return;
    if (ap.i >= ap.items.length) { ap.running = false; ap.done = true; render(); return; }
    const it = ap.items[ap.i];
    it.st = "run"; render();
    if (it.kind === "verify") return verifyItem(it);
    later(() => {
      if (it.kind === "skill") { S.applied.skill = true; it.st = "ok"; }
      if (it.kind === "agent") {
        S.applied.agents.add(it.ref); S.agentsOn.delete(it.ref);
        const a = A(it.ref);
        if (a.restart) { it.st = "warn"; it.note = "⌘Q 完全退出并重启 TRAE CN，确认「设置 → Hooks → 全局开关」已开启后生效"; }
        else { it.st = "ok"; if (a.legacy) it.note = "已修复旧版 Hooks 条目"; }
      }
      if (it.kind === "project") { S.applied.projects.add(it.ref); S.projOn.delete(it.ref); it.st = "ok"; }
      if (it.kind === "enable") { S.applied.proc = { sig: procSig(), label: procLabel() }; it.st = "ok"; }
      if (it.kind === "history") { startHistoryJob(it.refs); it.st = "bg"; it.note = historyApplyNote(); }
      ap.i++; render(); later(nextItem, 160);
    }, it.kind === "agent" ? 620 : it.kind === "history" ? 260 : 420);
  }
  function verifyItem(it) {
    const ap = S.apply;
    it.t = 0; it.err = null;
    if (S.proc.mode === "provider") {
      const a = S.proc.api, ollama = a.provider === "Ollama";
      if (!a.base.trim() || !a.model.trim() || (!ollama && !a.key.trim())) { return failVerify(it, `请先填写接口地址、模型 ID${ollama ? "" : "和 API Key"}。配置已保存，补齐后重试即可。`); }
    }
    const total = P.verify === "slow" ? 17.6 : 2.4;
    const tick = () => {
      if (!S.apply || it.st !== "run") return;
      it.t += P.verify === "slow" ? 0.8 : 0.2;
      if (it.t >= total) {
        if (P.verify === "fail") {
          return failVerify(it, S.proc.mode === "agent"
            ? `${A(S.proc.cli).cliName} 返回：登录已过期（auth_expired）。在终端重新登录后重试，或换一种提炼方式。`
            : `HTTP 401 · invalid_api_key：请检查 API Key 是否有效、是否有 ${S.proc.api.model} 的访问权限。`);
        }
        it.st = "ok"; it.note = `${it.t.toFixed(1)} 秒 · 结构化输出正常`; ap.i++; render(); later(nextItem, 200); return;
      }
      const el = $("#verifyT");
      if (el && !(it.t >= 15 && !$(".apply-slow"))) el.textContent = `${it.t.toFixed(1)} 秒`; else render();
      later(tick, 200);
    };
    later(tick, 200);
  }
  function failVerify(it, msg) {
    it.st = "fail"; it.err = msg;
    const ap = S.apply; ap.running = false; ap.failed = true;
    const en = ap.items.find(x => x.kind === "enable"); if (en) en.st = "wait";
    render();
  }
  function retryVerify() {
    const ap = S.apply; if (!ap) return;
    const it = ap.items.find(x => x.kind === "verify");
    it.label = `验证 ${procLabel()}`; it.st = "run"; it.err = null; it.note = "";
    ap.failed = false; ap.running = true; ap.i = ap.items.indexOf(it);
    render(); verifyItem(it);
  }
  function skipVerify() {
    const ap = S.apply; if (!ap) return;
    ap.items.filter(x => x.kind === "verify" || x.kind === "enable").forEach(x => { if (x.st !== "ok") { x.st = "skip"; x.err = null; x.note = "已跳过 · 对话会先保存为原始记录，设置提炼后自动整理"; } });
    ap.failed = false; ap.running = false; ap.done = true; render();
  }
  function pageApply() {
    const ap = S.apply;
    if (!ap) return `<div class="col narrow"><h1 class="h1">没有需要应用的改动</h1></div>`;
    const okN = ap.items.filter(x => ["ok", "warn", "skip", "bg"].includes(x.st)).length;
    const warnN = ap.items.filter(x => x.st === "warn").length;
    const hasBg = ap.items.some(x => x.st === "bg");
    const title = ap.failed ? "提炼验证没有通过" : ap.done ? "设置好了" : "正在应用设置";
    const lead = ap.failed ? "其他设置已经生效，不受影响。换一种提炼方式或稍后再配都可以。"
      : ap.done ? (hasBg ? "历史对话正在守护进程后台导入（会话较多时约需几分钟），现在就可以直接继续。" : warnN ? `有 ${warnN} 项需要你稍后顺手处理，不影响继续。` : "接下来花一分钟，亲眼看看它怎么工作。")
      : "每一步都在本机完成，改动前自动备份原配置。";
    const row = (it, i) => {
      const f = fx(`ap-${it.id}-${it.st}`);
      const st = it.st === "run" ? `<span class="st"><span class="spinner"></span></span>`
        : it.st === "bg" ? `<span class="st bg${f}"><span class="spinner"></span></span>`
        : it.st === "ok" ? `<span class="st ok${f}">${I.check}</span>`
        : it.st === "warn" ? `<span class="st warn${f}">${I.bang}</span>` : it.st === "fail" ? `<span class="st fail${f}">${I.x}</span>` : `<span class="st wait"></span>`;
      const right = it.kind === "verify" && ["run", "fail"].includes(it.st) ? `<span class="t-sec" id="verifyT">${it.t.toFixed(1)} 秒</span>`
        : it.st === "bg" ? `<span class="badge badge--accent">后台运行中</span>` : "";
      const desc = it.note ? `<div class="gr-desc${it.st === "warn" ? " warn" : ""}">${esc(it.note)}</div>` : `<div class="gr-desc${it.kind === "skill" || it.kind === "agent" ? " mono" : ""}">${esc(it.sub)}</div>`;
      const slow = it.kind === "verify" && it.st === "run" && it.t >= 15 ? `<div class="apply-slow">模型响应较慢，仍在等待结构化输出。<button class="btn btn--sm" data-act="stopVerify">停止验证</button></div>` : "";
      const err = it.err ? `<div class="apply-err${fx("err" + it.err)}" role="alert"><b>${it.err.startsWith("已停止") ? "已停止" : "验证未通过"}</b>${esc(it.err)}
        <div class="actions"><button class="btn btn--sm" data-act="procSheet">换一种提炼方式…</button></div></div>` : "";
      return `<div class="entry" style="--i:${i}"><div class="gr${it.st === "wait" || it.st === "skip" ? " is-dim" : ""}">${st}
        <div class="gr-main"><div class="gr-title">${esc(it.label)}</div>${desc}</div><div class="gr-ctrl">${right}</div></div>${slow}${err}</div>`;
    };
    return `<div class="col narrow">
      <h1 class="h1">${title}</h1><p class="lead">${lead}</p>
      <div class="apply-meter${ap.done ? " ok" : ""}"><i style="width:${Math.round(okN / ap.items.length * 100)}%"></i></div>
      <div class="group stg" style="margin-top:var(--s5)">${ap.items.map(row).join("")}</div>
    </div>`;
  }

  /* ---------- 页面：③ 试一下 ---------- */
  function events() {
    const a = tryAgent(), r = recallAgent(), pj = firstProject();
    const i = pIdx(), pr = P.progress, hasProc = !!S.applied.proc;
    const ev = [];
    const T = n => `14:31:${String(2 + n * 6).padStart(2, "0")}`;
    const reach = k => i >= k || (["no_memory", "failed"].includes(pr) && k <= (pr === "failed" ? 3 : 4));
    if (pr === "unavailable") return [{ t: T(0), cls: "fail", ic: I.x, txt: "暂时读不到进度", small: "本地服务读取失败，不代表采集停止；稍后会自动重试。", act: `<button class="btn btn--sm" data-act="toast" data-text="已重新读取">${I.refresh}重新读取</button>` }];
    if (reach(1)) ev.push({ t: T(0), ic: img(a.icon, 16), txt: `${a.name} 新会话`, small: `${pj.name} · 已加入的项目，开始采集` });
    if (reach(2)) ev.push({ t: T(1), ic: I.capture, txt: "已采集 1 轮对话", small: `<span class="q">“${esc(SAMPLE)}”</span>` });
    if (reach(3)) ev.push({ t: T(2), ic: I.clock, txt: "排队等待提炼", small: hasProc ? `将由 ${esc(S.applied.proc.label)} 处理` : "还没有设置提炼模型：对话已保存为原始记录" });
    if (!hasProc && i > 3) { ev.push({ t: T(3), cls: "warn", ic: I.bang, txt: "设置提炼后才会生成记忆", small: "已采集的对话不会丢，配置后自动补上。", act: `<button class="btn btn--sm" data-go="review">去设置</button>` }); return ev; }
    if (pr === "failed") { ev.push({ t: T(3), cls: "fail", ic: I.x, txt: "这条会话提炼失败", small: "模型返回的结构无法解析；会话保存在原始记录里，可在项目「管理」中重试。" }); return ev; }
    if (reach(4)) ev.push({ t: T(3), ic: i === 4 ? '<span class="spinner"></span>' : I.spark, txt: i === 4 ? "正在提炼…" : "提炼完成", small: esc(S.applied.proc?.label || "") });
    if (pr === "no_memory") { ev.push({ t: T(4), cls: "warn", ic: I.bang, txt: "这次没有生成记忆", small: "闲聊或没有明确结论时不会生成。换一句带明确约定的话再试一次。" }); return ev; }
    if (i >= 5) ev.push({ t: T(4), ic: i === 5 ? '<span class="spinner"></span>' : I.check, txt: i === 5 ? "正在写入项目记忆…" : "已写入项目记忆" });
    if (i >= 6) ev.push({ mem: true });
    if (i >= 7) {
      ev.push({ t: "14:33:40", ic: img(r.icon, 16), txt: `${r.name} 新会话 · 调用 memlane-recall`, small: `<span class="q">“${esc(RECALL_Q)}”</span> → 命中 1 条记忆` });
      ev.push({ t: "14:33:44", ic: img(r.icon, 16), txt: `${r.name}：应该用 4317 端口启动。`, small: "答案来自项目记忆，而不是重新猜一遍" });
    }
    return ev;
  }
  function pageTry() {
    const a = tryAgent(), r = recallAgent(), pj = firstProject();
    if (!a || !pj) {
      return `<div class="col narrow center" style="text-align:center"><h1 class="h1">还差一步</h1>
        <p class="lead">${!pj ? "Memlane 只采集你加入的项目。" : "需要先连接一个编码 Agent。"}回到确认页${!pj ? "勾选一个项目" : "打开一个 Agent"}，就能开始试了。</p>
        <div style="margin-top:var(--s6)"><button class="btn btn--primary" data-go="review">返回确认</button></div></div>`;
    }
    const i = pIdx(), pr = P.progress;
    const s1 = i >= 1 || ["no_memory", "failed"].includes(pr), s2 = i >= 2 || ["no_memory", "failed"].includes(pr), s3 = i >= 7;
    const ready = i >= 6;
    const stepCls = (done, now) => done ? " is-done" : now ? " is-now" : " is-later";
    const no = (n, done) => `<span class="step-no">${done ? I.check : n}</span>`;
    const chips = appliedAgents().map(x => `<button class="chip${x === a ? " on" : ""}" data-try="${x.id}" ${i >= 1 ? "disabled" : ""}>${img(x.icon, 14)}${esc(x.name)}</button>`).join("");
    const ev = events();
    const live = !["ready", "recalled", "no_memory", "failed", "unavailable"].includes(pr);
    const body = i <= 0 && !["no_memory", "failed", "unavailable"].includes(pr)
      ? `<div class="listen"><div class="rings"><i></i><i></i><i></i><img src="${BRAND}" alt="" /></div>
          正在等待 ${esc(a.name)} 的新会话…<small>只会采集 ${esc(pj.name)} 里的对话。其他目录不会被读取。</small></div>`
      : ev.map(e => e.mem ? memCard(i >= 7) : `<div class="ev${e.cls ? " " + e.cls : ""}${fx("ev" + e.txt)}"><span class="ev-time">${e.t}</span><span class="ev-ic">${e.ic}</span>
          <div class="ev-txt">${e.txt}${e.small ? `<small>${e.small}</small>` : ""}${e.act ? `<div style="margin-top:6px">${e.act}</div>` : ""}</div></div>`).join("");
    return `<div class="try">
      <div class="try-left">
        <h1 class="h1">试一下：让 Agent 记住一件事</h1>
        <p class="lead">感受 Memlane 最快的方式，大约一分钟。随时可以跳过。</p>
        <div class="steps">
          <div class="step${stepCls(s1, !s1)}">${no(1, s1)}<div class="step-body">在 <b style="font-weight:500">${esc(pj.name)}</b> 里，用 ${esc(a.name)} 新开一个会话
            <div class="chips">${chips}</div>
            <span class="sub${a.restart ? " warn" : ""}">${a.restart ? "TRAE CN 需要先 ⌘Q 完全退出并重启一次。" : "已经打开的旧会话不会加载新配置。"}</span></div></div>
          <div class="step${s2 ? " is-done" : s1 ? " is-now" : ""}">${no(2, s2)}<div class="step-body">发一句带明确结论的话
            <div class="quote"><span>${esc(SAMPLE)}</span><button class="btn btn--sm" data-act="copy" data-text="${esc(SAMPLE)}" data-msg="已复制示例话术">${I.copy}复制</button></div></div></div>
          <div class="step${stepCls(s3, ready && !s3)}">${no(3, s3)}<div class="step-body">换一个 Agent，问问它
            <div class="quote"><span>${esc(RECALL_Q)}</span><button class="btn btn--sm" data-act="copy" data-text="${esc(RECALL_Q)}" data-msg="已复制提问">${I.copy}复制</button></div>
            <span class="sub">${r === a ? `在 ${esc(r.name)} 里再开一个新会话提问。` : `在 ${esc(r.name)} 里新开会话提问——它从没听过这件事。`}</span></div></div>
        </div>
      </div>
      <div class="live" aria-live="polite">
        <div class="live-head">实时<span style="color:var(--text-4)">·</span><b>${esc(pj.name)}</b>
          <span class="r">${live ? '<span class="dot run"></span>监听中' : i >= 6 ? '<span class="dot ok"></span>已完成' : '<span class="dot warn"></span>已停止'}</span></div>
        <div class="live-body">${body}</div>
        ${s3 ? `<div class="aha${fx("aha")}"><span class="st ok">${I.check}</span><div><b>换个 Agent，接着做。</b><span>这条约定会在所有已连接 Agent 的新会话里按需出现。</span></div></div>` : ""}
      </div>
    </div>`;
  }
  function memCard(recalled) {
    const a = tryAgent(), pj = firstProject();
    return `<div class="mem${fx("mem")}" data-act="viewMemory" tabindex="0" role="button" aria-label="查看记忆">
      <div class="mem-top"><span class="tag">项目约定</span><span>${esc(pj.name)}</span><span>·</span><span>来自 ${esc(a.name)}</span>
        <span class="rc${recalled ? " on" : ""}">${I.recall}${recalled ? "召回 1 次" : "召回 0 次"}</span></div>
      <b>预览服务统一使用 4317 端口</b>
      <p>本地预览服务固定用 4317 端口启动，不再使用 3000。</p></div>`;
  }

  /* ---------- 主界面 ---------- */
  function pageApp() {
    const pjs = appliedProjects();
    const i = pIdx(), ready = i >= 6;
    const a = tryAgent();
    const st = starter(), doneN = st.filter(x => x.done).length;
    const side = `<aside class="side">
      <div class="side-top"><div class="traffic" aria-hidden="true"><i></i><i></i><i></i></div></div>
      <nav class="side-nav">
        <button class="nav-item${S.view === "overview" ? " on" : ""}" data-view="overview">${I.home}总览</button>
        <button class="nav-item" id="navGlobal" data-act="toast" data-text="（原型）通用记忆不在本次范围">${I.globe}通用记忆</button>
        <button class="nav-item" data-act="toast" data-text="（原型）用户画像不在本次范围">${I.user}用户画像</button>
      </nav>
      <div class="side-sec">项目<button class="icon-btn" data-go="review" title="添加项目" aria-label="添加项目">${I.plus}</button></div>
      <nav class="side-nav" id="navProjects">${pjs.length ? pjs.map((p, k) => `<button class="nav-item" data-act="toast" data-text="（原型）项目页：记忆｜原始记录｜遗忘盒子｜文档读取｜管理">${I.folder}${esc(p.name)}<span class="cnt">${ready && k === 0 ? 1 : 0}</span></button>`).join("") : `<div class="side-empty">还没有项目</div>`}</nav>
      <div style="margin-top:auto"></div>
      ${!S.starterHidden ? `<div class="starter${fx("starter")}"><div class="starter-head">${doneN === 4 ? "已全部完成" : "开始使用"}<span>${doneN}/4</span>${doneN === 4 ? `<button class="icon-btn" data-act="hideStarter" aria-label="收起">${I.close}</button>` : ""}</div>
        <div class="starter-bar"><i style="width:${doneN * 25}%"></i></div>
        ${st.map(x => `<button class="it${x.done ? " done" : ""}" ${x.done ? "disabled" : `data-go="${x.go}"`}><span class="ck">${x.done ? I.check : ""}</span>${x.label}</button>`).join("")}</div>` : ""}
      <div class="side-foot">
        <button class="nav-item" id="navSvc" data-view="settings">${S.engine === "fail" ? '<span class="dot fail" style="margin:0 4px"></span>服务 · 未就绪' : '<span class="dot ok" style="margin:0 4px"></span>服务 · 已连接'}</button>
        <button class="nav-item${S.view === "settings" ? " on" : ""}" data-view="settings">${I.gear}设置</button>
      </div></aside>`;
    let main;
    if (S.view === "settings") {
      const proxyOn = S.applied.proc && S.proc.mode === "agent";
      main = `<div class="main-bar"><h2>设置</h2></div><div class="main-body"><div class="settings-col">
        <div class="tabs">${["Agent 连接", "记忆提炼", "服务", "通用"].map(t => `<button class="${t === "服务" ? "on" : ""}" ${t === "服务" ? "" : 'data-act="toast" data-text="（原型）仅演示「服务」页"'}>${t}</button>`).join("")}</div>
        <div class="sec-head"><span class="t">组件状态</span></div>
        <div class="group">
          <div class="gr"><div class="gr-main"><div class="gr-title">本地记忆引擎</div><div class="gr-desc mono">内嵌 SQLite · FTS5 · Unified Schema v31</div></div><span class="gr-state"><span class="dot ok"></span>运行中</span></div>
          <div class="gr"><div class="gr-main"><div class="gr-title">接入网关</div><div class="gr-desc mono">127.0.0.1 · /api/*</div></div><span class="gr-state"><span class="dot ok"></span>运行中</span></div>
          <div class="gr"><div class="gr-main"><div class="gr-title">Agent 模型代理</div><div class="gr-desc">${proxyOn ? esc(S.applied.proc.label) : "未使用本机 CLI 提炼"}</div></div><span class="gr-state"><span class="dot ${proxyOn ? "ok" : ""}"></span>${proxyOn ? "运行中" : "未启用"}</span></div>
        </div>
        <div class="sec"><div class="sec-head"><span class="t">首装引导</span></div>
        <div class="group">
          <div class="gr"><div class="gr-main"><div class="gr-title">重新打开首装引导</div><div class="gr-desc">回到确认页检查或补齐设置，已完成的部分会保留</div></div><button class="btn btn--sm" data-go="review">打开</button></div>
          <div class="gr"><div class="gr-main"><div class="gr-title">重新播放界面提示</div><div class="gr-desc">⌘K、项目记忆、通用记忆与菜单栏海獭</div></div><button class="btn btn--sm" data-act="replayCoach">播放</button></div>
        </div></div>
      </div></div>`;
    } else {
      const showGuide = !S.guideHidden && a && pjs.length && i < 7;
      const guide = showGuide ? (ready
        ? `<div class="banner${fx("bn-ready")}">${I.check}<span class="txt"><b>第一条记忆已生成</b> · 换个 Agent 问「${esc(RECALL_Q)}」看看</span><button class="btn btn--sm" data-act="viewMemory">查看记忆</button><button class="btn btn--sm btn--ghost" data-act="hideGuide">收起</button></div>`
        : `<div class="banner${fx("bn-wait")}"><span class="dot run" style="margin:0 3px"></span><span class="txt"><b>正在等待 ${esc(a.name)} 的新会话</b> · 在 ${esc(pjs[0].name)} 里发一句约定试试</span><button class="btn btn--sm" data-go="try">回到试一下</button><button class="btn btn--sm btn--ghost" data-act="hideGuide">收起</button></div>`) : "";
      const hj = S.historyJob;
      const histBanner = hj && !hj.hidden ? (hj.status === "running"
        ? `<div class="banner${fx("bn-hist")}"><span class="spinner" style="width:12px;height:12px;border-width:1.5px;margin:0 1px"></span><span class="txt"><b>后台正在异步导入历史对话</b> · 已归档 ${hj.doneSessions} / ${hj.totalSessions} 个会话（关掉窗口也会继续）</span><button class="btn btn--sm btn--ghost" data-act="hideHist">收起</button></div>`
        : `<div class="banner${fx("bn-hist-done")}">${I.check}<span class="txt"><b>本机历史对话已归档完成</b> · 共 ${hj.totalSessions} 个会话（${hj.totalQA} 条问答），可用 ⌘K 全文检索</span><button class="btn btn--sm btn--ghost" data-act="hideHist">收起</button></div>`) : "";
      const liveSessions = i >= 1 ? (i >= 7 ? 2 : 1) : 0;
      const sessions = liveSessions + (hj ? hj.doneSessions : 0);
      const W = 52;
      const heat = Array.from({ length: W * 7 }, (_, k) => `<i class="${k === W * 7 - 3 && liveSessions ? (ready ? "h2" : "h1") : ""}"></i>`).join("");
      main = `<div class="main-bar"><h2>总览</h2><span class="search-chip" id="searchChip">${I.search}搜索记忆与原始记录<span class="kbd-chip">⌘K</span></span></div>
        <div class="main-body"><div class="main-col">${guide}${histBanner}
          <div class="stats"><div class="stat"><span>项目</span><b>${pjs.length}</b></div><div class="stat"><span>项目记忆</span><b>${ready ? 1 : 0}</b></div>
            <div class="stat"><span>原始记录</span><b>${sessions}</b></div><div class="stat"><span>遗忘盒子</span><b>0</b></div></div>
          <div class="ov-sec"><h3>采集活动<span>近 52 周</span></h3><div class="heat" aria-hidden="true">${heat}</div></div>
          <div class="ov-sec"><h3>最近记忆<span>${ready ? "1 条" : ""}</span></h3>
            ${ready && a ? `<div class="mem-row" data-act="viewMemory">${img(a.icon, 18)}<div><div class="t">预览服务统一使用 4317 端口</div>
              <div class="d">本地预览服务固定用 4317 端口启动，不再使用 3000。</div><div class="m">${esc(pjs[0].name)} · 项目约定 · ${i >= 7 ? "召回 1 次" : "刚刚"}</div></div></div>`
            : `<div class="ov-empty"><b>还没有记忆</b>在已加入的项目里和 Agent 对话，结论会被自动整理到这里。</div>`}</div>
        </div></div>`;
    }
    return `<div class="app${fx("app")}">${side}<section class="main">${main}</section></div>`;
  }

  /* ---------- 情境提示（取代说明卡片） ---------- */
  const COACH = [
    { sel: "#searchChip", dir: "up", title: "⌘K 随时检索", text: "一处搜索全部项目记忆、通用记忆与原始记录。" },
    { sel: "#navProjects", dir: "left", title: "每个项目一份记忆", text: "项目页分「记忆｜原始记录｜遗忘盒子｜文档读取｜管理」。被推翻或过时的结论自动移入遗忘盒子，只读保留，不再干扰检索。" },
    { sel: "#navGlobal", dir: "left", title: "通用记忆与用户画像", text: "跨项目的经验与你的协作偏好，在任何项目的新会话里按需召回。" },
    { sel: "#navSvc", dir: "left", title: "菜单栏海獭", text: "关掉窗口后，Memlane 在菜单栏继续采集与提炼；海獭的表情告诉你一切是否正常。" },
  ];
  function renderCoach() {
    $$(".coach").forEach(n => n.remove());
    $$(".coach-target").forEach(n => n.classList.remove("coach-target"));
    if (S.stage !== "app" || S.view !== "overview" || S.coach < 0 || S.coach >= COACH.length || S.sheet) return;
    const c = COACH[S.coach];
    const t = $(c.sel, $("#obBody"));
    if (!t) return;
    t.classList.add("coach-target");
    const win = $("#win").getBoundingClientRect(), r = t.getBoundingClientRect(), k = win.width / 1200;
    const x = (r.left - win.left) / k, y = (r.top - win.top) / k, w = r.width / k, h = r.height / k;
    const el = document.createElement("div");
    el.className = `coach ${c.dir}`;
    el.setAttribute("role", "dialog");
    if (c.dir === "up") { el.style.top = `${y + h + 10}px`; el.style.left = `${Math.min(x + w - 260, 1200 - 276)}px`; el.style.setProperty("--ax", `${Math.max(16, Math.min(236, x + w / 2 - (Math.min(x + w - 260, 924)) - 5))}px`); }
    else { el.style.left = `${x + w + 12}px`; el.style.top = `${Math.max(12, Math.min(y + h / 2 - 22, 820 - 150))}px`; el.style.setProperty("--ay", `${Math.max(12, y + h / 2 - Math.max(12, Math.min(y + h / 2 - 22, 670)) - 5)}px`); }
    el.innerHTML = `<b>${c.title}</b><p>${c.text}</p><div class="foot"><span>${S.coach + 1}/${COACH.length}</span>
      <span style="display:flex;gap:6px"><button class="btn btn--sm btn--ghost" data-act="coachEnd">跳过</button><button class="btn btn--sm btn--primary" data-act="coachNext">${S.coach === COACH.length - 1 ? "知道了" : "下一条"}</button></span></div>`;
    $("#win").appendChild(el);
  }

  /* ---------- 底栏 ---------- */
  function renderFoot() {
    const f = $("#obFoot"), st = S.stage;
    const hidden = st === "scan" || st === "app";
    f.className = "ob-foot" + (hidden ? " is-hidden" : "");
    if (hidden) { f.innerHTML = ""; return; }
    let left = "", hint = "", right = "";
    if (st === "review") {
      const p = pending();
      left = `<button class="btn btn--ghost" data-act="defer">稍后设置</button>`;
      const parts = [];
      if (p.agents.length) parts.push(`连接 ${p.agents.length} 个 Agent`);
      if (p.projects.length) parts.push(`加入 ${p.projects.length} 个项目`);
      if (p.history.length) parts.push("后台异步导入历史对话");
      if (p.proc) parts.push(`用 ${procLabel()} 提炼`);
      const noProj = !S.projOn.size && !S.applied.projects.size;
      hint = parts.length ? `将${parts.join("，")}${noProj ? " · 未选项目时不会采集任何对话" : ""}` : (S.applied.agents.size || S.applied.projects.size ? "没有新的改动" : "选择项目或打开 Agent 后即可应用");
      right = hasPending() ? `<button class="btn btn--primary" data-act="apply">应用 <span class="kbd">↵</span></button>`
        : S.applied.agents.size || S.applied.projects.size ? `<button class="btn btn--primary" data-go="try">下一步：试一下 <span class="kbd">↵</span></button>`
        : `<button class="btn btn--primary" disabled>应用</button>`;
    } else if (st === "apply") {
      const ap = S.apply;
      const hasBg = ap?.items.some(x => x.st === "bg");
      left = `<button class="btn btn--ghost" data-go="review" ${ap?.running ? "disabled" : ""}>返回修改</button>`;
      if (ap?.running) { const cur = ap.items[ap.i]; hint = `<span class="spinner"></span>正在${esc(cur?.label || "应用")}…`; right = `<button class="btn btn--primary" disabled>正在应用…</button>`; }
      else if (ap?.failed) { hint = "其他设置已生效"; right = `<button class="btn" data-act="skipVerify">稍后再配，继续</button><button class="btn btn--primary" data-act="retryVerify">重试验证 <span class="kbd">↵</span></button>`; }
      else { hint = hasBg ? "历史对话正在后台导入，不影响现在试用或关窗" : "原配置已备份到 " + BACKUP_DIR; right = `<button class="btn btn--primary" data-go="try">下一步：试一下 <span class="kbd">↵</span></button>`; }
    } else if (st === "try") {
      const i = pIdx();
      left = "";
      hint = i >= 7 ? `<span class="dot ok"></span>完整跑通：采集 → 提炼 → 跨 Agent 召回` : i >= 6 ? "第一条记忆已生成，再换个 Agent 问问看" : "进入主界面后也会继续监听，不必在这里等";
      right = `<button class="btn btn--primary" data-act="finish">进入 Memlane <span class="kbd">↵</span></button>`;
    }
    f.innerHTML = `${left}<span class="hint">${hint}</span>${right}`;
  }

  /* ---------- 弹层（sheet） ---------- */
  function openSheet(kind, extra = {}) {
    lastFocus = document.activeElement;
    S.sheet = { kind, ...extra };
    if (kind === "proc") S.sheet.draft = JSON.parse(JSON.stringify({ mode: S.proc.mode || (clis().length ? "agent" : "provider"), cli: S.proc.cli || clis()[0]?.id || null, cfg: S.proc.cfg, api: S.proc.api, adv: false }));
    renderLayer(true);
  }
  let lastFocus = null;
  function closeSheet() {
    if (!S.sheet && !$("#obLayer").children.length) return;
    S.sheet = null; $("#obLayer").innerHTML = "";
    if (lastFocus && document.contains(lastFocus)) lastFocus.focus();
    renderCoach();
  }
  function dialog(title, body, foot, wide = true, headRight = "") {
    return `<div class="scrim" data-scrim><div class="dialog${wide ? " w640" : ""}" role="dialog" aria-modal="true" aria-label="${esc(title)}" tabindex="-1">
      <div class="dialog-head">${esc(title)}${headRight}</div><div class="dialog-body">${body}</div><div class="dialog-foot">${foot}</div></div></div>`;
  }
  function renderLayer(first = false) {
    const L = $("#obLayer");
    if (!S.sheet) { if (!$(".menu", L)) L.innerHTML = ""; return; }
    const sh = S.sheet;
    let html = "";
    if (sh.kind === "proc") {
      const d = sh.draft, list = clis();
      const seg = `<div class="seg" role="radiogroup"><button class="${d.mode === "agent" ? "on" : ""}" data-dmode="agent">本机 Agent CLI</button><button class="${d.mode === "provider" ? "on" : ""}" data-dmode="provider">模型 API</button></div>`;
      let body;
      if (d.mode === "agent") {
        body = list.length ? `<div class="group">${list.map(a => {
          const c = d.cfg[a.id] || { model: "", effort: "跟随默认" }, on = d.cli === a.id;
          return `<div class="gr cli-row is-click" data-dcli="${a.id}"><span class="check radio${on ? " on" : ""}">${I.check}</span><div class="gr-ic">${img(a.icon)}</div>
            <div class="gr-main"><div class="gr-title">${esc(a.cliName)}</div><div class="gr-desc">已登录 · 默认 <span class="mono">${esc(a.model)}</span></div></div>
            <div class="gr-ctrl"><select class="select sm" data-dcfg="model" data-id="${a.id}" aria-label="提炼模型"><option value="">跟随 CLI 默认</option>${a.models.map(m => `<option ${m === c.model ? "selected" : ""}>${esc(m)}</option>`).join("")}</select>
              ${a.efforts ? `<select class="select sm" style="width:110px" data-dcfg="effort" data-id="${a.id}" aria-label="思考强度">${EFFORTS.map(e => `<option ${e === c.effort ? "selected" : ""}>${e === "跟随默认" ? "思考：默认" : "思考：" + e}</option>`).join("")}</select>` : ""}</div></div>`;
        }).join("")}</div>
        <p class="note">${I.lock}<span>通过所选 CLI 当前登录的账号调用模型，Memlane 不保存账号密码；这里的选择只影响后台提炼，不会改动 CLI 自己的默认模型。</span></p>`
          : `<div class="group"><div class="gr"><div class="gr-main"><div class="gr-title">没有检测到可用于提炼的 CLI</div><div class="gr-desc">安装并登录 Codex、TRAE CLI、pi 或 Antigravity（agy）后即可复用</div></div><button class="btn btn--sm" data-dmode="provider">改用模型 API</button></div></div>`;
      } else {
        const a = d.api, ollama = a.provider === "Ollama";
        body = `<div class="form">
          <div class="field full"><label>服务类型</label><select class="select" data-dapi="provider">${Object.keys(PROVIDERS).map(k => `<option ${k === a.provider ? "selected" : ""}>${k}</option>`).join("")}</select></div>
          <div class="field full"><label>接口地址</label><input class="input mono" data-dapi="base" value="${esc(a.base)}" placeholder="${ollama ? "http://127.0.0.1:11434" : "https://api.example.com/v1"}" /></div>
          <div class="field${ollama ? " full" : ""}"><label>模型 ID</label><input class="input mono" data-dapi="model" value="${esc(a.model)}" placeholder="${ollama ? "例如 qwen2.5:14b" : "例如 gpt-4.1-mini"}" /></div>
          ${ollama ? "" : `<div class="field"><label>API Key</label><input class="input mono" type="password" data-dapi="key" value="${esc(a.key)}" placeholder="只保存在本机受管凭据中" autocomplete="off" /></div>`}
        </div>
        <div style="margin-top:var(--s3)"><button class="toggle-line${d.adv ? " open" : ""}" data-act="dadv">${I.chev}高级参数（采样温度、最大输出 Token）</button></div>
        ${d.adv ? `<div class="form" style="margin-top:var(--s2)"><div class="field"><label>采样温度（可选）</label><input class="input mono" data-dapi="temp" value="${esc(a.temp)}" placeholder="留空使用默认，例如 0.6" /></div>
          <div class="field"><label>最大输出 Token（可选）</label><input class="input mono" data-dapi="maxTok" value="${esc(a.maxTok)}" placeholder="留空使用默认，例如 16384" /></div></div>` : ""}
        <p class="note" id="apiNote">${I.lock}<span>${ollama ? "提炼请求只发送到本机 Ollama，无需 API Key。" : `对话和工具轨迹会发送到 <span class="mono">${esc(hostOf(a.base))}</span>，费用按该服务的规则计算。`}</span></p>`;
      }
      const can = d.mode === "agent" ? !!(list.length && d.cli) : true;
      html = dialog("选择提炼方式", body, `<span class="hint">${sh.fromApply ? "保存后立即重新验证" : "点「应用」时会发一次测试请求验证"}</span><button class="btn" data-act="closeSheet">取消</button><button class="btn btn--primary" data-act="saveProc" ${can ? "" : "disabled"}>使用此方式</button>`, true, seg);
    } else if (sh.kind === "files") {
      const list = detected().filter(a => S.agentsOn.has(a.id) || S.applied.agents.has(a.id));
      html = dialog("将写入的文件", `<p style="margin:0">只增删带 Memlane 标识的条目，不改动其他插件；写入前把原文件备份到 <span class="mono">${BACKUP_DIR}</span>。</p>
        <div class="dlg-label" style="margin-top:var(--s4)">共享召回 Skill（所有 Agent 按需调用）</div><div class="group paths"><div class="gr"><div class="gr-main"><div class="gr-desc">${SKILL_PATH}</div></div></div></div>
        ${list.map(a => `<div class="dlg-label" style="display:flex;align-items:center;gap:6px">${img(a.icon, 14)}${esc(a.name)} · Hooks / MCP / 扩展</div><div class="group paths">${a.files.map(f => `<div class="gr"><div class="gr-main"><div class="gr-desc">${esc(f)}</div></div></div>`).join("")}</div>`).join("")}`,
        `<button class="btn btn--primary" data-act="closeSheet">好</button>`);
    } else if (sh.kind === "memory") {
      const a = tryAgent() || A("codex"), pj = firstProject() || { name: "memlane" };
      html = dialog("预览服务统一使用 4317 端口", `<div class="mem-meta"><span class="tag">项目约定</span><span>${esc(pj.name)}</span><span>${img(a.icon, 14)}来自 ${esc(a.name)}</span><span class="mono">今天 14:31</span><span>${pIdx() >= 7 ? "召回 1 次" : "召回 0 次"}</span></div>
        <div class="reading"><p>本项目的本地预览服务固定使用 <code>4317</code> 端口启动，不再使用 <code>3000</code>。</p><p>执行 <code>npm run preview</code>、编写启动脚本或在文档中引用预览地址时，都以此为准。</p></div>`,
        `<span class="hint">与来源会话一一对应</span><button class="btn" data-act="closeSheet">关闭</button><button class="btn btn--primary" data-act="viewSource">查看来源会话</button>`);
    } else if (sh.kind === "source") {
      const a = tryAgent() || A("codex"), pj = firstProject() || { name: "memlane" };
      html = dialog("来源会话", `<div class="mem-meta"><span>${img(a.icon, 14)}${esc(a.name)}</span><span>${esc(pj.name)}</span><span>新会话 · 1 轮</span><span class="mono">今天 14:31</span></div>
        <div><div class="turn"><span class="who">你</span><div class="what"><mark>${esc(SAMPLE)}</mark></div><span class="time">14:31</span></div>
        <div class="turn"><span class="who">${img(a.icon, 14)}${esc(a.name)}</span><div class="what">好的，之后统一用 4317 端口启动预览服务。我已把 preview 脚本改为 <span class="mono">vite preview --port 4317</span>。</div><span class="time">14:31</span></div></div>`,
        `<span class="hint">原始记录只保存在本机</span><button class="btn btn--primary" data-act="closeSheet">关闭</button>`);
    }
    L.innerHTML = html;
    $("[data-scrim]", L).addEventListener("mousedown", e => { if (e.target.dataset.scrim !== undefined) closeSheet(); });
    if (first) ($(".dialog .btn--primary", L) || $(".dialog", L))?.focus();
  }

  /* ---------- 渲染 ---------- */
  function render() {
    renderBar();
    const body = $("#obBody");
    $("#win").classList.toggle("is-app", S.stage === "app");
    const page = { scan: pageScan, review: pageReview, apply: pageApply, try: pageTry, app: pageApp }[S.stage]();
    const key = S.stage + "|" + S.view;
    const keep = key === lastKey;
    const scroll = body.scrollTop, mscroll = $(".main-body", body)?.scrollTop || 0, lscroll = $(".live-body", body)?.scrollTop;
    body.innerHTML = page;
    if (!keep) {
      ($(".col, .try, .main-col, .settings-col", body))?.classList.add("pane-enter");
      body.scrollTop = 0; lastKey = key;
    } else {
      body.scrollTop = scroll;
      const mb = $(".main-body", body); if (mb) mb.scrollTop = mscroll;
    }
    const lb = $(".live-body", body); if (lb) lb.scrollTop = lb.scrollHeight;
    renderFoot();
    renderLayer();
    renderCoach();
    $("#pStage").value = S.stage;
    syncURL();
  }

  /* ---------- 动作 ---------- */
  function addFolder(path) {
    const name = path.split("/").filter(Boolean).pop();
    if (S.projects.some(p => p.path === path)) { toast(`「${name}」已在列表中`, false); return; }
    const id = "m-" + name;
    S.projects.push({ id, name, path, agent: null });
    S.projOn.add(id); // 你亲手选的文件夹：默认勾选
    S.fresh = id; S.over = false;
    render();
    later(() => { S.fresh = null; }, 1300);
  }
  const nextPick = () => PICK_POOL[S.picks++ % PICK_POOL.length];
  function simulateDrag() {
    if (S.stage !== "review") reset("review");
    S.over = true; render();
    later(() => addFolder(nextPick()), 1200);
  }
  function play() {
    clearInterval(playTimer);
    if (!["try", "app"].includes(S.stage) || !S.applied.agents.size || !S.applied.projects.size) reset("try");
    let k = 0;
    P.progress = ORDER[0]; $("#pProgress").value = P.progress; render();
    playTimer = setInterval(() => {
      k++;
      if (k >= ORDER.length) { clearInterval(playTimer); return; }
      P.progress = ORDER[k]; $("#pProgress").value = P.progress; render();
    }, P.reduce ? 500 : 1400);
  }

  /* ---------- 事件 ---------- */
  document.addEventListener("click", e => {
    if (e.target.closest("#protoBar")) return;
    const t = e.target.closest("[data-go],[data-act],[data-proj],[data-agent],[data-view],[data-try],[data-dmode],[data-dcli],#btnHelp");
    if (!t) { if (!e.target.closest(".menu,.dialog,.coach")) { const m = $(".menu"); if (m) m.remove(); } return; }
    if (t.disabled) return;
    if (t.id === "btnHelp") { e.stopPropagation(); return openMenu(t); }
    if (t.dataset.go) { if (S.apply?.running) return; if (t.dataset.go === "try" && hasPending() && S.stage === "review") return runApply(); return go(t.dataset.go); }
    if (t.dataset.view) { S.view = t.dataset.view; return render(); }
    if (t.dataset.proj) { const id = t.dataset.proj; S.projOn.has(id) ? S.projOn.delete(id) : S.projOn.add(id); return render(); }
    if (t.dataset.agent) { const id = t.dataset.agent; S.agentsOn.has(id) ? S.agentsOn.delete(id) : S.agentsOn.add(id); return render(); }
    if (t.dataset.try) { S.tryAgent = t.dataset.try; return render(); }
    if (t.dataset.dmode) { S.sheet.draft.mode = t.dataset.dmode; return renderLayer(); }
    if (t.dataset.dcli) { if (e.target.closest("select")) return; S.sheet.draft.cli = t.dataset.dcli; return renderLayer(); }
    const act = t.dataset.act;
    switch (act) {
      case "toReview": if (S.scanned >= 4) go("review"); break;
      case "defer": S.coach = 0; S.stage = "app"; render(); toast("随时可以在左下角「开始使用」里继续", false); break;
      case "retryEngine": P.engine = "ready"; $("#pEngine").value = "ready"; bootEngine(); break;
      case "copyDiag": toast("已复制脱敏诊断，可交给 Agent 排查"); break;
      case "redetect": toast("已重新检测本机 Agent", false); break;
      case "pickFolder": toast("（原型）已打开系统文件夹选择器", false); later(() => addFolder(nextPick()), 600); break;
      case "filesSheet": openSheet("files"); break;
      case "toggleHistory": {
        const hasSelectedProj = S.projOn.size > 0 || S.applied.projects.size > 0;
        if (!hasSelectedProj) { toast("请先在上方勾选至少一个要加入的项目", false); break; }
        S.historyOn = !S.historyOn;
        P.history = S.historyOn ? "on" : "off";
        if ($("#pHistory")) $("#pHistory").value = P.history;
        render();
        break;
      }
      case "hideHist": if (S.historyJob) { S.historyJob.hidden = true; render(); } break;
      case "procSheet": openSheet("proc", { fromApply: S.stage === "apply" }); break;
      case "closeSheet": closeSheet(); break;
      case "dadv": S.sheet.draft.adv = !S.sheet.draft.adv; renderLayer(); break;
      case "saveProc": {
        const d = S.sheet.draft, from = S.sheet.fromApply;
        Object.assign(S.proc, { mode: d.mode, cli: d.cli, cfg: d.cfg, api: d.api });
        closeSheet();
        if (from && S.apply) retryVerify(); else render();
        break;
      }
      case "apply": runApply(); break;
      case "stopVerify": { const it = S.apply?.items.find(x => x.kind === "verify"); if (it) failVerify(it, "已停止验证。配置已保存，可以换一种方式或稍后再配。"); break; }
      case "retryVerify": retryVerify(); break;
      case "skipVerify": skipVerify(); break;
      case "finish": if (S.coach === -1) S.coach = 0; go("app"); break;
      case "viewMemory": openSheet("memory"); break;
      case "viewSource": S.sheet = null; openSheet("source"); break;
      case "hideGuide": S.guideHidden = true; render(); break;
      case "hideStarter": S.starterHidden = true; render(); break;
      case "coachNext": S.coach++; renderCoach(); break;
      case "coachEnd": S.coach = COACH.length; renderCoach(); break;
      case "replayCoach": S.view = "overview"; S.coach = 0; render(); break;
      case "copy": copyText(t.dataset.text, t.dataset.msg || "已复制"); break;
      case "toast": toast(t.dataset.text, false); break;
    }
  });
  function openMenu(anchor) {
    const items = [
      { label: "复制诊断，交给 Agent 排查", icon: I.copy, run: () => toast("已复制脱敏诊断，可交给 Agent 排查") },
      { label: "导出诊断包…", icon: I.download, run: () => toast("诊断包已导出到「下载」") },
      { label: "查看将写入的文件", icon: I.doc, run: () => openSheet("files") },
    ];
    const win = $("#win").getBoundingClientRect(), r = anchor.getBoundingClientRect(), k = win.width / 1200;
    $("#obLayer").innerHTML = `<div class="menu" role="menu" style="top:${(r.bottom - win.top) / k + 4}px;right:${(win.right - r.right) / k}px">${items.map((it, i) => `<button role="menuitem" data-mi="${i}">${it.icon}${it.label}</button>`).join("")}</div>`;
    $$("[data-mi]").forEach(b => b.onclick = ev => { ev.stopPropagation(); $("#obLayer").innerHTML = ""; items[+b.dataset.mi].run(); });
    $("[data-mi]")?.focus();
  }
  document.addEventListener("change", e => {
    const t = e.target;
    if (t.closest("#protoBar") || !S.sheet) return;
    const d = S.sheet.draft;
    if (t.dataset.dcfg) { const c = d.cfg[t.dataset.id] || (d.cfg[t.dataset.id] = { model: "", effort: "跟随默认" }); c[t.dataset.dcfg] = t.dataset.dcfg === "effort" ? EFFORTS[t.selectedIndex] : t.value; d.cli = t.dataset.id; renderLayer(); }
    if (t.dataset.dapi === "provider") { Object.assign(d.api, { provider: t.value, ...PROVIDERS[t.value], key: "" }); renderLayer(); }
  });
  document.addEventListener("input", e => {
    const k = e.target.dataset.dapi;
    if (!k || k === "provider" || !S.sheet) return;
    S.sheet.draft.api[k] = e.target.value;
    if (k === "base") { const n = $("#apiNote span"); if (n && S.sheet.draft.api.provider !== "Ollama") n.innerHTML = `对话和工具轨迹会发送到 <span class="mono">${esc(hostOf(e.target.value))}</span>，费用按该服务的规则计算。`; }
  });
  document.addEventListener("keydown", e => {
    if (e.key === "Escape") { if ($(".menu")) { $(".menu").remove(); return; } if (S.sheet) return closeSheet(); if (S.coach >= 0 && S.coach < COACH.length) { S.coach = COACH.length; renderCoach(); } return; }
    if (e.target.closest?.("#protoBar")) return;
    if ((e.key === " " || e.key === "Enter") && e.target.matches?.(".gr[tabindex], .mem[tabindex]")) { e.preventDefault(); e.target.click(); return; }
    if (e.key !== "Enter" || e.isComposing || e.keyCode === 229) return;
    if (S.sheet || $(".menu")) return;
    if (["BUTTON", "SELECT", "TEXTAREA", "INPUT"].includes(e.target.tagName)) return;
    const primary = S.stage === "scan" ? $("[data-act=toReview]") : $("#obFoot .btn--primary");
    if (primary && !primary.disabled) { e.preventDefault(); primary.click(); }
  });
  // 真实拖入：拖动期间只原地改写拖放行，避免整页重绘打断拖拽事件
  let dragDepth = 0;
  function paintDrop(on) {
    const z = $("#dropRow"); if (!z) return;
    S.over = on; z.classList.toggle("is-over", on);
    $(".gr-ic", z).innerHTML = on ? I.download : I.folderPlus;
    $(".gr-title", z).textContent = on ? "松开以添加文件夹" : "添加其他文件夹";
    $(".gr-desc", z).textContent = on ? "一次一个，加入后可在项目「管理」中改名" : "或把文件夹拖到这里";
  }
  document.addEventListener("dragenter", e => { if (!e.target.closest?.("#dropRow")) return; e.preventDefault(); dragDepth++; if (!S.over) paintDrop(true); });
  document.addEventListener("dragleave", e => { if (!e.target.closest?.("#dropRow")) return; dragDepth = Math.max(0, dragDepth - 1); if (!dragDepth && S.over) paintDrop(false); });
  document.addEventListener("dragover", e => { e.preventDefault(); if (e.target.closest?.("#dropRow")) e.dataTransfer.dropEffect = "copy"; });
  document.addEventListener("drop", e => {
    e.preventDefault();
    if (!e.target.closest?.("#dropRow")) return;
    dragDepth = 0;
    const files = [...(e.dataTransfer?.files || [])];
    if (files.length > 1) { paintDrop(false); toast("请一次添加一个项目文件夹", false); return; }
    addFolder(files[0]?.name ? `~/work/${files[0].name}` : nextPick());
  });

  /* ---------- 原型控制 ---------- */
  function fit() {
    const w = $("#stageWrap").getBoundingClientRect();
    $("#win").style.transform = `scale(${Math.min(1, (w.width - 32) / 1200, (w.height - 32) / 820)})`;
    if (S) renderCoach();
  }
  function applyProto() { root.dataset.theme = P.theme; root.classList.toggle("reduce", P.reduce); }
  function syncURL() {
    const q = new URLSearchParams();
    if (P.theme !== "light") q.set("theme", P.theme);
    if (S.stage !== "scan") q.set("stage", S.stage);
    for (const [k, d] of [["engine", "ready"], ["hosts", "some"], ["cli", "yes"], ["verify", "pass"], ["discover", "some"], ["history", "off"], ["progress", "waiting"]]) if (P[k] !== d) q.set(k, P[k]);
    if (P.reduce) q.set("reduce", "1");
    const s = q.toString();
    history.replaceState(null, "", s ? `?${s}` : location.pathname);
  }
  // 直达某一阶段时，按「之前阶段已按建议完成」预置状态
  function reset(stage = "scan") {
    clearTimers(); clearInterval(playTimer); clearInterval(histTimer);
    S = fresh(); lastKey = null; seen = new Set();
    seedProjects();
    if (stage === "scan") { render(); bootEngine(); return; }
    S.engine = P.engine === "fail" ? "fail" : "ready"; S.scanned = 4; applyDefaults();
    if (stage === "review") {
      if (P.history === "on" && S.projects.length) S.projOn.add(S.projects[0].id);
      return go("review");
    }
    S.projects.slice(0, 2).forEach(p => S.projOn.add(p.id));
    if (!S.projects.length) { S.projects.push({ id: "m-memlane", name: "memlane", path: "~/work/memlane", agent: null }); S.projOn.add("m-memlane"); }
    if (stage === "apply") return runApply();
    // try / app：直接视为已应用完成
    detected().forEach(a => { S.applied.agents.add(a.id); S.agentsOn.delete(a.id); });
    const joinedIDs = [...S.projOn];
    joinedIDs.forEach(id => S.applied.projects.add(id)); S.projOn.clear();
    if (S.applied.agents.size) S.applied.skill = true;
    if (S.proc.mode) S.applied.proc = { sig: procSig(), label: procLabel() };
    if (P.history === "on" && joinedIDs.length) startHistoryJob(joinedIDs);
    if (stage === "app") S.coach = 0;
    go(stage);
  }

  const params = new URLSearchParams(location.search);
  const pick = (k, allowed, d) => allowed.includes(params.get(k)) ? params.get(k) : d;
  P.theme = pick("theme", ["light", "dark"], "light");
  P.engine = pick("engine", ["ready", "starting", "fail"], "ready");
  P.hosts = pick("hosts", ["some", "none"], "some");
  P.cli = pick("cli", ["yes", "none"], "yes");
  P.verify = pick("verify", ["pass", "slow", "fail"], "pass");
  P.discover = pick("discover", ["some", "none"], "some");
  P.history = pick("history", ["off", "on"], "off");
  P.progress = pick("progress", [...$("#pProgress").options].map(o => o.value), "waiting");
  P.reduce = params.get("reduce") === "1" || (!params.has("reduce") && matchMedia("(prefers-reduced-motion: reduce)").matches);

  const bind = (id, key, after) => { const el = $(id); el.value = P[key]; el.onchange = ev => { P[key] = ev.target.value; after(); }; };
  bind("#pTheme", "theme", () => { applyProto(); syncURL(); });
  bind("#pEngine", "engine", () => reset(S.stage === "scan" ? "scan" : S.stage === "app" ? "app" : "scan"));
  bind("#pHosts", "hosts", () => reset(S.stage === "scan" ? "scan" : "review"));
  bind("#pCli", "cli", () => reset(S.stage === "scan" ? "scan" : "review"));
  bind("#pVerify", "verify", () => syncURL());
  bind("#pDiscover", "discover", () => reset(S.stage === "scan" ? "scan" : "review"));
  bind("#pHistory", "history", () => {
    if (S.stage === "review") {
      if (P.history === "on" && !S.projOn.size && !S.applied.projects.size && S.projects.length) S.projOn.add(S.projects[0].id);
      S.historyOn = P.history === "on";
      render();
    } else {
      reset(S.stage);
    }
  });
  bind("#pProgress", "progress", () => { clearInterval(playTimer); render(); });
  $("#pReduce").checked = P.reduce;
  $("#pReduce").onchange = ev => { P.reduce = ev.target.checked; applyProto(); syncURL(); };
  $("#pStage").onchange = ev => reset(ev.target.value);
  $("#pReset").onclick = () => { P.progress = "waiting"; $("#pProgress").value = "waiting"; P.history = "off"; $("#pHistory").value = "off"; reset("scan"); };
  $("#pDrag").onclick = simulateDrag;
  $("#pPlay").onclick = play;
  window.addEventListener("resize", fit);
  window.__ob = { reset, go, get S() { return S; }, P, runApply, play, simulateDrag, render };

  applyProto();
  reset(pick("stage", STAGES, "scan"));
  fit();
})();
