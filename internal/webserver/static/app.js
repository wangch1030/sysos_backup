/* sysos_backup Web 控制台（原生 JS，零构建依赖） */
"use strict";

const $ = (sel) => document.querySelector(sel);
const state = {
  token: localStorage.getItem("sb_token") || "",
  view: "overview",
  poll: null,
};

const SUBS = {
  overview: "仓库总览与最近活动",
  snapshots: "文件备份的恢复点（快照）",
  images: "整机块级镜像的恢复点",
  tasks: "备份 / 恢复 / 校验任务的实时进度",
  hosts: "参与备份的主机与备份源",
};

/* ---------- 基础工具 ---------- */

function esc(s) {
  return String(s ?? "").replace(/[&<>"']/g, (c) => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" }[c]));
}
function fmtTime(ns) {
  if (!ns) return "—";
  const d = new Date(Number(ns) / 1e6);
  const p = (n) => String(n).padStart(2, "0");
  return `${d.getFullYear()}-${p(d.getMonth() + 1)}-${p(d.getDate())} ${p(d.getHours())}:${p(d.getMinutes())}:${p(d.getSeconds())}`;
}
function fmtBytes(n) {
  if (n == null) return "—";
  const u = ["B", "KiB", "MiB", "GiB", "TiB", "PiB"];
  let i = 0, v = Number(n);
  while (v >= 1024 && i < u.length - 1) { v /= 1024; i++; }
  return `${v.toFixed(i ? 1 : 0)} ${u[i]}`;
}
function fmtNum(n) { return (n ?? 0).toLocaleString("zh-CN"); }

const ICON_EMPTY = `<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.5"><path d="M21 8v13H3V8"/><path d="M1 3h22v5H1z"/><path d="M10 12h4"/></svg>`;

async function api(path, opts = {}) {
  const headers = { "Content-Type": "application/json", ...(opts.headers || {}) };
  if (state.token) headers["Authorization"] = "Bearer " + state.token;
  const res = await fetch(path, { ...opts, headers });
  if (res.status === 401) { logout(); throw new Error("会话过期，请重新登录"); }
  const body = await res.json().catch(() => ({}));
  if (!res.ok) throw new Error(body.error || `HTTP ${res.status}`);
  return body;
}

function toast(msg, isErr) {
  const el = $("#toast");
  el.textContent = msg;
  el.className = "toast" + (isErr ? " err" : "");
  clearTimeout(el._t);
  el._t = setTimeout(() => el.classList.add("hidden"), 3200);
}

function openModal(title, bodyHTML, footHTML) {
  $("#modal-title").textContent = title;
  $("#modal-body").innerHTML = bodyHTML + (footHTML ? `<div class="modal-foot">${footHTML}</div>` : "");
  $("#modal").classList.remove("hidden");
}
function closeModal() { $("#modal").classList.add("hidden"); }
$("#modal-close").onclick = closeModal;
$("#modal").onclick = (e) => { if (e.target.id === "modal") closeModal(); };

/* ---------- 登录 ---------- */

function showLogin() {
  $("#login").classList.remove("hidden");
  $("#app").classList.add("hidden");
  stopPoll();
}
function showApp() {
  $("#login").classList.add("hidden");
  $("#app").classList.remove("hidden");
}
async function doLogin() {
  const pass = $("#login-pass").value;
  if (!pass) { toast("请输入口令", true); return; }
  try {
    const r = await api("/api/login", { method: "POST", body: JSON.stringify({ password: pass }) });
    state.token = r.token;
    localStorage.setItem("sb_token", r.token);
    $("#login-err").classList.add("hidden");
    showApp();
    await boot();
  } catch (e) {
    const el = $("#login-err");
    el.textContent = e.message;
    el.classList.remove("hidden");
  }
}
function logout() {
  state.token = "";
  localStorage.removeItem("sb_token");
  showLogin();
}
$("#login-btn").onclick = doLogin;
$("#login-pass").addEventListener("keydown", (e) => { if (e.key === "Enter") doLogin(); });
$("#logout").onclick = logout;

