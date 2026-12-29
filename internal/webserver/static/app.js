/* sysos_backup Web 控制台（原生 JS，零构建依赖） */
"use strict";

const $ = (sel) => document.querySelector(sel);
const state = { token: localStorage.getItem("sb_token") || "", view: "overview", poll: null, agents: [], agentsEnabled: false, mtlsAddr: "", license: null };
const snapCache = {}; // 快照行缓存（远程恢复点的详情弹窗用行数据，无需再拉取）
const imgCache = {};  // 镜像行 remote 标记缓存

const SUBS = {
  overview: "仓库总览与最近活动",
  snapshots: "文件备份的恢复点（快照，含各节点远程备份）",
  images: "操作系统整机备份的恢复点（块级镜像）",
  tasks: "备份 / 恢复 / 校验任务的实时进度",
  schedules: "定时备份策略（文件备份与整机镜像）",
  hosts: "节点管理：文件备份与整机备份分开呈现，支持还原到其他节点",
  notify: "失败告警与成功通知的外发渠道",
  settings: "加密状态、许可与账户管理",
};
const TITLES = { overview: "概览", snapshots: "文件备份", images: "整机备份", tasks: "任务", schedules: "调度", hosts: "节点", notify: "通知", settings: "设置" };

/* ---------- 基础 ---------- */
function esc(s) {
  return String(s ?? "").replace(/[&<>"']/g, (c) => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" }[c]));
}
function fmtTime(v) {
  if (!v) return "—";
  // 兼容两种来源：Go time.Time 的 ISO 字符串、UnixNano 数字。
  const d = typeof v === "string" ? new Date(v) : new Date(Number(v) / 1e6);
  if (isNaN(d.getTime())) return "—";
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
function modeName(m) {
  return { full: "完全", incremental: "增量", differential: "累计增量" }[m] || "—";
}
function modeBadge(m) {
  const cls = { full: "done", incremental: "", differential: "plain" }[m] ?? "plain";
  return `<span class="badge ${cls}">${modeName(m)}</span>`;
}

/* 执行主机下拉：本机 + 在线 agent（fetch 保证新鲜） */
async function hostOptions(allowLocal) {
  let agents = [];
  try { agents = (await api("/api/agents")).agents || []; } catch (e) { /* 未启用 */ }
  state.agents = agents;
  const opts = allowLocal ? `<option value="">本机（控制台仓库）</option>` : "";
  return opts + agents.map((a) => `<option value="${esc(a.host)}">${esc(a.host)}${a.busy ? "（忙碌）" : ""}</option>`).join("");
}

const ICON_EMPTY = `<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.5"><path d="M21 8v13H3V8"/><path d="M1 3h22v5H1z"/><path d="M10 12h4"/></svg>`;
const wrap = (html) => `<div class="table-wrap">${html}</div>`;

async function api(path, opts = {}) {
  const headers = { "Content-Type": "application/json", ...(opts.headers || {}) };
  if (state.token) headers["Authorization"] = "Bearer " + state.token;
  const res = await fetch(path, { ...opts, headers });
  if (res.status === 401) { logout(); throw new Error("会话过期，请重新登录"); }
  const body = await res.json().catch(() => ({}));
  // 许可封锁：功能接口 403 license_required → 弹激活门。
  if (res.status === 403 && body.license_required) showLicenseGate(body.error || "许可不可用");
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
function showLogin() { $("#login").classList.remove("hidden"); $("#app").classList.add("hidden"); $("#license-gate").classList.add("hidden"); stopPoll(); }
function showApp() { $("#login").classList.add("hidden"); $("#license-gate").classList.add("hidden"); $("#app").classList.remove("hidden"); }
async function doLogin() {
  const user = $("#login-user").value.trim();
  const pass = $("#login-pass").value;
  if (!user || !pass) { toast("请输入管理员账号与口令", true); return; }
  try {
    const r = await api("/api/login", { method: "POST", body: JSON.stringify({ username: user, password: pass }) });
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
function logout() { state.token = ""; localStorage.removeItem("sb_token"); showLogin(); }
$("#login-btn").onclick = doLogin;
$("#login-pass").addEventListener("keydown", (e) => { if (e.key === "Enter") doLogin(); });
$("#logout").onclick = logout;

/* ---------- 视图路由 ---------- */
function setView(v) {
  state.view = v;
  document.querySelectorAll(".sidebar nav a").forEach((a) => a.classList.toggle("active", a.dataset.view === v));
  $("#page-title").textContent = TITLES[v];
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
    else if (state.view === "schedules") await renderSchedules(el);
    else if (state.view === "hosts") await renderHosts(el);
    else if (state.view === "notify") await renderNotify(el);
    else if (state.view === "settings") await renderSettings(el);
  } catch (e) {
    el.innerHTML = `<div class="panel"><div class="empty">${ICON_EMPTY}<p class="error">加载失败：${esc(e.message)}</p></div></div>`;
  }
}

function statCard(k, v, sub, cls) {
  return `<div class="card ${cls || ""}"><div class="k">${esc(k)}</div><div class="v">${v}${sub ? ` <small>${esc(sub)}</small>` : ""}</div></div>`;
}

/* ---------- 概览 ---------- */
async function renderOverview(el) {
  const o = await api("/api/overview");
  $("#foot-version").textContent = "v" + (o.version || "?");
  const running = o.tasks?.running ?? 0;
  const alerts = o.alerts || [];
  el.innerHTML = `
    <div class="cards">
      ${statCard("仓库占用", fmtBytes(o.repo.disk_bytes), `${fmtNum(o.repo.chunks)} 块`)}
      ${o.disk && o.disk.total ? statCard("磁盘水位", (o.disk.used_percent ?? "?") + "%", `剩余 ${fmtBytes(o.disk.free)}`, o.disk.used_percent >= 85 ? "alert" : "") : ""}
      ${statCard("文件快照", fmtNum(o.snapshots.count), o.snapshots.latest ? "最近 " + fmtTime(o.snapshots.latest) : "暂无")}
      ${statCard("镜像", fmtNum(o.images.count), o.images.latest ? "最近 " + fmtTime(o.images.latest) : "暂无")}
      ${statCard("运行中任务", fmtNum(running), running ? "见任务页" : "", running ? "" : "")}
      ${statCard("参与主机", fmtNum((o.hosts || []).length))}
      ${state.agentsEnabled ? statCard("在线 agent", fmtNum(state.agents.length), state.agents.length ? "可派发任务" : "暂无接入") : ""}
      ${statCard("告警", fmtNum(alerts.length), alerts.length ? "最近失败见下" : "", alerts.length ? "alert" : "")}
    </div>
    ${alerts.length ? `<div class="panel"><h3>最近告警 <span class="muted">任务失败记录</span></h3>${wrap(alertTable(alerts.slice(0, 8)))}</div>` : ""}
    <div class="panel"><h3>最近任务 <span class="muted">点击行查看进度与日志</span></h3>${wrap(taskTable(o.tasks_recent || []))}</div>
    <div class="panel"><h3>最近快照 <span class="muted">点击行查看文件清单</span></h3>${wrap(snapshotTable((o.snapshots_recent || []).slice(0, 8)))}</div>`;
  bindTaskRows();
  bindSnapshotRows();
}

function alertTable(list) {
  return `<table><thead><tr><th>时间</th><th>类型</th><th>目标</th><th>错误</th></tr></thead><tbody>${
    list.map((a) => `<tr><td>${fmtTime(a.time)}</td><td>${esc(kindName(a.kind))}</td><td class="wrap">${esc(a.target)}</td><td class="wrap error">${esc(a.err)}</td></tr>`).join("")
  }</tbody></table>`;
}

/* ---------- 任务 ---------- */
function kindName(k) {
  return { backup: "文件备份", restore: "恢复", verify: "校验", "image-backup": "镜像备份", "image-restore": "镜像恢复", "image-verify": "镜像校验", gc: "孤儿块回收", capacity: "容量告警", anomaly: "异常检测" }[k] || k;
}

// retainText 汇总一条策略的保留规则（表格展示）。
function retainText(sc) {
  const parts = [];
  if (sc.retain_keep) parts.push(sc.retain_keep + " 份");
  if (sc.keep_daily) parts.push("日 " + sc.keep_daily);
  if (sc.keep_weekly) parts.push("周 " + sc.keep_weekly);
  if (sc.keep_monthly) parts.push("月 " + sc.keep_monthly);
  if (sc.keep_yearly) parts.push("年 " + sc.keep_yearly);
  return parts.length ? parts.join(" + ") : "—";
}
function statusName(s) { return { running: "运行中", done: "完成", error: "失败" }[s] || s; }
function progressCell(t) {
  if (t.status === "done") return `<span class="muted">完成</span>`;
  if (t.status === "error") return `<span class="error" title="${esc(t.error)}">${esc(t.error || "失败")}</span>`;
  const frac = t.frac >= 0 ? Math.round(t.frac * 100) : -1;
  const bar = frac >= 0 ? `<div class="bar"><i style="width:${frac}%"></i></div>` : `<div class="bar indet"><i></i></div>`;
  return `${bar}<div class="muted" style="font-size:12px;margin-top:3px">${frac >= 0 ? frac + "% · " : ""}${esc(t.detail || "")}</div>`;
}
function taskTable(tasks) {
  if (!tasks.length) return `<div class="empty">${ICON_EMPTY}<p>暂无任务。点击右上角"新建备份"开始。</p></div>`;
  return `<table><thead><tr><th>ID</th><th>类型</th><th>目标</th><th>状态</th><th>进度</th><th class="num">创建时间</th></tr></thead><tbody>${
    tasks.map((t) => `<tr data-task="${esc(t.id)}"><td class="mono">${esc(t.id)}</td><td>${esc(kindName(t.kind))}</td>
      <td class="wrap">${esc(t.target)}${t.tag ? ` <span class="badge plain">${esc(t.tag)}</span>` : ""}</td>
      <td><span class="badge ${t.status}">${statusName(t.status)}</span></td><td>${progressCell(t)}</td>
      <td class="num">${fmtTime(t.created)}</td></tr>`).join("")
  }</tbody></table>`;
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
      <div class="kv"><b>类型</b><span>${esc(kindName(task.kind))}</span><b>目标</b><span>${esc(task.target)}</span>
      <b>状态</b><span><span class="badge ${task.status}">${statusName(task.status)}</span></span>
      <b>进度</b><span>${esc(task.detail || "")}</span><b>错误</b><span class="error">${esc(task.error || "")}</span></div>
      ${res ? "<h4>结果</h4>" + res : ""}${log ? "<h4>日志</h4><pre>" + log + "</pre>" : ""}`);
  } catch (e) { toast(e.message, true); }
}
async function renderTasks(el) {
  const tasks = (await api("/api/tasks")).tasks || [];
  el.innerHTML = `<div class="panel"><h3>任务 <span class="muted">最近 ${tasks.length} 个，2 秒自动刷新</span></h3>${wrap(taskTable(tasks))}</div>`;
  bindTaskRows();
}

/* ---------- 快照 ---------- */
function snapshotTable(list) {
  if (!list.length) return `<div class="empty">${ICON_EMPTY}<p>暂无快照。点击右上角"新建备份"开始。</p></div>`;
  list.forEach((s) => { snapCache[s.id] = s; });
  return `<table><thead><tr><th>快照ID</th><th>时间</th><th>主机</th><th>模式</th><th>标签</th><th class="num">文件数</th><th class="num">原始大小</th><th>读取失败</th></tr></thead><tbody>${
    list.map((s) => `<tr data-snap="${esc(s.id)}"><td class="mono">${esc(s.id)}${s.remote ? ` <span class="badge plain">远程</span>` : ""}</td><td>${fmtTime(s.time)}</td>
      <td>${esc(s.host)}</td><td>${modeBadge(s.mode)}</td><td>${esc(s.tag || "")}</td><td class="num">${fmtNum(s.files)}</td>
      <td class="num">${fmtBytes(s.raw_size)}</td>
      <td>${s.file_errors ? `<span class="badge error">${s.file_errors} 个失败</span>` : `<span class="muted">0</span>`}</td></tr>`).join("")
  }</tbody></table>`;
}
function bindSnapshotRows() {
  document.querySelectorAll("tr[data-snap]").forEach((tr) => {
    tr.onclick = () => {
      const row = snapCache[tr.dataset.snap];
      if (row && row.remote) showRemoteSnapshot(row);
      else showSnapshot(tr.dataset.snap);
    };
  });
}
async function renderSnapshots(el) {
  const snapshots = (await api("/api/snapshots")).snapshots || [];
  el.innerHTML = `<div class="panel"><h3>文件快照 <span class="muted">${snapshots.length} 个（含 agent 远程备份）</span></h3>${wrap(snapshotTable(snapshots))}</div>`;
  bindSnapshotRows();
}
async function showSnapshot(id) {
  try {
    const d = await api("/api/snapshots/" + encodeURIComponent(id));
    const s = d.snapshot;
    const files = (d.files || []).map((f) =>
      `<tr><td class="wrap">${esc(f.path)}</td><td class="num">${fmtNum(f.size)}</td><td>${fmtTime(f.mtime)}</td><td class="num">${(f.chunks || []).length}</td></tr>`).join("");
    const errs = (s.errors || []).map((e) => `<li>${esc(e.path)}：${esc(e.err)}</li>`).join("");
    const locked = s.locked_until && s.locked_until > Date.now() * 1e6;
    openModal("快照 " + s.id, `
      <div class="kv"><b>主机 / 备份源</b><span>${esc(s.host)} · ${esc(s.source)}</span><b>标签</b><span>${esc(s.tag || "")}</span>
      <b>时间</b><span>${fmtTime(s.time)}</span>
      <b>锁定</b><span>${locked ? `<span class="badge done">已锁定至 ${fmtTime(s.locked_until)}</span>（删除与保留裁剪会被拒绝）` : "未锁定"}</span>
      <b>统计</b><span>文件 ${fmtNum(s.stats.files_scanned)}（变化 ${fmtNum(s.stats.files_changed)} / 复用 ${fmtNum(s.stats.files_unchanged)}），零块 ${fmtBytes(s.stats.zero_bytes)}，去重节省 ${fmtBytes(s.stats.bytes_dedup_saved)}</span></div>
      ${errs ? `<h4>读取失败（${s.errors.length}）</h4><ul class="error">${errs}</ul>` : ""}
      <h4>文件清单${d.files_truncated ? "（前 500 条）" : ""}</h4>
      ${wrap(`<table><thead><tr><th>路径</th><th class="num">大小</th><th>修改时间</th><th class="num">块数</th></tr></thead><tbody>${files}</tbody></table>`)}`,
      `<button id="m-lock">锁定…</button><button id="m-del-snap" class="danger">删除恢复点</button><button class="primary" id="m-restore">恢复此快照…</button>`);
    $("#m-lock").onclick = () => lockDialog(s.id, s.locked_until);
    $("#m-restore").onclick = () => restoreDialog(s.id);
    $("#m-del-snap").onclick = async () => {
      if (!confirm(`确认删除快照 ${s.id}？其块将成为孤儿块，运行 GC 前数据仍在盘上。`)) return;
      try {
        await api("/api/snapshots/" + encodeURIComponent(s.id), { method: "DELETE" });
        closeModal(); toast("快照已删除；GC 清理可回收空间");
        render();
      } catch (e) { toast(e.message, true); }
    };
  } catch (e) { toast(e.message, true); }
}
// lockDialog 快照锁定/解锁（删除保护，防勒索/防误删阶段一）。
function lockDialog(id, lockedUntil) {
  const now = Date.now() * 1e6;
  const locked = lockedUntil && lockedUntil > now;
  openModal("快照锁定（删除保护）", `
    ${locked ? `<p class="muted">当前已锁定：锁定期内删除与保留裁剪都会被拒绝。</p>` : ""}
    <label class="field"><span>锁定至（日期 或 日期+时间）</span><input id="m-until" placeholder="例如 2027-01-01 或 2027-01-01 12:00"></label>
    <p class="muted">锁定期内任何入口（删除按钮 / 保留策略 / CLI）都无法删除该恢复点；
    过期后自动恢复可删除，无需手动解锁。</p>`,
    `${locked ? `<button id="m-unlock">解锁</button>` : ""}<button class="primary" id="m-lock-go">${locked ? "更新锁定" : "锁定"}</button>`);
  $("#m-lock-go").onclick = async () => {
    const until = $("#m-until").value.trim();
    if (!until) { toast("请填写锁定到期时间", true); return; }
    try {
      await api(`/api/snapshots/${encodeURIComponent(id)}/lock`, { method: "POST", body: JSON.stringify({ until }) });
      closeModal(); toast("快照已锁定"); render();
    } catch (e) { toast(e.message, true); }
  };
  const un = $("#m-unlock");
  if (un) un.onclick = async () => {
    try {
      await api(`/api/snapshots/${encodeURIComponent(id)}/lock`, { method: "POST", body: JSON.stringify({ unlock: true }) });
      closeModal(); toast("快照已解锁"); render();
    } catch (e) { toast(e.message, true); }
  };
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

/* 远程恢复点（agent 备份产生）：文档是服务端密文，控制台只见索引；
   恢复必须派发到某台在线主机执行——这正是"还原到其他地方"。 */
function showRemoteSnapshot(row) {
  openModal("快照 " + row.id + "（远程）", `
    <div class="kv"><b>主机 / 备份源</b><span>${esc(row.host)} · ${esc(row.source)}</span>
    <b>模式 / 标签</b><span>${modeBadge(row.mode)} ${esc(row.tag || "")}</span>
    <b>时间</b><span>${fmtTime(row.time)}</span>
    <b>规模</b><span>文件 ${fmtNum(row.files)}，原始大小 ${fmtBytes(row.raw_size)}</span></div>
    <p class="muted">该恢复点由 agent 备份，快照文档在服务端以密文保存（E2E），
    控制台仅展示索引元数据。恢复需派发到一台在线主机执行。</p>`,
    `<button class="primary" id="m-restore">恢复到主机…</button>`);
  $("#m-restore").onclick = () => remoteRestoreDialog(row.id);
}
async function remoteRestoreDialog(snapID) {
  const hosts = await hostOptions(false);
  if (!hosts) { toast("没有在线 agent：请先在「主机」页接入并启动", true); return; }
  openModal("恢复快照到主机", `
    <label class="field"><span>快照</span><input value="${esc(snapID)}" disabled></label>
    <label class="field"><span>执行主机</span><select id="m-host">${hosts}</select></label>
    <label class="field"><span>目标目录</span><input id="m-dest" placeholder="该主机上的目录，例如 /srv/restore"></label>
    <p class="muted">任务将派发到所选主机的常驻 agent 执行，进度见任务页。</p>`,
    `<button id="m-go" class="primary">派发恢复</button>`);
  $("#m-go").onclick = async () => {
    const host = $("#m-host").value, dest = $("#m-dest").value.trim();
    if (!dest) { toast("请填写目标目录", true); return; }
    try {
      await api("/api/dispatch", { method: "POST", body: JSON.stringify({ kind: "restore", host, snapshot_id: snapID, dest }) });
      closeModal(); toast("恢复任务已派发，可在任务页查看进度");
      setView("tasks");
    } catch (e) { toast(e.message, true); }
  };
}

/* ---------- 镜像 ---------- */
async function renderImages(el) {
  const d = await api("/api/images");
  const images = [...(d.images || []), ...(d.remote_images || []).map((m) => ({ ...m, __remote: true }))];
  images.forEach((m) => { imgCache[m.id] = !!m.__remote; });
  const rows = images.map((m) => `<tr data-img="${esc(m.id)}"><td class="mono">${esc(m.id)}${m.__remote ? ` <span class="badge plain">远程</span>` : ""}</td><td>${fmtTime(m.time)}</td>
    <td>${esc(m.host)}</td><td>${esc(m.tag || "")}</td><td class="num">${fmtBytes(m.disk_size)}</td>
    <td>${esc(m.layout.style)}${m.layout.full_disk_scan ? "（全盘扫描）" : ""}</td><td class="num">${fmtBytes(imageStoredBytes(m))}</td></tr>`).join("");
  el.innerHTML = `<div class="panel"><h3>镜像 <span class="muted">${images.length} 个（含 agent 远程镜像）</span>
      <button id="btn-verify-all-img">校验全部镜像</button></h3>
    ${images.length ? wrap(`<table><thead><tr><th>镜像ID</th><th>时间</th><th>主机</th><th>标签</th><th class="num">磁盘</th><th>布局</th><th class="num">有效数据</th></tr></thead><tbody>${rows}</tbody></table>`)
      : `<div class="empty">${ICON_EMPTY}<p>暂无镜像。点击右上角"镜像备份"，选择磁盘或镜像文件开始。</p></div>`}</div>`;
  document.querySelectorAll("tr[data-img]").forEach((tr) => { tr.onclick = () => showImage(tr.dataset.img); });
  $("#btn-verify-all-img").onclick = async () => {
    try {
      await api("/api/image-verifies", { method: "POST", body: JSON.stringify({}) });
      toast("镜像校验任务已创建"); setView("tasks");
    } catch (e) { toast(e.message, true); }
  };
}
function imageStoredBytes(m) {
  let n = 0;
  for (const e of m.extents || []) for (const c of e.chunks || []) n += c.raw_len || 0;
  return n;
}
async function showImage(id) {
  try {
    const { image: m, remote } = await api("/api/images/" + encodeURIComponent(id));
    const parts = (m.layout.partitions || []).map((p) =>
      `<tr><td>${p.index}</td><td class="num">${fmtBytes(p.start_byte)} – ${fmtBytes(p.end_byte)}</td><td>${esc(p.type)}</td><td>${esc(p.name || "")}</td><td>${esc(p.collector || "整区采集")}</td></tr>`).join("");
    const notes = (m.notes || []).map((n) => `<li>${esc(n)}</li>`).join("");
    const st = m.stats;
    openModal("镜像 " + m.id, `
      <div class="kv"><b>源 / 主机</b><span>${esc(m.source)} · ${esc(m.host)}</span>
      <b>磁盘</b><span>${fmtBytes(m.disk_size)}，扇区 ${m.sector_size} B</span>
      <b>采集</b><span>读取 ${fmtBytes(st.bytes_read)} / 跳过空隙 ${fmtBytes(st.skipped_gap_bytes)} / 跳过空闲簇 ${fmtBytes(st.skipped_free_bytes)} / 零块 ${fmtBytes(st.zero_bytes)}</span>
      <b>块</b><span>新增 ${fmtNum(st.chunks_new)} / 复用 ${fmtNum(st.chunks_reused)}，落盘 ${fmtBytes(st.bytes_stored)}</span></div>
      ${notes ? `<h4>注记</h4><ul>${notes}</ul>` : ""}
      <h4>分区</h4>${wrap(`<table><thead><tr><th>#</th><th>范围</th><th>类型</th><th>名称</th><th>采集器</th></tr></thead><tbody>${parts || `<tr><td colspan="5" class="muted">无分区表（全盘扫描）</td></tr>`}</tbody></table>`)}`,
      `${remote ? "" : `<button id="m-img-verify">校验完整性</button><button id="m-img-del" class="danger">删除镜像</button>`}<button class="primary" id="m-img-restore">恢复此镜像…</button>`);
    $("#m-img-restore").onclick = () => imageRestoreDialog(m.id, !!remote);
    const vBtn = $("#m-img-verify");
    if (vBtn) vBtn.onclick = async () => {
      try {
        await api("/api/image-verifies", { method: "POST", body: JSON.stringify({ image_id: m.id }) });
        closeModal(); toast("镜像校验任务已创建"); setView("tasks");
      } catch (e) { toast(e.message, true); }
    };
    const dBtn = $("#m-img-del");
    if (dBtn) dBtn.onclick = async () => {
      if (!confirm(`确认删除镜像 ${m.id}？其块将成为孤儿块，运行 GC 前数据仍在盘上。`)) return;
      try {
        await api("/api/images/" + encodeURIComponent(m.id), { method: "DELETE" });
        closeModal(); toast("镜像已删除；运行 GC 清理可回收空间");
        render();
      } catch (e) { toast(e.message, true); }
    };
  } catch (e) { toast(e.message, true); }
}
async function imageRestoreDialog(id, remote) {
  // 远程镜像（agent 备份产生，块在服务端）：恢复必须派发到在线主机；
  // 本地镜像：在本机恢复。
  let hostField = "";
  if (remote) {
    const hosts = await hostOptions(false);
    if (!hosts) { toast("没有在线 agent：请先在「主机」页接入并启动", true); return; }
    hostField = `<label class="field"><span>执行主机</span><select id="m-host">${hosts}</select></label>`;
  }
  openModal("恢复镜像" + (remote ? "到主机" : ""), `
    <label class="field"><span>镜像</span><input value="${esc(id)}" disabled></label>
    ${hostField}
    <label class="field"><span>目标磁盘 / 文件</span><input id="m-dev" placeholder="例如 /dev/sda 或 \\\\.\\PhysicalDrive1"></label>
    <label class="check"><input type="checkbox" id="m-zf"> 显式清零分区内未存储区域（默认 thin 写入）</label>
    <p class="error">警告：目标磁盘原有数据将被覆盖，操作不可逆。</p>`,
    `<button id="m-go" class="primary">${remote ? "派发恢复" : "开始恢复"}</button>`);
  $("#m-go").onclick = async () => {
    const dev = $("#m-dev").value.trim();
    if (!dev) { toast("请填写目标磁盘", true); return; }
    const host = $("#m-host") ? $("#m-host").value : "";
    if (remote && !host) { toast("请选择执行主机", true); return; }
    if (!confirm(`确认将镜像恢复到 ${host ? host + " 的 " : ""}${dev}？该磁盘原有数据将被覆盖！`)) return;
    try {
      if (remote) {
        await api("/api/dispatch", { method: "POST", body: JSON.stringify({ kind: "image-restore", host, image_id: id, dest: dev, zero_fill: $("#m-zf").checked }) });
      } else {
        await api("/api/image-restores", { method: "POST", body: JSON.stringify({ image_id: id, device: dev, zero_fill: $("#m-zf").checked }) });
      }
      closeModal(); toast(remote ? "镜像恢复任务已派发" : "镜像恢复任务已创建");
      setView("tasks");
    } catch (e) { toast(e.message, true); }
  };
}

/* ---------- 调度 ---------- */
async function renderSchedules(el) {
  const schedules = (await api("/api/schedules")).schedules || [];
  const rows = schedules.map((sc) => {
    const when = sc.interval_sec ? `每 ${sc.interval_sec >= 3600 ? (sc.interval_sec / 3600) + " 小时" : (sc.interval_sec / 60) + " 分钟"}` : `每日 ${sc.daily_at}`;
    const isImg = sc.type === "image";
    return `<tr>
      <td>${esc(sc.name)}</td>
      <td><span class="badge ${isImg ? "" : "plain"}">${isImg ? "整机镜像" : "文件"}</span></td>
      <td class="wrap">${esc(isImg ? sc.device : sc.source)}</td>
      <td>${isImg ? "—" : modeBadge(sc.mode)}</td>
      <td>${sc.host ? esc(sc.host) : "本机"}</td>
      <td>${retainText(sc)}</td>
      <td>${esc(when)}</td>
      <td><span class="badge ${sc.enabled ? "done" : "plain"}">${sc.enabled ? "启用" : "停用"}</span></td>
      <td>${fmtTime(sc.last_run)}</td>
      <td>${!isImg && !sc.host ? `<button data-preview="${esc(sc.id)}">模拟</button>` : ""}
          <button data-toggle="${esc(sc.id)}" data-on="${sc.enabled ? "0" : "1"}">${sc.enabled ? "停用" : "启用"}</button>
          <button data-del="${esc(sc.id)}">删除</button></td></tr>`;
  }).join("");
  el.innerHTML = `<div class="panel"><h3>定时备份策略 <span class="muted">${schedules.length} 条</span>
      <button class="primary" id="btn-new-sched">＋ 新建策略</button></h3>
    ${schedules.length ? wrap(`<table><thead><tr><th>名称</th><th>类型</th><th>目标</th><th>模式</th><th>执行主机</th><th>保留</th><th>周期</th><th>状态</th><th>上次执行</th><th>操作</th></tr></thead><tbody>${rows}</tbody></table>`)
      : `<div class="empty">${ICON_EMPTY}<p>暂无策略。点击"新建策略"让文件备份或整机镜像备份自动跑起来。</p></div>`}</div>`;
  $("#btn-new-sched").onclick = newSchedDialog;
  document.querySelectorAll("[data-preview]").forEach((b) => {
    b.onclick = () => showSchedulePreview(b.dataset.preview);
  });
  document.querySelectorAll("[data-toggle]").forEach((b) => {
    b.onclick = async () => {
      try {
        await api(`/api/schedules/${b.dataset.toggle}/toggle`, { method: "POST", body: JSON.stringify({ enabled: b.dataset.on === "1" }) });
        render();
      } catch (e) { toast(e.message, true); }
    };
  });
  document.querySelectorAll("[data-del]").forEach((b) => {
    b.onclick = async () => {
      if (!confirm("确认删除该策略？")) return;
      try {
        const res = await fetch(`/api/schedules/${b.dataset.del}`, { method: "DELETE", headers: { Authorization: "Bearer " + state.token } });
        if (!res.ok) throw new Error((await res.json()).error || res.status);
        render();
      } catch (e) { toast(e.message, true); }
    };
  });
}
// showSchedulePreview 模拟保留策略：列出将删除的恢复点（不执行）。
async function showSchedulePreview(id) {
  try {
    const r = await api(`/api/schedules/${encodeURIComponent(id)}/preview`, { method: "POST", body: "{}" });
    const rows = (r.would_delete || []).map((s) =>
      `<tr><td class="mono">${esc(s.id)}</td><td>${fmtTime(s.time)}</td><td>${modeName(s.mode)}</td>
       <td>${esc(s.tag || "")}</td><td class="num">${fmtNum(s.files)}</td><td class="num">${fmtBytes(s.raw_size)}</td></tr>`).join("");
    openModal("保留策略模拟", `
      <div class="kv"><b>备份源</b><span class="wrap">${esc(r.source)}</span><b>规则</b><span>${esc(r.summary)}</span>
      <b>结果</b><span>共 ${r.total} 个恢复点，保留 ${r.kept} 个，<span class="error">将删除 ${(r.would_delete || []).length} 个</span></span></div>
      ${r.protected ? `<div class="kv"><b>锁定保护</b><span>${r.protected} 个（锁定期内不参与裁剪）</span></div>` : ""}
      ${rows ? `<h4>将删除（实际执行发生在下次策略运行时）</h4>${wrap(`<table><thead><tr><th>快照ID</th><th>时间</th><th>模式</th><th>标签</th><th class="num">文件数</th><th class="num">原始大小</th></tr></thead><tbody>${rows}</tbody></table>`)}`
        : `<p class="muted">当前没有会被删除的恢复点。</p>`}`);
  } catch (e) { toast(e.message, true); }
}

async function newSchedDialog() {
  const hosts = await hostOptions(true);
  openModal("新建定时策略", `
    <label class="field"><span>名称</span><input id="m-name" placeholder="例如 每日增量 / 每周整机"></label>
    <label class="field"><span>策略类型</span>
      <select id="m-stype"><option value="file">文件备份</option><option value="image">整机镜像备份</option></select></label>
    <div id="m-file-fields">
      <label class="field"><span>备份源目录</span><input id="m-src" placeholder="例如 /home/user/data"></label>
      <label class="field"><span>备份模式</span><select id="m-smode">
        <option value="incremental">增量（相对上一个快照，默认）</option>
        <option value="full">完全（读取全部，块仍去重）</option>
        <option value="differential">累计增量（相对最近完全备份）</option>
      </select></label>
    </div>
    <div id="m-image-fields" class="hidden">
      <label class="field"><span>磁盘 / 镜像文件</span><input id="m-sdev" placeholder="例如 /dev/sda 或 \\DiskImage.img"></label>
      <p class="muted">运行中的系统做镜像属崩溃一致性，建议配合快照或停机窗口。</p>
    </div>
    <label class="field"><span>执行主机</span><select id="m-shost">${hosts}</select></label>
    <div id="m-retain-wrap">
      <label class="field"><span>保留最近 N 份</span><input id="m-retain" type="number" value="0" min="0"></label>
      <div class="grid">
        <label class="field"><span>每日</span><input id="m-kd" type="number" value="0" min="0"></label>
        <label class="field"><span>每周</span><input id="m-kw" type="number" value="0" min="0"></label>
        <label class="field"><span>每月</span><input id="m-km" type="number" value="0" min="0"></label>
        <label class="field"><span>每年</span><input id="m-ky" type="number" value="0" min="0"></label>
      </div>
      <p class="muted">GFS 分级保留：每条规则在各自时间桶内只留最新一份、最多留最近 K 个桶
      （空桶不占名额）；恢复点被任一规则选中即存活，多余的自动删除并回收空间。
      0 = 不启用；仅对本机文件备份生效。保存后可在列表行点「模拟」预览将删除哪些。</p>
    </div>
    <label class="field"><span>标签（可选）</span><input id="m-tag"></label>
    <label class="field"><span>触发方式</span>
      <select id="m-trig"><option value="interval">固定间隔</option><option value="daily">每日定点</option></select></label>
    <div id="m-interval"><label class="field"><span>间隔（分钟）</span><input id="m-min" type="number" value="60" min="1"></label></div>
    <div id="m-daily" class="hidden"><label class="field"><span>时间（HH:MM，本地时区）</span><input id="m-time" placeholder="02:30"></label></div>`,
    `<button id="m-go" class="primary">创建</button>`);
  const syncType = () => {
    const isImg = $("#m-stype").value === "image";
    $("#m-file-fields").classList.toggle("hidden", isImg);
    $("#m-image-fields").classList.toggle("hidden", !isImg);
    syncRetain();
  };
  const syncRetain = () => {
    // 保留份数仅对本机文件备份有意义
    const show = $("#m-stype").value !== "image" && !$("#m-shost").value;
    $("#m-retain-wrap").classList.toggle("hidden", !show);
  };
  $("#m-stype").onchange = syncType;
  $("#m-shost").onchange = syncRetain;
  syncType();
  $("#m-trig").onchange = () => {
    $("#m-interval").classList.toggle("hidden", $("#m-trig").value !== "interval");
    $("#m-daily").classList.toggle("hidden", $("#m-trig").value !== "daily");
  };
  $("#m-go").onclick = async () => {
    const body = { name: $("#m-name").value.trim(), type: $("#m-stype").value, tag: $("#m-tag").value.trim() };
    if (!body.name) { toast("请填写名称", true); return; }
    if (body.type === "image") {
      body.device = $("#m-sdev").value.trim();
      if (!body.device) { toast("请填写磁盘/镜像文件", true); return; }
    } else {
      body.source = $("#m-src").value.trim();
      body.mode = $("#m-smode").value;
      if (!body.source) { toast("请填写备份源", true); return; }
    }
    const host = $("#m-shost").value;
    if (host) body.host = host;
    else if (body.type !== "image") {
      body.retain_keep = parseInt($("#m-retain").value, 10) || 0;
      body.keep_daily = parseInt($("#m-kd").value, 10) || 0;
      body.keep_weekly = parseInt($("#m-kw").value, 10) || 0;
      body.keep_monthly = parseInt($("#m-km").value, 10) || 0;
      body.keep_yearly = parseInt($("#m-ky").value, 10) || 0;
    }
    if ($("#m-trig").value === "interval") body.interval_sec = (parseInt($("#m-min").value, 10) || 0) * 60;
    else body.daily_at = $("#m-time").value.trim();
    try {
      await api("/api/schedules", { method: "POST", body: JSON.stringify(body) });
      closeModal(); toast("策略已创建");
      render();
    } catch (e) { toast(e.message, true); }
  };
}

/* ---------- 节点（文件备份与操作系统整机备份分开呈现） ---------- */
async function renderHosts(el) {
  const [ag, nodesResp, hosts] = await Promise.all([
    api("/api/agents").catch(() => ({ enabled: false, agents: [] })),
    api("/api/nodes").catch(() => ({ nodes: [] })),
    api("/api/hosts").catch(() => ({ hosts: [] })),
  ]);
  state.agentsEnabled = !!ag.enabled;
  state.agents = ag.agents || [];
  const nodes = nodesResp.nodes || [];

  const agg = (a, unit) => a.count
    ? `${a.count} ${unit} · 最近 ${fmtTime(a.latest_time)} · ${fmtBytes(a.latest_size)}`
    : `<span class="muted">无</span>`;
  const nodeRows = nodes.map((n) => `<tr>
    <td>${esc(n.host)}</td>
    <td><span class="badge ${n.online ? "done" : "plain"}">${!n.online ? "离线" : n.busy ? "在线·执行任务中" : "在线"}</span></td>
    <td class="wrap">${agg(n.files, "个快照")}</td>
    <td class="wrap">${agg(n.images, "个镜像")}</td>
    <td class="wrap">
      <button data-nfile="${esc(n.host)}">文件备份…</button>
      <button data-nimg="${esc(n.host)}">整机备份…</button>
      <button data-nrestore="${esc(n.host)}">恢复…</button>
      ${n.enrolled_at ? ` <a href="${bundleUrl(n.host)}" download>凭据包</a>` : ""}
    </td></tr>`).join("");
  const hostRows = (hosts.hosts || []).map((h) => `<tr><td>${esc(h.host)}</td><td class="num">${fmtNum(h.snapshots)}</td>
    <td class="num">${fmtNum(h.images)}</td><td>${fmtTime(h.last_backup)}</td>
    <td class="wrap">${(h.sources || []).map(esc).join("<br>")}</td></tr>`).join("");

  const enabledHint = ag.enabled ? "" : `
    <div class="panel"><h3>agent 编排未启用</h3>
    <p class="muted">用以下命令重启控制台即可启用（服务目录必须与仓库目录分开）：</p>
    <pre>sysos_backup web serve &lt;仓库目录&gt; --mtls-addr :8443 --server-dir &lt;服务目录&gt;</pre></div>`;

  el.innerHTML = `
    ${enabledHint}
    <div class="panel"><h3>节点 <span class="muted">${nodes.length} 台 · 文件备份与操作系统整机备份按节点分开呈现；恢复可派发到任意在线节点</span>
      <button class="primary" id="btn-enroll">＋ 接入新主机</button></h3>
      ${nodes.length
        ? wrap(`<table><thead><tr><th>节点</th><th>状态</th><th>文件备份（快照）</th><th>整机备份（镜像）</th><th>操作</th></tr></thead><tbody>${nodeRows}</tbody></table>`)
        : `<div class="empty">${ICON_EMPTY}<p>还没有节点。点击"接入新主机"签发凭据并生成下载包，安装后即可对节点做文件备份与整机备份。</p></div>`}
    </div>
    <div class="panel"><h3>仓库活动（按主机） <span class="muted">本机仓库快照/镜像统计</span></h3>
      ${(hosts.hosts || []).length
        ? wrap(`<table><thead><tr><th>主机</th><th class="num">快照</th><th class="num">镜像</th><th>最近备份</th><th>备份源</th></tr></thead><tbody>${hostRows}</tbody></table>`)
        : `<div class="empty">${ICON_EMPTY}<p>暂无主机数据。完成一次备份后这里会出现记录。</p></div>`}
    </div>`;
  const btn = $("#btn-enroll");
  if (btn) btn.onclick = enrollDialog;
  document.querySelectorAll("[data-nfile]").forEach((b) => { b.onclick = () => nodeFileBackupDialog(b.dataset.nfile); });
  document.querySelectorAll("[data-nimg]").forEach((b) => { b.onclick = () => nodeImageBackupDialog(b.dataset.nimg); });
  document.querySelectorAll("[data-nrestore]").forEach((b) => { b.onclick = () => nodeRestoreDialog(b.dataset.nrestore); });
}

/* 节点操作：文件备份 / 整机备份 / 恢复（可还原到其他节点） */
function nodeFileBackupDialog(node) {
  openModal(`文件备份到节点 ${node}`, `
    <label class="field"><span>备份源目录（该节点上的路径）</span><input id="n-src" placeholder="例如 /home/user/data"></label>
    <label class="field"><span>备份模式</span><select id="n-mode">
      <option value="incremental">增量（相对上一个快照，默认）</option>
      <option value="full">完全（读取全部文件，块仍去重）</option>
      <option value="differential">累计增量（相对最近一次完全备份）</option>
    </select></label>
    <label class="field"><span>标签（可选）</span><input id="n-tag" placeholder="例如 每日"></label>
    <p class="muted">任务派发到该节点的常驻 agent 执行，进度见任务页。</p>`,
    `<button class="primary" id="n-go">派发文件备份</button>`);
  $("#n-go").onclick = async () => {
    const src = $("#n-src").value.trim();
    if (!src) { toast("请填写备份源目录", true); return; }
    try {
      await api("/api/dispatch", { method: "POST", body: JSON.stringify({ kind: "backup", host: node, source: src, mode: $("#n-mode").value, tag: $("#n-tag").value.trim() }) });
      closeModal(); toast(`文件备份已派发到 ${node}`); setView("tasks");
    } catch (e) { toast(e.message, true); }
  };
}

function nodeImageBackupDialog(node) {
  openModal(`操作系统整机备份：节点 ${node}`, `
    <label class="field"><span>磁盘 / 镜像文件（该节点上的设备）</span><input id="n-dev" placeholder="例如 /dev/sda"></label>
    <label class="field"><span>标签（可选）</span><input id="n-tag"></label>
    <p class="muted">整机块级镜像：解析 GPT/MBR、跳过未分区空隙与零块；运行中的系统建议配合 LVM/VSS 快照或停机窗口。进度见任务页。</p>`,
    `<button class="primary" id="n-go">派发整机备份</button>`);
  $("#n-go").onclick = async () => {
    const dev = $("#n-dev").value.trim();
    if (!dev) { toast("请填写磁盘/镜像文件", true); return; }
    try {
      await api("/api/dispatch", { method: "POST", body: JSON.stringify({ kind: "image-backup", host: node, device: dev, tag: $("#n-tag").value.trim() }) });
      closeModal(); toast(`整机备份已派发到 ${node}`); setView("tasks");
    } catch (e) { toast(e.message, true); }
  };
}

// nodeRestoreDialog 节点恢复：选恢复点（文件快照或整机镜像）→ 选目标节点
// （可以是其他节点——异机还原）→ 目标路径。派发到目标节点的 agent 执行。
async function nodeRestoreDialog(node) {
  const [snaps, imgs, ag] = await Promise.all([
    api("/api/snapshots").catch(() => ({ snapshots: [] })),
    api("/api/images").catch(() => ({ remote_images: [] })),
    api("/api/agents").catch(() => ({ agents: [] })),
  ]);
  const fSnaps = (snaps.snapshots || []).filter((s) => s.remote && s.host === node);
  const fImgs = (imgs.remote_images || []).filter((m) => m.host === node);
  if (!fSnaps.length && !fImgs.length) {
    toast(`节点 ${node} 还没有可恢复的恢复点（先做一次文件备份或整机备份）`, true);
    return;
  }
  const targets = (ag.agents || []).map((a) => a.host);
  const snapOpts = fSnaps.map((s) => `<option value="${esc(s.id)}">${esc(s.id)} · ${fmtTime(s.time)} · ${modeName(s.mode)} · ${fmtBytes(s.raw_size)}</option>`).join("");
  const imgOpts = fImgs.map((m) => `<option value="${esc(m.id)}">${esc(m.id)} · ${fmtTime(m.time)} · ${fmtBytes(m.disk_size)} · ${esc((m.layout || {}).style || "")}</option>`).join("");
  const typeOpts = [
    fSnaps.length ? `<option value="snap">文件快照（${fSnaps.length} 个）</option>` : "",
    fImgs.length ? `<option value="img">整机镜像（${fImgs.length} 个）</option>` : "",
  ].join("");
  const targetOpts = targets.map((h) => `<option value="${esc(h)}"${h === node ? " selected" : ""}>${esc(h)}${h === node ? "（本源节点）" : ""}</option>`).join("");
  openModal(`恢复节点 ${node} 的数据`, `
    <label class="field"><span>恢复点类型</span><select id="r-type">${typeOpts}</select></label>
    <div id="r-snap-wrap"><label class="field"><span>文件快照</span><select id="r-snap">${snapOpts}</select></label></div>
    <div id="r-img-wrap" class="hidden"><label class="field"><span>整机镜像</span><select id="r-img">${imgOpts}</select></label></div>
    <label class="field"><span>目标节点（可还原到其他节点）</span><select id="r-target">${targetOpts}</select></label>
    <label class="field"><span id="r-dest-label">目标目录（目标节点上的路径）</span><input id="r-dest" placeholder="例如 /srv/restore"></label>
    <p class="muted">恢复任务派发到<b>目标节点</b>的 agent 执行，进度见任务页。异机还原要求目标节点在线。</p>`,
    `<button class="primary" id="r-go">派发恢复</button>`);
  const sync = () => {
    const t = $("#r-type").value;
    $("#r-snap-wrap").classList.toggle("hidden", t !== "snap");
    $("#r-img-wrap").classList.toggle("hidden", t !== "img");
    $("#r-dest-label").textContent = t === "img" ? "目标磁盘 / 文件（目标节点上的设备）" : "目标目录（目标节点上的路径）";
    $("#r-dest").placeholder = t === "img" ? "例如 /dev/sdb" : "例如 /srv/restore";
  };
  $("#r-type").onchange = sync;
  sync();
  $("#r-go").onclick = async () => {
    const t = $("#r-type").value;
    const target = $("#r-target").value;
    const dest = $("#r-dest").value.trim();
    if (!target) { toast("没有在线的目标节点", true); return; }
    if (!dest) { toast("请填写恢复目标", true); return; }
    try {
      if (t === "snap") {
        await api("/api/dispatch", { method: "POST", body: JSON.stringify({ kind: "restore", host: target, snapshot_id: $("#r-snap").value, dest }) });
        toast(`文件恢复已派发到 ${target}`);
      } else {
        if (!confirm(`确认将整机镜像恢复到 ${target} 的 ${dest}？目标盘原有数据将被覆盖！`)) return;
        await api("/api/dispatch", { method: "POST", body: JSON.stringify({ kind: "image-restore", host: target, image_id: $("#r-img").value, dest }) });
        toast(`整机恢复已派发到 ${target}`);
      }
      closeModal();
      setView("tasks");
    } catch (e) { toast(e.message, true); }
  };
}

function bundleUrl(host) {
  const addr = state.mtlsAddr ? "&server_addr=" + encodeURIComponent(state.mtlsAddr) : "";
  return `/api/agents/bundle?host=${encodeURIComponent(host)}${addr}`;
}

function enrollDialog() {
  openModal("接入新主机", `
    <label class="field"><span>主机标识</span><input id="m-host" placeholder="例如 web-node-01（将作为证书 CN，须与 agent --host-id 一致）"></label>
    <label class="field"><span>服务端地址（主机可访问）</span><input id="m-addr" value="${esc(state.mtlsAddr || "")}" placeholder="例如 192.168.1.10:8443"></label>
    <p class="muted">签发后生成接入包：客户端证书 + 团队密钥 + 安装脚本 + systemd 单元 + 说明。<br>
    在目标主机解压后执行 <code>sudo ./install-agent.sh</code> 即完成安装（需先下载程序放到同目录）。</p>`,
    `<button id="m-go" class="primary">签发并生成接入包</button>`);
  $("#m-go").onclick = async () => {
    const host = $("#m-host").value.trim();
    if (!host) { toast("请填写主机标识", true); return; }
    const addr = $("#m-addr").value.trim();
    try {
      const res = await api("/api/agents/enroll", { method: "POST", body: JSON.stringify({ host_id: host }) });
      const bundle = res.bundle_url + (addr ? "&server_addr=" + encodeURIComponent(addr) : "");
      openModal("接入包已生成：" + esc(host), `
        ${res.team_key_generated ? `<p class="error">已自动生成团队密钥 team.key（首次接入）——它是全部远程备份的解密钥匙，请立即离线保存，丢失即数据不可恢复。</p>` : ""}
        <ol>
          <li><a href="${bundle}" download>下载接入包</a>（证书 + 密钥 + 安装脚本 + 服务单元）</li>
          <li><a href="/api/agent/binary" download>下载程序</a>（sysos_backup，与控制台同一二进制），放入接入包目录</li>
          <li>在目标主机解压后执行：<code>sudo ./install-agent.sh</code></li>
        </ol>
        <p class="muted">安装完成后回到本页，该主机会显示为在线，即可对它派发备份/恢复任务。</p>`,
        `<button id="m-done" class="primary">完成</button>`);
      $("#m-done").onclick = () => { closeModal(); renderHosts($("#content")); };
    } catch (e) { toast(e.message, true); }
  };
}

/* ---------- 通知 ---------- */
async function renderNotify(el) {
  const d = await api("/api/notify");
  const c = d.config || {};
  const wh = c.webhook || {};
  const em = c.email || {};
  el.innerHTML = `
    <div class="panel"><h3>通知设置</h3>
      <label class="check"><input type="checkbox" id="n-enabled" ${c.enabled ? "checked" : ""}> 启用通知</label>
      <label class="check"><input type="checkbox" id="n-success" ${c.notify_on_success ? "checked" : ""}> 任务成功也发送（缺省只在失败/告警时发送）</label>
      <label class="field"><span>磁盘水位告警阈值（仓库所在盘使用 %，0 = 关闭）</span><input id="n-disk" type="number" value="${c.disk_alert_percent || 0}" min="0" max="100"></label>
      <h4>备份异常检测（勒索特征）</h4>
      <label class="check"><input type="checkbox" id="n-anomaly" ${c.anomaly_enabled ? "checked" : ""}> 启用：变化率 / 备份体量突增时告警（与每个备份源的历史基线对比，需至少 2 条历史记录；只告警不阻断）</label>
      <div class="grid">
        <label class="field"><span>变化率阈值（0-1）</span><input id="n-an-ratio" type="number" step="0.05" min="0.05" max="1" value="${c.anomaly_change_ratio || 0.5}"></label>
        <label class="field"><span>体量突增倍数</span><input id="n-an-mult" type="number" step="1" min="2" value="${c.anomaly_volume_mult || 5}"></label>
      </div>
      <h4>Webhook（HTTP 回调）</h4>
      <label class="field"><span>回调 URL</span><input id="n-wh-url" value="${esc(wh.url || "")}" placeholder="例如 https://example.com/hooks/backup（事件以 JSON POST）"></label>
      <h4>邮件（SMTP）</h4>
      <label class="field"><span>SMTP 服务器</span><input id="n-smtp-host" value="${esc(em.smtp_host || "")}" placeholder="例如 smtp.example.com"></label>
      <label class="field"><span>端口</span><input id="n-smtp-port" type="number" value="${em.smtp_port || 25}" min="1" max="65535"></label>
      <label class="field"><span>加密方式</span><select id="n-smtp-tls">
        <option value="">按端口自动</option>
        <option value="starttls">STARTTLS（25/587 常见）</option>
        <option value="implicit">隐式 TLS（465 常见）</option>
        <option value="none">不加密（仅限内网）</option>
      </select></label>
      <label class="field"><span>用户名</span><input id="n-smtp-user" value="${esc(em.username || "")}" autocomplete="off"></label>
      <label class="field"><span>密码</span><input id="n-smtp-pass" type="password" value="${esc(em.password || "")}" autocomplete="new-password" placeholder="显示 ****** 表示未修改"></label>
      <label class="field"><span>发件人</span><input id="n-mail-from" value="${esc(em.from || "")}" placeholder="例如 backup@example.com"></label>
      <label class="field"><span>收件人（逗号分隔）</span><input id="n-mail-to" value="${esc((em.to || []).join(", "))}" placeholder="例如 ops1@example.com, ops2@example.com"></label>
      <p>
        <button class="primary" id="n-save">保存</button>
        <button id="n-test">保存并发送测试通知</button>
      </p>
      <p class="muted">通知事件：任务失败/告警即时发送；成功通知默认关闭。
      配置保存在仓库目录 notify.json（0600，含邮件口令）；测试发送按保存后的配置执行。</p>
    </div>`;
  $("#n-smtp-tls").value = em.tls_mode || "";
  const collect = () => {
    const body = {
      enabled: $("#n-enabled").checked,
      notify_on_success: $("#n-success").checked,
      disk_alert_percent: parseInt($("#n-disk").value, 10) || 0,
      anomaly_enabled: $("#n-anomaly").checked,
      anomaly_change_ratio: parseFloat($("#n-an-ratio").value) || 0.5,
      anomaly_volume_mult: parseFloat($("#n-an-mult").value) || 5,
    };
    const url = $("#n-wh-url").value.trim();
    if (url) body.webhook = { url };
    const host = $("#n-smtp-host").value.trim();
    const from = $("#n-mail-from").value.trim();
    const to = $("#n-mail-to").value.split(",").map((s) => s.trim()).filter(Boolean);
    if (host || from || to.length) {
      body.email = {
        smtp_host: host,
        smtp_port: parseInt($("#n-smtp-port").value, 10) || 25,
        tls_mode: $("#n-smtp-tls").value,
        username: $("#n-smtp-user").value.trim(),
        password: $("#n-smtp-pass").value,
        from, to,
      };
    }
    return body;
  };
  const save = async () => {
    await api("/api/notify", { method: "POST", body: JSON.stringify(collect()) });
  };
  $("#n-save").onclick = async () => {
    try { await save(); toast("通知设置已保存"); } catch (e) { toast(e.message, true); }
  };
  $("#n-test").onclick = async () => {
    try {
      await save();
      const res = await api("/api/notify/test", { method: "POST", body: "{}" });
      const bad = Object.entries(res.results || {}).filter(([, v]) => v !== "ok");
      if (bad.length) toast("部分渠道失败：" + bad.map(([k, v]) => `${k}（${v}）`).join("；"), true);
      else toast("测试通知已发送，请查收各渠道");
    } catch (e) { toast("测试失败：" + e.message, true); }
  };
}

/* ---------- 设置（加密状态与口令管理） ---------- */
async function renderSettings(el) {
  const d = await api("/api/settings");
  const encPanel = d.repo_encrypted
    ? `<div class="kv"><b>静态加密</b><span><span class="badge done">已启用 · ${esc(d.repo_cipher || "aes-256-gcm")}</span></span>
         <b>仓库目录</b><span class="wrap">${esc(d.repo_root)}</span></div>
       <h4>修改仓库口令</h4>
       <label class="field"><span>旧口令</span><input id="s-rp-old" type="password" autocomplete="current-password"></label>
       <label class="field"><span>新口令（至少 8 字符）</span><input id="s-rp-new" type="password" autocomplete="new-password"></label>
       <label class="field"><span>确认新口令</span><input id="s-rp-new2" type="password" autocomplete="new-password"></label>
       <p><button class="primary" id="s-rp-go">修改仓库口令</button></p>
       <p class="muted">修改口令只重新包裹仓库密钥——数据与密钥不变、无需重传，旧口令立即失效。
       新口令请与仓库密钥一起离线保存。</p>`
    : `<p class="muted">当前仓库未启用静态加密。启用需在创建仓库时指定：
       <code>sysos_backup init &lt;目录&gt; -crypto -pass-file 口令文件 [-cipher 算法]</code>。
       已存在的明文仓库不支持在线加密迁移（需要新建仓库并重新备份）。</p>`;
  const lic = state.license || {};
  const licPanel = `
    <div class="panel"><h3>授权许可</h3>
      ${lic.licensed
        ? `<div class="kv"><b>版本</b><span>${lic.edition === "commercial" ? "商业版" : "社区版"}</span>
             <b>授权对象</b><span>${esc(lic.customer || "")}</span>
             <b>有效期</b><span>${lic.permanent ? "永久" : fmtTime((lic.expires_at || 0) * 1e9) + `（还剩 ${lic.days_left} 天）`}</span></div>`
        : `<p class="error">许可不可用：${esc(lic.reason || "未激活")}</p>`}
      <p class="muted">申请 / 续期许可：微信 <b>wang_chang_c</b>。许可文件位于仓库目录 license.json（官方 Ed25519 签发，社区版与商业版均需许可）。</p>
      <button id="s-relic">重新激活 / 更换许可…</button>
    </div>`;
  el.innerHTML = `
    <div class="panel"><h3>仓库加密</h3>${encPanel}</div>
    ${licPanel}
    <div class="panel"><h3>管理员账户</h3>
      <div class="kv"><b>当前用户名</b><span>${esc(d.admin_username || "")}</span></div>
      <label class="field"><span>新用户名（留空不改）</span><input id="s-ac-user" placeholder="${esc(d.admin_username || "")}"></label>
      <label class="field"><span>旧口令</span><input id="s-ac-old" type="password" autocomplete="current-password"></label>
      <label class="field"><span>新口令（至少 8 字符，留空不改）</span><input id="s-ac-new" type="password" autocomplete="new-password"></label>
      <label class="field"><span>确认新口令</span><input id="s-ac-new2" type="password" autocomplete="new-password"></label>
      <p><button class="primary" id="s-ac-go">保存账户修改</button></p>
      <p class="muted">账户口令以 scrypt 哈希存储（admin-account.json，0600），不落明文；修改后立即生效。</p>
    </div>`;
  // 仓库口令修改
  const rpGo = $("#s-rp-go");
  if (rpGo) rpGo.onclick = async () => {
    const o = $("#s-rp-old").value, n = $("#s-rp-new").value, n2 = $("#s-rp-new2").value;
    if (!o) { toast("请输入旧口令", true); return; }
    if ([...n].length < 8) { toast("新口令至少 8 个字符", true); return; }
    if (n !== n2) { toast("两次输入的新口令不一致", true); return; }
    try {
      await api("/api/repo/passwd", { method: "POST", body: JSON.stringify({ old: o, new: n }) });
      toast("仓库口令已修改，请离线保存新口令");
      render();
    } catch (e) { toast(e.message, true); }
  };
  // 管理员账户修改（用户名与口令至少改一项）
  $("#s-ac-go").onclick = async () => {
    const o = $("#s-ac-old").value, u = $("#s-ac-user").value.trim(), n = $("#s-ac-new").value;
    if (!o) { toast("请输入旧口令", true); return; }
    if (!u && !n) { toast("请填写新用户名或新口令", true); return; }
    if (n && [...n].length < 8) { toast("新口令至少 8 个字符", true); return; }
    if (n && n !== $("#s-ac-new2").value) { toast("两次输入的新口令不一致", true); return; }
    try {
      await api("/api/login/passwd", { method: "POST", body: JSON.stringify({ old: o, new: n, username: u }) });
      toast("管理员账户已更新");
      render();
    } catch (e) { toast(e.message, true); }
  };
  $("#s-relic").onclick = () => {
    showLicenseGate(lic.licensed ? "重新激活 / 更换许可：粘贴新的 license.json 内容" : (lic.reason || "未检测到有效许可"));
  };
}

/* ---------- 新建动作 ---------- */
$("#btn-backup").onclick = async () => {
  const hosts = await hostOptions(true);
  openModal("新建文件备份", `
    <label class="field"><span>备份源目录</span><input id="m-src" placeholder="例如 /home/user/data 或 D:\\projects"></label>
    <label class="field"><span>备份模式</span><select id="m-bkmode">
      <option value="incremental">增量（相对上一个快照的变化，默认）</option>
      <option value="full">完全（读取全部文件，块仍去重）</option>
      <option value="differential">累计增量（相对最近一次完全备份）</option>
    </select></label>
    <label class="field"><span>执行主机</span><select id="m-host">${hosts}</select></label>
    <label class="field"><span>标签（可选）</span><input id="m-tag" placeholder="例如 每日"></label>
    <p class="muted">选"本机"在控制台仓库执行；选在线主机则派发到它的 agent 执行（进度见任务页）。</p>`,
    `<button id="m-go" class="primary">开始备份</button>`);
  $("#m-go").onclick = async () => {
    const src = $("#m-src").value.trim();
    if (!src) { toast("请填写备份源", true); return; }
    const host = $("#m-host").value;
    const body = { source: src, tag: $("#m-tag").value.trim(), mode: $("#m-bkmode").value };
    try {
      if (host) {
        await api("/api/dispatch", { method: "POST", body: JSON.stringify({ kind: "backup", host, ...body }) });
        toast("备份任务已派发到 " + host);
      } else {
        await api("/api/backups", { method: "POST", body: JSON.stringify(body) });
        toast("备份任务已创建");
      }
      closeModal(); setView("tasks");
    } catch (e) { toast(e.message, true); }
  };
};
$("#btn-image-backup").onclick = async () => {
  const hosts = await hostOptions(true);
  openModal("新建镜像备份", `
    <label class="field"><span>磁盘 / 镜像文件</span><input id="m-dev" placeholder="例如 /dev/sda 或 \\\\.\\PhysicalDrive1"></label>
    <label class="field"><span>执行主机</span><select id="m-host">${hosts}</select></label>
    <label class="field"><span>标签（可选）</span><input id="m-tag"></label>
    <p class="muted">将解析 GPT/MBR 并跳过未分区空隙与空闲簇；运行中的系统建议先做快照或停机。
    选在线主机则派发到它的 agent 执行。</p>`,
    `<button id="m-go" class="primary">开始镜像备份</button>`);
  $("#m-go").onclick = async () => {
    const dev = $("#m-dev").value.trim();
    if (!dev) { toast("请填写磁盘/文件", true); return; }
    const host = $("#m-host").value;
    try {
      if (host) {
        await api("/api/dispatch", { method: "POST", body: JSON.stringify({ kind: "image-backup", host, device: dev, tag: $("#m-tag").value.trim() }) });
        toast("镜像备份任务已派发到 " + host);
      } else {
        await api("/api/image-backups", { method: "POST", body: JSON.stringify({ device: dev, tag: $("#m-tag").value.trim() }) });
        toast("镜像备份任务已创建");
      }
      closeModal(); setView("tasks");
    } catch (e) { toast(e.message, true); }
  };
};
$("#btn-gc").onclick = () => {
  if (!confirm("GC 将物理删除未被任何恢复点引用的孤儿块（删除恢复点后空间不会自动释放）。\n确认当前没有正在运行的备份任务？")) return;
  api("/api/gc", { method: "POST", body: JSON.stringify({}) }).then(() => {
    toast("GC 任务已创建"); setView("tasks");
  }).catch((e) => toast(e.message, true));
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

/* ---------- 轮询与启动 ---------- */
function stopPoll() { if (state.poll) { clearInterval(state.poll); state.poll = null; } }
function startPoll() {
  stopPoll();
  state.poll = setInterval(async () => {
    try { if (state.view === "tasks" || state.view === "overview") render(); } catch (e) { /* 静默重试 */ }
  }, 2000);
}
async function boot() {
  try {
    const info = await api("/api/info");
    $("#foot-version").textContent = "v" + (info.version || "?");
    state.agentsEnabled = !!info.agents_enabled;
    state.mtlsAddr = info.agent_mtls_addr || "";
    try { state.agents = (await api("/api/agents")).agents || []; } catch (e) { /* 未启用 */ }
    state.license = await api("/api/license");
    if (!state.license.licensed) {
      showLicenseGate(state.license.reason || "未检测到有效许可，功能已锁定");
      return;
    }
    showApp();
    updateLicenseBanner();
    setView("overview");
    startPoll();
  } catch (e) { showLogin(); }
}

/* ---------- 许可激活门 / 到期横幅 ---------- */
function showLicenseGate(reason) {
  $("#license-gate").classList.remove("hidden");
  $("#login").classList.add("hidden");
  $("#app").classList.add("hidden");
  stopPoll();
  $("#lg-reason").textContent = reason || "未检测到有效许可，功能已锁定";
  $("#lg-err").classList.add("hidden");
}
$("#lg-file").onchange = async (e) => {
  const f = e.target.files && e.target.files[0];
  if (f) $("#lg-text").value = await f.text();
};
$("#lg-go").onclick = async () => {
  const content = $("#lg-text").value.trim();
  if (!content) { toast("请选择许可文件或粘贴 license.json 内容", true); return; }
  try {
    const r = await api("/api/license", { method: "POST", body: JSON.stringify({ content }) });
    toast(r.days_left === -1 ? "许可已激活（永久）" : "许可已激活");
    await boot();
  } catch (e) {
    $("#lg-err").textContent = e.message;
    $("#lg-err").classList.remove("hidden");
  }
};
function updateLicenseBanner() {
  const el = $("#license-banner");
  const lic = state.license;
  if (!el) return;
  if (!lic || !lic.licensed || lic.days_left === -1) { el.classList.add("hidden"); return; }
  if (lic.days_left <= 30) {
    el.textContent = `许可即将到期：还剩 ${lic.days_left} 天（${lic.customer} · ${lic.edition === "commercial" ? "商业版" : "社区版"}），续期请联系微信 wang_chang_c`;
    el.classList.remove("hidden");
  } else {
    el.classList.add("hidden");
  }
}
if (state.token) boot(); else showLogin();
