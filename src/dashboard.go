package main

import "net/http"

func (s *Servidor) responderDashboard(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("content-type", "text/html; charset=utf-8")
	w.Header().Set("cache-control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	if s.soBearer && r.URL.Query().Has("token") {
		http.Redirect(w, r, "/dashboard", http.StatusSeeOther)
		return
	}
	_, _ = w.Write([]byte(dashboardHTML))
}

const dashboardHTML = `<!DOCTYPE html>
<html lang="pt-BR">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>GreenLabs 2.0 — Painel Administrativo</title>
<style>
  :root {
    --bg: #05070A;
    --card: #0F1520;
    --card-alt: #131B29;
    --border: rgba(255, 255, 255, 0.08);
    --text: #E6EDF7;
    --muted: #8B9BB4;
    --emerald: #37FF94;
    --emerald-dim: rgba(55, 255, 148, 0.14);
    --blue: #53A8FF;
    --blue-dim: rgba(83, 168, 255, 0.14);
    --amber: #FFB84D;
    --danger: #FF5C77;
  }
  * { box-sizing: border-box; margin: 0; padding: 0; }
  body {
    background: radial-gradient(circle at 12% 0%, rgba(55, 255, 148, 0.07), transparent 36%),
                radial-gradient(circle at 88% 4%, rgba(83, 168, 255, 0.08), transparent 38%),
                var(--bg);
    color: var(--text);
    font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", Inter, Roboto, sans-serif;
    min-height: 100vh;
    padding: 28px 20px 48px;
    line-height: 1.5;
  }
  .wrap { max-width: 1120px; margin: 0 auto; }
  header {
    display: flex; flex-wrap: wrap; align-items: center; justify-content: space-between;
    gap: 16px; margin-bottom: 24px; padding-bottom: 18px;
    border-bottom: 1px solid var(--border);
  }
  .brand { display: flex; align-items: center; gap: 12px; }
  .logo {
    width: 38px; height: 38px; border-radius: 10px;
    object-fit: contain; display: block;
  }
  h1 { font-size: 20px; font-weight: 700; letter-spacing: -0.3px; }
  .sub { font-size: 12px; color: var(--muted); }
  .badges { display: flex; flex-wrap: wrap; align-items: center; gap: 8px; }
  .badge {
    display: inline-flex; align-items: center; gap: 6px;
    padding: 6px 12px; border-radius: 999px; font-size: 12px; font-weight: 600;
    background: var(--card); border: 1px solid var(--border); color: var(--text);
  }
  .badge.emerald { background: var(--emerald-dim); border-color: rgba(55,255,148,0.35); color: var(--emerald); }
  .badge.blue { background: var(--blue-dim); border-color: rgba(83,168,255,0.35); color: var(--blue); }
  .badge.amber { background: rgba(255, 184, 77, 0.14); border-color: rgba(255, 184, 77, 0.35); color: var(--amber); }
  .dot {
    width: 8px; height: 8px; border-radius: 50%; background: var(--emerald);
    box-shadow: 0 0 10px var(--emerald);
  }
  .dot.err { background: var(--danger); box-shadow: 0 0 10px var(--danger); }

  .auth-bar {
    display: none; align-items: center; gap: 10px; flex-wrap: wrap;
    background: var(--card); border: 1px solid rgba(255, 184, 77, 0.35);
    border-radius: 14px; padding: 14px 16px; margin-bottom: 20px;
  }
  .auth-bar.show { display: flex; }
  .auth-bar input {
    flex: 1; min-width: min(220px, 100%); background: var(--bg); color: var(--text);
    border: 1px solid var(--border); border-radius: 8px; padding: 8px 12px; font-size: 13px;
  }
  .auth-bar button {
    background: var(--emerald); color: #04130B; border: none; border-radius: 8px;
    padding: 8px 16px; font-weight: 700; font-size: 13px; cursor: pointer;
  }

  .grid {
    display: grid; grid-template-columns: repeat(auto-fit, minmax(210px, 1fr));
    gap: 14px; margin-bottom: 24px;
  }
  .card {
    background: var(--card); border: 1px solid var(--border); border-radius: 16px;
    padding: 18px 20px;
  }
  .kpi-label { font-size: 12px; color: var(--muted); text-transform: uppercase; letter-spacing: 0.6px; }
  .kpi-val { font-size: 28px; font-weight: 700; margin-top: 6px; letter-spacing: -0.5px; }
  .kpi-val.emerald { color: var(--emerald); }
  .kpi-val.blue { color: var(--blue); }
  .kpi-sub { font-size: 12px; color: var(--muted); margin-top: 4px; }
  .bar {
    height: 6px; border-radius: 999px; background: rgba(255,255,255,0.06);
    margin-top: 10px; overflow: hidden;
  }
  .bar > span {
    display: block; height: 100%; border-radius: 999px;
    background: linear-gradient(90deg, var(--emerald), var(--blue));
    transition: width 0.35s ease;
  }

  .section-head {
    display: flex; align-items: center; justify-content: space-between;
    margin-bottom: 12px; gap: 12px;
  }
  .section-head h2 { font-size: 15px; font-weight: 600; }
  .refresh-info { font-size: 12px; color: var(--muted); }

  .rooms-grid { display: grid; grid-template-columns: repeat(auto-fill, minmax(min(320px, 100%), 1fr)); gap: 14px; }
  .room-card {
    background: var(--card); border: 1px solid var(--border); border-radius: 16px;
    padding: 16px 18px; display: flex; flex-direction: column; gap: 12px;
  }
  .room-top { display: flex; align-items: center; justify-content: space-between; gap: 8px; }
  .room-name { font-weight: 700; font-size: 15px; word-break: break-all; }
  .room-meta { display: flex; align-items: center; gap: 8px; font-size: 12px; }
  .lock {
    padding: 3px 9px; border-radius: 999px; font-size: 11px; font-weight: 600;
    border: 1px solid var(--border);
  }
  .lock.protected { background: rgba(255, 184, 77, 0.14); border-color: rgba(255, 184, 77, 0.35); color: var(--amber); }
  .lock.open { background: var(--emerald-dim); border-color: rgba(55, 255, 148, 0.25); color: var(--emerald); }

  .peers { display: flex; flex-direction: column; gap: 6px; }
  .peer {
    display: flex; align-items: center; justify-content: space-between;
    background: var(--card-alt); border: 1px solid var(--border); border-radius: 10px;
    padding: 8px 11px; font-size: 13px;
  }
  .peer-name { font-weight: 500; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; max-width: 70%; }
  .ping { font-variant-numeric: tabular-nums; font-size: 12px; font-weight: 600; }
  .ping.good { color: var(--emerald); }
  .ping.warn { color: var(--amber); }
  .ping.bad { color: var(--danger); }

  .empty {
    background: var(--card); border: 1px dashed var(--border); border-radius: 16px;
    padding: 36px 20px; text-align: center; color: var(--muted); font-size: 14px;
  }

  footer {
    margin-top: 30px; padding-top: 16px; border-top: 1px solid var(--border);
    display: flex; flex-wrap: wrap; justify-content: space-between; gap: 10px;
    font-size: 12px; color: var(--muted);
  }
  footer a { color: var(--blue); text-decoration: none; margin-left: 14px; }
  footer a:hover { text-decoration: underline; }
</style>
</head>
<body>
<div class="wrap">
  <header>
    <div class="brand">
      <img class="logo" src="https://raw.githubusercontent.com/gustavo-blacknaut/greenlabs-windows/main/assets/logo.png" alt="GreenLabs" onerror="this.style.display='none'">
      <div>
        <h1>GreenLabs 2.0</h1>
        <div class="sub">Dark Studio &middot; Painel de Sinalização &amp; Mídia</div>
      </div>
    </div>
    <div class="badges">
      <span class="badge" id="statusBadge"><span class="dot" id="statusDot"></span><span id="statusText" role="status">Conectando...</span></span>
      <span class="badge blue" id="modeBadge">Modo: —</span>
      <span class="badge amber" id="serverLockBadge" style="display:none">Servidor protegido por senha</span>
      <span class="badge" id="uptimeBadge">Uptime: —</span>
    </div>
  </header>

  <div class="auth-bar" id="authBar">
    <span style="font-size:13px;color:var(--amber);font-weight:600;">Token administrativo necessário:</span>
    <input type="password" id="tokenInput" aria-label="Token de administrador" placeholder="Cole o GREENLABS_ADMIN_TOKEN">
    <button id="tokenBtn">Autenticar</button>
  </div>

  <section class="grid">
    <div class="card">
      <div class="kpi-label">Conexões Ativas</div>
      <div class="kpi-val emerald" id="kpiActive">—</div>
      <div class="kpi-sub" id="kpiCapacity">Capacidade: —</div>
      <div class="bar"><span id="capBar" style="width:0%"></span></div>
    </div>
    <div class="card">
      <div class="kpi-label">Salas Ativas</div>
      <div class="kpi-val blue" id="kpiRooms">—</div>
      <div class="kpi-sub" id="kpiMaxRoom">Limite por sala: —</div>
    </div>
    <div class="card">
      <div class="kpi-label">Mensagens Repassadas</div>
      <div class="kpi-val" id="kpiRelayed">—</div>
      <div class="kpi-sub">Sinalização P2P / controle</div>
    </div>
    <div class="card">
      <div class="kpi-label">Total de Conexões</div>
      <div class="kpi-val" id="kpiTotal">—</div>
      <div class="kpi-sub" id="kpiStarted">Desde: —</div>
    </div>
  </section>

  <div class="section-head">
    <h2>Salas em andamento</h2>
    <span class="refresh-info" id="refreshInfo">Atualização automática a cada 3s</span>
  </div>
  <div id="roomsContainer" class="empty">Carregando salas...</div>

  <footer>
    <span id="versionInfo">GreenLabs Server</span>
    <div>
      <a href="/rooms" target="_blank">/rooms</a>
      <a href="/stats" target="_blank">/stats</a>
      <a href="/metrics" target="_blank">/metrics</a>
    </div>
  </footer>
</div>

<script>
(function () {
  const params = new URLSearchParams(window.location.search);
  let token = params.get("token") || sessionStorage.getItem("gl_admin_token") || "";
  if (params.has("token")) {
    params.delete("token");
    const query = params.toString();
    history.replaceState(null, "", location.pathname + (query ? "?" + query : "") + location.hash);
  }
  if (token) {
    sessionStorage.setItem("gl_admin_token", token);
  }

  const $ = (id) => document.getElementById(id);
  const authBar = $("authBar");
  const tokenInput = $("tokenInput");

  $("tokenBtn").addEventListener("click", () => {
    token = tokenInput.value.trim();
    if (token) sessionStorage.setItem("gl_admin_token", token);
    else sessionStorage.removeItem("gl_admin_token");
    atualizar();
  });

  function headers() {
    return token ? { "Authorization": "Bearer " + token } : {};
  }

  function formatarUptime(startedAt) {
    const ms = Date.now() - Date.parse(startedAt);
    if (!Number.isFinite(ms) || ms < 0) return "0s";
    const s = Math.floor(ms / 1000);
    const d = Math.floor(s / 86400);
    const h = Math.floor((s % 86400) / 3600);
    const m = Math.floor((s % 3600) / 60);
    const r = s % 60;
    if (d > 0) return d + "d " + h + "h " + m + "m";
    if (h > 0) return h + "h " + m + "m " + r + "s";
    if (m > 0) return m + "m " + r + "s";
    return r + "s";
  }

  function esc(str) {
    return String(str).replace(/[&<>"']/g, (c) => ({
      "&": "&amp;", "<": "&lt;", ">": "&gt;", "\"": "&quot;", "'": "&#39;"
    }[c]));
  }

  function classePing(ms) {
    if (ms <= 0) return "good";
    if (ms < 60) return "good";
    if (ms < 150) return "warn";
    return "bad";
  }

  let timer;
  let pedido;
  let htmlAnterior;

  async function atualizar() {
    clearTimeout(timer);
    pedido?.abort();
    if (document.hidden) return;
    pedido = new AbortController();
    const { signal } = pedido;
    const limite = setTimeout(() => pedido?.signal === signal && pedido.abort(), 10000);
    try {
      const [rStats, rRooms] = await Promise.all([
        fetch("/stats", { headers: headers(), signal }),
        fetch("/rooms", { headers: headers(), signal })
      ]);

      if (rStats.status === 401 || rRooms.status === 401) {
        authBar.classList.add("show");
        $("statusDot").className = "dot err";
        $("statusText").textContent = "Autenticação necessária";
        return;
      }
      if (!rStats.ok || !rRooms.ok) throw new Error("HTTP");
      authBar.classList.remove("show");

      const statsData = await rStats.json();
      const roomsData = await rRooms.json();
      if (signal.aborted) return;
      const st = statsData.estatisticas || {};

      $("statusDot").className = "dot";
      $("statusText").textContent = "Online";

      const isSFU = Boolean(st.sfu);
      const modeBadge = $("modeBadge");
      modeBadge.textContent = isSFU ? "Modo: SFU" : "Modo: P2P";
      modeBadge.className = isSFU ? "badge emerald" : "badge blue";

      const serverLockBadge = $("serverLockBadge");
      serverLockBadge.style.display = st.serverProtected ? "inline-flex" : "none";

      $("uptimeBadge").textContent = "Uptime: " + formatarUptime(st.startedAt);
      $("kpiActive").textContent = (st.activeConnections ?? 0).toLocaleString("pt-BR");
      const maxConn = st.maxConnections || 1;
      const pct = Math.min(100, Math.round(((st.activeConnections || 0) / maxConn) * 100));
      $("kpiCapacity").textContent = "Capacidade: " + (st.activeConnections || 0) + " / " + maxConn.toLocaleString("pt-BR") + " (" + pct + "%)";
      $("capBar").style.width = pct + "%";

      $("kpiRooms").textContent = (statsData.salasAtivas ?? 0).toLocaleString("pt-BR");
      $("kpiMaxRoom").textContent = "Limite por sala: " + (st.maxPeersPerRoom || 0);
      $("kpiRelayed").textContent = (st.totalMessagesRelayed ?? 0).toLocaleString("pt-BR");
      $("kpiTotal").textContent = (st.totalConnections ?? 0).toLocaleString("pt-BR");
      $("kpiStarted").textContent = "Desde: " + (st.startedAt ? new Date(st.startedAt).toLocaleString("pt-BR") : "—");
      if (st.version) {
        $("versionInfo").textContent = "GreenLabs Server " + st.version;
      }

      const salas = roomsData.salas || {};
      const nomes = Object.keys(salas).sort();
      const container = $("roomsContainer");
      if (nomes.length === 0 && htmlAnterior !== "") {
        htmlAnterior = "";
        container.className = "empty";
        container.textContent = "Nenhuma sala ativa no momento.";
      } else if (nomes.length) {
        const html = nomes.map((nome) => {
          const sala = salas[nome];
          const lockClass = sala.protegida ? "protected" : "open";
          const lockLabel = sala.protegida ? "Protegida" : "Aberta";
          const peersHTML = (sala.participantes || []).map((p) => {
            const ping = p.pingMs || 0;
            return '<div class="peer">' +
              '<span class="peer-name">' + esc(p.nome) + '</span>' +
              '<span class="ping ' + classePing(ping) + '">' + (ping > 0 ? ping + ' ms' : '—') + '</span>' +
            '</div>';
          }).join("");
          return '<div class="room-card">' +
            '<div class="room-top">' +
              '<span class="room-name">' + esc(nome) + '</span>' +
              '<div class="room-meta">' +
                '<span class="lock ' + lockClass + '">' + lockLabel + '</span>' +
                '<span class="badge" style="padding:3px 9px;font-size:11px;">' + (sala.total || 0) + ' online</span>' +
              '</div>' +
            '</div>' +
            '<div class="peers">' + peersHTML + '</div>' +
          '</div>';
        }).join("");
        if (html !== htmlAnterior) {
          container.className = "rooms-grid";
          container.innerHTML = html;
          htmlAnterior = html;
        }
      }
      $("refreshInfo").textContent = "Atualizado às " + new Date().toLocaleTimeString("pt-BR");
    } catch (e) {
      if (pedido.signal !== signal || document.hidden) return;
      $("statusDot").className = "dot err";
      $("statusText").textContent = "Sem conexão";
    } finally {
      clearTimeout(limite);
      if (pedido.signal === signal && !document.hidden) timer = setTimeout(atualizar, 3000);
    }
  }

  document.addEventListener("visibilitychange", atualizar);
  atualizar();
})();
</script>
</body>
</html>
`