/* ---------- 视图 ---------- */

function setView(v) {
  state.view = v;
  document.querySelectorAll(".sidebar nav a").forEach((a) => a.classList.toggle("active", a.dataset.view === v));
  $("#page-title").textContent = { overview: "概览", snapshots: "文件快照", images: "镜像", tasks: "任务", hosts: "主机" }[v];
  $("#page-sub").textContent = SUBS[v];
  render();
}
document.querySelectorAll(".sidebar nav a").forEach((a) => { a.onclick = () => setView(a.dataset.view); });

async function render() {
  const el = $("#content");
  try {
    if (state.view === "overview") await renderOverview(el);
    else if (state.view === "snapshots") await renderSnapshots(el);
    else if (state.view === "images") await renderImages(el);
    else if (state.view === "tasks") await renderTasks(el);
    else if (state.view === "hosts") await renderHosts(el);
  } catch (e) {
    el.innerHTML = `<div class="panel"><div class="empty">${ICON_EMPTY}<p class="error">加载失败：${esc(e.message)}</p></div></div>`;
  }
}

function statCard(k, v, sub, color) {
  return `<div class="card ${color || ""}"><div class="k">${esc(k)}</div><div class="v">${v}${sub ? ` <small>${esc(sub)}</small>` : ""}</div></div>`;
}

async function renderOverview(el) {
  const o = await api("/api/overview");
  $("#foot-version").textContent = "v" + (o.version || "?");
  const running = o.tasks?.running ?? 0;
  el.innerHTML = `
    <div class="cards">
      ${statCard("仓库占用", fmtBytes(o.repo.disk_bytes), `${fmtNum(o.repo.chunks)} 块`)}
      ${statCard("文件快照", fmtNum(o.snapshots.count), o.snapshots.latest ? "最近 " + fmtTime(o.snapshots.latest) : "暂无")}
      ${statCard("镜像", fmtNum(o.images.count), o.images.latest ? "最近 " + fmtTime(o.images.latest) : "暂无")}
      ${statCard("运行中任务", fmtNum(running), running ? "前往任务页查看" : "", running ? "amber" : "green")}
      ${statCard("参与主机", fmtNum((o.hosts || []).length))}
      ${statCard("静态加密", o.repo.encrypted ? "已启用" : "未启用", o.repo.encrypted ? "服务端/磁盘只见密文" : "", o.repo.encrypted ? "green" : "")}
    </div>
    <div class="panel"><h3>最近任务 <span class="muted">点击行查看详情与日志</span></h3>${taskTable(o.tasks_recent || [])}</div>
    <div class="panel"><h3>最近快照 <span class="muted">点击行查看文件清单</span></h3>${snapshotTable((o.snapshots_recent || []).slice(0, 8))}</div>`;
  bindTaskRows();
  bindSnapshotRows();
}

function taskTable(tasks) {
  if (!tasks.length) return `<div class="empty">${ICON_EMPTY}<p>暂无任务。点击右上角"新建备份"开始。</p></div>`;
  const rows = tasks.map((t) => `
    <tr data-task="${esc(t.id)}">
      <td class="mono">${esc(t.id)}</td>
      <td>${esc(kindName(t.kind))}</td>
      <td>${esc(t.target)}${t.tag ? ` <span class="badge plain">${esc(t.tag)}</span>` : ""}</td>
      <td><span class="badge ${t.status}">${statusName(t.status)}</span></td>
      <td>${progressCell(t)}</td>
      <td class="num">${fmtTime(t.created)}</td>
    </tr>`).join("");
  return `<table><thead><tr><th>ID</th><th>类型</th><th>目标</th><th>状态</th><th>进度</th><th class="num">创建时间</th></tr></thead><tbody>${rows}</tbody></table>`;
}
function kindName(k) {
  return { backup: "文件备份", restore: "恢复", verify: "校验", "image-backup": "镜像备份", "image-restore": "镜像恢复" }[k] || k;
}
function statusName(s) { return { running: "运行中", done: "完成", error: "失败" }[s] || s; }
function progressCell(t) {
  if (t.status === "done") return `<span class="muted">完成</span>`;
  if (t.status === "error") return `<span class="error" title="${esc(t.error)}">${esc(t.error || "失败")}</span>`;
  const frac = t.frac >= 0 ? Math.round(t.frac * 100) : -1;
  const bar = frac >= 0
    ? `<div class="bar"><i style="width:${frac}%"></i></div>`
    : `<div class="bar indet"><i></i></div>`;
  return `${bar}<div class="muted" style="font-size:12px;margin-top:3px">${frac >= 0 ? frac + "% · " : ""}${esc(t.detail || "")}</div>`;
}
function bindTaskRows() {
  document.querySelectorAll("tr[data-task]").forEach((tr) => { tr.onclick = () => showTask(tr.dataset.task); });
}

async function showTask(id) {
  try {
    const { task } = await api("/api/tasks/" + encodeURIComponent(id));
    const res = task.result ? `<pre>${esc(JSON.stringify(task.result, null, 2))}</pre>` : "";
    const log = (task.log || []).map(esc).join("\n");
    openModal("任务 " + task.id, `
      <div class="kv">
        <b>类型</b><span>${esc(kindName(task.kind))}</span>
        <b>目标</b><span>${esc(task.target)}</span>
        <b>状态</b><span><span class="badge ${task.status}">${statusName(task.status)}</span></span>
        <b>进度</b><span>${esc(task.detail || "")}</span>
        <b>错误</b><span class="error">${esc(task.error || "")}</span>
      </div>
      ${res ? "<h4>结果</h4>" + res : ""}
      ${log ? "<h4>日志</h4><pre>" + log + "</pre>" : ""}`);
  } catch (e) { toast(e.message, true); }
}

function snapshotTable(list) {
  if (!list.length) return `<div class="empty">${ICON_EMPTY}<p>暂无快照。点击右上角"新建备份"开始。</p></div>`;
  const rows = list.map((s) => `
    <tr data-snap="${esc(s.id)}">
      <td class="mono">${esc(s.id)}</td>
      <td>${fmtTime(s.time)}</td>
      <td>${esc(s.host)}</td>
      <td>${esc(s.tag || "")}</td>
      <td class="num">${fmtNum(s.files)}</td>
      <td class="num">${fmtBytes(s.raw_size)}</td>
      <td>${s.file_errors ? `<span class="badge error">${s.file_errors} 个失败</span>` : `<span class="muted">0</span>`}</td>
    </tr>`).join("");
  return `<table><thead><tr><th>快照ID</th><th>时间</th><th>主机</th><th>标签</th><th class="num">文件数</th><th class="num">原始大小</th><th>读取失败</th></tr></thead><tbody>${rows}</tbody></table>`;
}
function bindSnapshotRows() {
  document.querySelectorAll("tr[data-snap]").forEach((tr) => { tr.onclick = () => showSnapshot(tr.dataset.snap); });
}

async function renderSnapshots(el) {
  const { snapshots } = await api("/api/snapshots");
  el.innerHTML = `<div class="panel"><h3>文件快照 <span class="muted">${snapshots.length} 个</span></h3>${snapshotTable(snapshots)}</div>`;
  bindSnapshotRows();
}

async function showSnapshot(id) {
  try {
    const d = await api("/api/snapshots/" + encodeURIComponent(id));
    const s = d.snapshot;
    const files = (d.files || []).map((f) =>
      `<tr><td class="mono">${esc(f.path)}</td><td class="num">${fmtNum(f.size)}</td><td>${fmtTime(f.mtime)}</td><td class="num">${(f.chunks || []).length}</td></tr>`).join("");
    const errs = (s.errors || []).map((e) => `<li>${esc(e.path)}：${esc(e.err)}</li>`).join("");
    openModal("快照 " + s.id, `
      <div class="kv">
        <b>主机 / 备份源</b><span>${esc(s.host)} · ${esc(s.source)}</span>
        <b>标签</b><span>${esc(s.tag || "")}</span>
        <b>时间</b><span>${fmtTime(s.time)}</span>
        <b>统计</b><span>文件 ${fmtNum(s.stats.files_scanned)}（变化 ${fmtNum(s.stats.files_changed)} / 复用 ${fmtNum(s.stats.files_unchanged)}），零块 ${fmtBytes(s.stats.zero_bytes)}，去重节省 ${fmtBytes(s.stats.bytes_dedup_saved)}</span>
      </div>
      ${errs ? `<h4>读取失败（${s.errors.length}）</h4><ul class="error">${errs}</ul>` : ""}
      <h4>文件清单${d.files_truncated ? "（前 500 条）" : ""}</h4>
      <table><thead><tr><th>路径</th><th class="num">大小</th><th>修改时间</th><th class="num">块数</th></tr></thead><tbody>${files}</tbody></table>`,
      `<button class="primary" id="m-restore">恢复此快照…</button>`);
    $("#m-restore").onclick = () => restoreDialog(s.id);
  } catch (e) { toast(e.message, true); }
}

function restoreDialog(snapID) {
  openModal("恢复快照", `
    <label class="field"><span>快照</span><input value="${esc(snapID)}" disabled></label>
    <label class="field"><span>目标目录</span><input id="m-dest" placeholder="例如 /srv/restore 或 D:\\restore"></label>
    <p class="muted">恢复只回写快照中存储的块；目标目录中已存在的符号链接会被拒绝（防写穿）。</p>`,
    `<button id="m-go" class="primary">开始恢复</button>`);
  $("#m-go").onclick = async () => {
    const dest = $("#m-dest").value.trim();
    if (!dest) { toast("请填写目标目录", true); return; }
    try {
      await api("/api/restores", { method: "POST", body: JSON.stringify({ snapshot_id: snapID, dest }) });
      closeModal(); toast("恢复任务已创建，可在任务页查看进度");
      setView("tasks");
    } catch (e) { toast(e.message, true); }
  };
}

async function renderImages(el) {
  const { images } = await api("/api/images");
  const rows = images.map((m) => `
    <tr data-img="${esc(m.id)}">
      <td class="mono">${esc(m.id)}</td><td>${fmtTime(m.time)}</td><td>${esc(m.host)}</td><td>${esc(m.tag || "")}</td>
      <td class="num">${fmtBytes(m.disk_size)}</td><td>${esc(m.layout.style)}${m.layout.full_disk_scan ? "（全盘扫描）" : ""}</td>
      <td class="num">${fmtBytes(imageStoredBytes(m))}</td>
    </tr>`).join("");
  el.innerHTML = `<div class="panel"><h3>镜像 <span class="muted">${images.length} 个</span></h3>
    ${images.length ? `<table><thead><tr><th>镜像ID</th><th>时间</th><th>主机</th><th>标签</th><th class="num">磁盘</th><th>布局</th><th class="num">有效数据</th></tr></thead><tbody>${rows}</tbody></table>`
      : `<div class="empty">${ICON_EMPTY}<p>暂无镜像。点击右上角"镜像备份"，选择磁盘或镜像文件开始。</p></div>`}</div>`;
  document.querySelectorAll("tr[data-img]").forEach((tr) => { tr.onclick = () => showImage(tr.dataset.img); });
}
function imageStoredBytes(m) {
  let n = 0;
  for (const e of m.extents || []) for (const c of e.chunks || []) n += c.raw_len || 0;
  return n;
}

async function showImage(id) {
  try {
    const { image: m } = await api("/api/images/" + encodeURIComponent(id));
    const parts = (m.layout.partitions || []).map((p) =>
      `<tr><td>${p.index}</td><td class="num">${fmtBytes(p.start_byte)} – ${fmtBytes(p.end_byte)}</td><td>${esc(p.type)}</td><td>${esc(p.name || "")}</td><td>${esc(p.collector || "整区采集")}</td></tr>`).join("");
    const notes = (m.notes || []).map((n) => `<li>${esc(n)}</li>`).join("");
    const st = m.stats;
    openModal("镜像 " + m.id, `
      <div class="kv">
        <b>源 / 主机</b><span>${esc(m.source)} · ${esc(m.host)}</span>
        <b>磁盘</b><span>${fmtBytes(m.disk_size)}，扇区 ${m.sector_size} B</span>
        <b>采集</b><span>读取 ${fmtBytes(st.bytes_read)} / 跳过空隙 ${fmtBytes(st.skipped_gap_bytes)} / 跳过空闲簇 ${fmtBytes(st.skipped_free_bytes)} / 零块 ${fmtBytes(st.zero_bytes)}</span>
        <b>块</b><span>新增 ${fmtNum(st.chunks_new)} / 复用 ${fmtNum(st.chunks_reused)}，落盘 ${fmtBytes(st.bytes_stored)}</span>
      </div>
      ${notes ? `<h4>注记</h4><ul>${notes}</ul>` : ""}
      <h4>分区</h4>
      <table><thead><tr><th>#</th><th>范围</th><th>类型</th><th>名称</th><th>采集器</th></tr></thead><tbody>${parts || `<tr><td colspan="5" class="muted">无分区表（全盘扫描）</td></tr>`}</tbody></table>`,
      `<button class="primary" id="m-img-restore">恢复此镜像…</button>`);
    $("#m-img-restore").onclick = () => imageRestoreDialog(m.id);
  } catch (e) { toast(e.message, true); }
}

function imageRestoreDialog(id) {
  openModal("恢复镜像", `
    <label class="field"><span>镜像</span><input value="${esc(id)}" disabled></label>
    <label class="field"><span>目标磁盘 / 文件</span><input id="m-dev" placeholder="例如 /dev/sda 或 \\\\.\\PhysicalDrive1"></label>
    <label class="check"><input type="checkbox" id="m-zf"> 显式清零分区内未存储区域（默认 thin 写入）</label>
    <p class="error">警告：目标磁盘原有数据将被覆盖，操作不可逆。</p>`,
    `<button id="m-go" class="primary">开始恢复</button>`);
  $("#m-go").onclick = async () => {
    const dev = $("#m-dev").value.trim();
    if (!dev) { toast("请填写目标磁盘", true); return; }
    if (!confirm(`确认将镜像恢复到 ${dev}？该磁盘原有数据将被覆盖！`)) return;
    try {
      await api("/api/image-restores", { method: "POST", body: JSON.stringify({ image_id: id, device: dev, zero_fill: $("#m-zf").checked }) });
      closeModal(); toast("镜像恢复任务已创建");
      setView("tasks");
    } catch (e) { toast(e.message, true); }
  };
}

async function renderTasks(el) {
  const { tasks } = await api("/api/tasks");
  el.innerHTML = `<div class="panel"><h3>任务 <span class="muted">最近 ${tasks.length} 个，2 秒自动刷新</span></h3>${taskTable(tasks)}</div>`;
  bindTaskRows();
}

async function renderHosts(el) {
  const { hosts } = await api("/api/hosts");
  const rows = hosts.map((h) => `
    <tr><td>${esc(h.host)}</td><td class="num">${fmtNum(h.snapshots)}</td><td class="num">${fmtNum(h.images)}</td>
    <td>${fmtTime(h.last_backup)}</td><td>${(h.sources || []).map(esc).join("<br>")}</td></tr>`).join("");
  el.innerHTML = `<div class="panel"><h3>主机 <span class="muted">${hosts.length} 台</span></h3>
    ${hosts.length ? `<table><thead><tr><th>主机</th><th class="num">快照</th><th class="num">镜像</th><th>最近备份</th><th>备份源</th></tr></thead><tbody>${rows}</tbody></table>`
      : `<div class="empty">${ICON_EMPTY}<p>暂无主机数据。完成一次备份后这里会出现记录。</p></div>`}</div>`;
}

/* ---------- 新建动作 ---------- */

$("#btn-backup").onclick = () => {
  openModal("新建文件备份", `
    <label class="field"><span>备份源目录</span><input id="m-src" placeholder="例如 /home/user/data 或 D:\\projects"></label>
    <label class="field"><span>标签（可选）</span><input id="m-tag" placeholder="例如 每日"></label>`,
    `<button id="m-go" class="primary">开始备份</button>`);
  $("#m-go").onclick = async () => {
    const src = $("#m-src").value.trim();
    if (!src) { toast("请填写备份源", true); return; }
    try {
      await api("/api/backups", { method: "POST", body: JSON.stringify({ source: src, tag: $("#m-tag").value.trim() }) });
      closeModal(); toast("备份任务已创建"); setView("tasks");
    } catch (e) { toast(e.message, true); }
  };
};

$("#btn-image-backup").onclick = () => {
  openModal("新建镜像备份", `
    <label class="field"><span>磁盘 / 镜像文件</span><input id="m-dev" placeholder="例如 /dev/sda 或 \\\\.\\PhysicalDrive1"></label>
    <label class="field"><span>标签（可选）</span><input id="m-tag"></label>
    <p class="muted">将解析 GPT/MBR 并跳过未分区空隙与空闲簇；运行中的系统建议先做快照或停机。</p>`,
    `<button id="m-go" class="primary">开始镜像备份</button>`);
  $("#m-go").onclick = async () => {
    const dev = $("#m-dev").value.trim();
    if (!dev) { toast("请填写磁盘/文件", true); return; }
    try {
      await api("/api/image-backups", { method: "POST", body: JSON.stringify({ device: dev, tag: $("#m-tag").value.trim() }) });
      closeModal(); toast("镜像备份任务已创建"); setView("tasks");
    } catch (e) { toast(e.message, true); }
  };
};

$("#btn-verify").onclick = () => {
  openModal("完整性校验", `
    <label class="field"><span>快照ID（留空 = 校验全仓库）</span><input id="m-snap" placeholder="例如 20261224-184503-bb26"></label>
    <p class="muted">逐块解压 + 重算 SHA-256；大仓库耗时较长，任务在后台执行。</p>`,
    `<button id="m-go" class="primary">开始校验</button>`);
  $("#m-go").onclick = async () => {
    try {
      await api("/api/verifies", { method: "POST", body: JSON.stringify({ snapshot_id: $("#m-snap").value.trim() }) });
      closeModal(); toast("校验任务已创建"); setView("tasks");
    } catch (e) { toast(e.message, true); }
  };
};

/* ---------- 轮询 ---------- */

function stopPoll() { if (state.poll) { clearInterval(state.poll); state.poll = null; } }
function startPoll() {
  stopPoll();
  state.poll = setInterval(async () => {
    try {
      if (state.view === "tasks" || state.view === "overview") render();
    } catch (e) { /* 轮询失败静默，下次重试 */ }
  }, 2000);
}

/* ---------- 启动 ---------- */

async function boot() {
  try {
    const info = await api("/api/info");
    $("#foot-version").textContent = "v" + (info.version || "?");
    showApp();
    setView("overview");
    startPoll();
  } catch (e) {
    showLogin();
  }
}

if (state.token) boot(); else showLogin();
