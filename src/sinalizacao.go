package main

// Servidor HTTP + WebSocket. As rotas e os corpos de resposta são os mesmos do
// signaling.js, para os painéis e scripts que já leem /rooms e /stats
// continuarem funcionando sem alteração.

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// intervaloPing é de quanto em quanto tempo o servidor cutuca cada conexão.
// O navegador responde pong sozinho; quem não responde estoura o prazo de
// leitura e é recolhido.
const intervaloPing = 3 * time.Second

type Servidor struct {
	hub        *Hub
	http       *http.Server
	rede       net.Listener
	Port       int
	vagas      chan struct{}
	limitador  *limitadorPorIP
	corsOrigem string
	adminToken string
	soBearer   bool
	conexoesMu sync.Mutex
	conexoes   map[*Conn]struct{}
	encerrando bool
}

// limitadorPorIP controla o número de novas conexões WebSocket por minuto por IP.
type limitadorPorIP struct {
	limite  int // conexões por minuto; <= 0 desativa
	mu      sync.Mutex
	janelas map[string]*janelaIP
}

type janelaIP struct {
	inicio time.Time
	cont   int
}

func novoLimitadorPorIP(limite int) *limitadorPorIP {
	return &limitadorPorIP{
		limite:  limite,
		janelas: make(map[string]*janelaIP),
	}
}

func (l *limitadorPorIP) permitir(ip string, agora time.Time) bool {
	if l == nil || l.limite <= 0 {
		return true
	}
	l.mu.Lock()
	defer l.mu.Unlock()

	// Limpeza preguiçosa para evitar crescimento infinito do mapa sob ataques de IPs distintos.
	if len(l.janelas) > 4096 {
		for k, j := range l.janelas {
			if agora.Sub(j.inicio) >= time.Minute {
				delete(l.janelas, k)
			}
		}
	}

	j, ok := l.janelas[ip]
	if !ok || agora.Sub(j.inicio) >= time.Minute {
		l.janelas[ip] = &janelaIP{inicio: agora, cont: 1}
		return true
	}
	if j.cont >= l.limite {
		return false
	}
	j.cont++
	return true
}

func lerRateLimit() int {
	bruto, definido := os.LookupEnv("GREENLABS_RATE_LIMIT")
	if !definido || strings.TrimSpace(bruto) == "" {
		return 60
	}
	n, err := strconv.Atoi(strings.TrimSpace(bruto))
	if err != nil || n < 0 {
		return 60
	}
	return n
}

// sfu pode ser nil: sem ele o servidor so apresenta as pessoas umas as outras
// e o video vai direto entre elas, que e o modo padrao.
func Iniciar(porta int, sfu *SFU) (*Servidor, error) {
	hub := NovoHub(sfu)
	corsOrigem := strings.TrimSpace(os.Getenv("GREENLABS_CORS_ORIGIN"))
	if corsOrigem == "" {
		corsOrigem = "*"
	}
	s := &Servidor{
		hub:        hub,
		vagas:      make(chan struct{}, limiteDoAmbiente("GREENLABS_MAX_CONEXOES", 12000, 100000)),
		limitador:  novoLimitadorPorIP(lerRateLimit()),
		corsOrigem: corsOrigem,
		adminToken: strings.TrimSpace(os.Getenv("GREENLABS_ADMIN_TOKEN")),
		soBearer:   strings.TrimSpace(os.Getenv("GREENLABS_ADMIN_HEADER_ONLY")) == "1",
		conexoes:   make(map[*Conn]struct{}),
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/", s.rotear)

	s.http = &http.Server{
		Handler: mux,
		// Sem prazo de leitura no servidor HTTP: uma conexão que vira WebSocket
		// fica aberta por horas, e o prazo por quadro é tratado no Conn.
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    32 << 10,
	}

	ouvinteBruto, err := net.Listen("tcp", ":"+itoa(porta))
	if err != nil {
		hub.Parar()
		return nil, err
	}
	ouvinte := ouvinteNoDelay{Listener: ouvinteBruto}
	s.rede = ouvinte
	s.Port = ouvinte.Addr().(*net.TCPAddr).Port

	go func() {
		if err := s.http.Serve(ouvinte); err != nil && !errors.Is(err, http.ErrServerClosed) {
			registrar("ERRO HTTP: %v", err)
			os.Exit(1)
		}
	}()

	registrar("Servidor de Sinalizacao GreenLabs rodando em http://0.0.0.0:%d", s.Port)
	if hub.ProtegidoPorSenha() {
		registrar("Protecao por senha global ativa (GREENLABS_SERVER_PASSWORD)")
	}
	return s, nil
}

// ouvinteNoDelay ativa TCP_NODELAY logo no Accept para reduzir a latencia
// desde o handshake HTTP/WebSocket ate os pacotes de sinalizacao e ICE.
type ouvinteNoDelay struct {
	net.Listener
}

func (o ouvinteNoDelay) Accept() (net.Conn, error) {
	c, err := o.Listener.Accept()
	if err != nil {
		return nil, err
	}
	if nodelay, ok := c.(interface{ SetNoDelay(bool) error }); ok {
		_ = nodelay.SetNoDelay(true)
	}
	return c, nil
}

func (s *Servidor) Fechar() {
	// Shutdown HTTP nao fecha sockets sequestrados pelo WebSocket.
	s.conexoesMu.Lock()
	s.encerrando = true
	conexoes := make([]*Conn, 0, len(s.conexoes))
	for c := range s.conexoes {
		conexoes = append(conexoes, c)
	}
	s.conexoesMu.Unlock()
	for _, c := range conexoes {
		c.Fechar()
		_ = c.rede.Close()
	}
	s.hub.Parar()
	ctx, cancelar := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancelar()
	_ = s.http.Shutdown(ctx)
}

func (s *Servidor) rotear(w http.ResponseWriter, r *http.Request) {
	if ehPedidoWebSocket(r) {
		s.atenderWebSocket(w, r)
		return
	}

	s.aplicarCORS(w)
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}

	caminho := r.URL.Path
	switch {
	case strings.HasPrefix(caminho, "/dashboard"):
		s.responderDashboard(w, r)
	case strings.HasPrefix(caminho, "/rooms"):
		if !s.autorizarAdmin(w, r) {
			return
		}
		s.responderSalas(w)
	case strings.HasPrefix(caminho, "/stats"):
		if !s.autorizarAdmin(w, r) {
			return
		}
		s.responderEstatisticas(w)
	case strings.HasPrefix(caminho, "/metrics"):
		if !s.autorizarAdmin(w, r) {
			return
		}
		s.responderMetricas(w)
	default:
		s.responderRaiz(w)
	}
}

func (s *Servidor) aplicarCORS(w http.ResponseWriter) {
	w.Header().Set("Access-Control-Allow-Origin", s.corsOrigem)
	w.Header().Set("Access-Control-Allow-Methods", "GET, OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type")
}

func (s *Servidor) autorizarAdmin(w http.ResponseWriter, r *http.Request) bool {
	if s.adminToken == "" {
		return true
	}
	recebido := ""
	if auth := r.Header.Get("Authorization"); len(auth) > 7 && strings.EqualFold(auth[:7], "Bearer ") {
		recebido = strings.TrimSpace(auth[7:])
	}
	if recebido == "" && !s.soBearer {
		recebido = strings.TrimSpace(r.URL.Query().Get("token"))
	}
	if subtle.ConstantTimeCompare([]byte(recebido), []byte(s.adminToken)) != 1 {
		w.Header().Set("WWW-Authenticate", `Bearer realm="greenlabs"`)
		http.Error(w, "Nao autorizado", http.StatusUnauthorized)
		return false
	}
	return true
}

func ehPedidoWebSocket(r *http.Request) bool {
	return strings.EqualFold(r.Header.Get("Upgrade"), "websocket") &&
		cabecalhoContem(r.Header.Get("Connection"), "upgrade")
}

// --------------------------------------------------------------- WebSocket

func (s *Servidor) atenderWebSocket(w http.ResponseWriter, r *http.Request) {
	ip := enderecoRemoto(r)
	if !s.limitador.permitir(ip, time.Now()) {
		w.Header().Set("Retry-After", "60")
		http.Error(w, "Muitas conexoes; tente novamente em instantes", http.StatusTooManyRequests)
		return
	}
	select {
	case s.vagas <- struct{}{}:
		defer func() { <-s.vagas }()
	default:
		w.Header().Set("Retry-After", "5")
		http.Error(w, "Servidor cheio", http.StatusServiceUnavailable)
		return
	}
	conexao, err := AceitarWebSocket(w, r)
	if err != nil {
		http.Error(w, "handshake WebSocket invalido", http.StatusBadRequest)
		return
	}
	s.conexoesMu.Lock()
	if s.encerrando {
		s.conexoesMu.Unlock()
		conexao.Fechar()
		_ = conexao.rede.Close()
		return
	}
	s.conexoes[conexao] = struct{}{}
	s.conexoesMu.Unlock()
	defer func() {
		s.conexoesMu.Lock()
		delete(s.conexoes, conexao)
		s.conexoesMu.Unlock()
	}()

	p := s.hub.NovoPeer(conexao)
	go conexao.Escritor()
	go baterCoracao(conexao)

	registrarDetalhado("CONEXAO: id=%s ip=%s", p.id, enderecoRemoto(r))

	defer func() {
		s.hub.Sair(p)
		conexao.Fechar()
	}()

	for {
		dados, err := conexao.Ler()
		if err != nil {
			var timeout net.Error
			if errors.As(err, &timeout) && timeout.Timeout() {
				registrar("DEAD PEER / CRASH DETECTADO: id=%s", p.id)
			} else {
				registrarDetalhado("DESCONECTADO: id=%s sala=%s", p.id, ouTraco(p.Sala()))
			}
			return
		}
		s.hub.Tratar(p, dados)
	}
}

func baterCoracao(c *Conn) {
	tique := time.NewTicker(intervaloPing)
	defer tique.Stop()
	for {
		select {
		case <-c.Fechado():
			return
		case <-tique.C:
			if err := c.EnviarPing(); err != nil {
				return
			}
		}
	}
}

func enderecoRemoto(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		if r.RemoteAddr == "" {
			return "-"
		}
		return r.RemoteAddr
	}
	return host
}

func ouTraco(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// -------------------------------------------------------------- respostas

type participanteJSON struct {
	ID     string `json:"id"`
	Nome   string `json:"nome"`
	PingMs int64  `json:"pingMs"`
}

type salaJSON struct {
	Total         int                `json:"total"`
	Protegida     bool               `json:"protegida"`
	Participantes []participanteJSON `json:"participantes"`
}

type respostaSalas struct {
	OK         bool                `json:"ok"`
	Aplicativo string              `json:"aplicativo"`
	Salas      map[string]salaJSON `json:"salas"`
}

type estatisticasJSON struct {
	IniciadoEm      string `json:"startedAt"`
	TotalConexoes   uint64 `json:"totalConnections"`
	TotalRepassadas uint64 `json:"totalMessagesRelayed"`
	ConexoesAtivas  int    `json:"activeConnections"`
	LimiteConexoes  int    `json:"maxConnections"`
	LimitePorSala   int    `json:"maxPeersPerRoom"`
	SFU             bool   `json:"sfu"`
	ServerProtected bool   `json:"serverProtected"`
	Versao          string `json:"version"`
}

type respostaEstatisticas struct {
	OK           bool             `json:"ok"`
	Estatisticas estatisticasJSON `json:"estatisticas"`
	SalasAtivas  int              `json:"salasAtivas"`
}

type respostaRaiz struct {
	OK          bool   `json:"ok"`
	Mensagem    string `json:"mensagem"`
	SalasAtivas int    `json:"salasAtivas"`
}

func (s *Servidor) responderSalas(w http.ResponseWriter) {
	s.hub.mu.RLock()
	salas := make(map[string]salaJSON, len(s.hub.salas))
	for id, membros := range s.hub.salas {
		lista := make([]participanteJSON, 0, len(membros))
		for _, p := range membros {
			lista = append(lista, participanteJSON{ID: p.id, Nome: p.Nome(), PingMs: p.pingMs.Load()})
		}
		salas[id] = salaJSON{
			Total:         len(membros),
			Protegida:     s.hub.senhas[id] != "",
			Participantes: lista,
		}
	}
	s.hub.mu.RUnlock()

	escreverJSON(w, respostaSalas{
		OK:         true,
		Aplicativo: "Sinalizacao GreenLabs PT-BR",
		Salas:      salas,
	}, true)
}

func (s *Servidor) responderEstatisticas(w http.ResponseWriter) {
	escreverJSON(w, respostaEstatisticas{
		OK: true,
		Estatisticas: estatisticasJSON{
			IniciadoEm:      s.hub.iniciadoEm,
			TotalConexoes:   s.hub.totalConexoes.Load(),
			TotalRepassadas: s.hub.totalRepassadas.Load(),
			ConexoesAtivas:  len(s.vagas),
			LimiteConexoes:  cap(s.vagas),
			LimitePorSala:   s.hub.limitePorSala,
			SFU:             s.hub.sfu != nil,
			ServerProtected: s.hub.ProtegidoPorSenha(),
			Versao:          versao,
		},
		SalasAtivas: s.hub.TotalSalas(),
	}, true)
}

func (s *Servidor) responderMetricas(w http.ResponseWriter) {
	w.Header().Set("content-type", "text/plain; version=0.0.4; charset=utf-8")
	sfuAtivo := 0
	if s.hub.sfu != nil {
		sfuAtivo = 1
	}
	protegido := 0
	if s.hub.ProtegidoPorSenha() {
		protegido = 1
	}
	uptime := time.Since(s.hub.iniciadoInstante).Seconds()
	fmt.Fprintf(w,
		"# HELP greenlabs_active_connections Current active WebSocket connections.\n"+
			"# TYPE greenlabs_active_connections gauge\n"+
			"greenlabs_active_connections %d\n"+
			"# HELP greenlabs_max_connections Configured maximum concurrent connections.\n"+
			"# TYPE greenlabs_max_connections gauge\n"+
			"greenlabs_max_connections %d\n"+
			"# HELP greenlabs_active_rooms Current number of active rooms.\n"+
			"# TYPE greenlabs_active_rooms gauge\n"+
			"greenlabs_active_rooms %d\n"+
			"# HELP greenlabs_connections_total Total WebSocket connections accepted since start.\n"+
			"# TYPE greenlabs_connections_total counter\n"+
			"greenlabs_connections_total %d\n"+
			"# HELP greenlabs_messages_relayed_total Total signaling messages relayed between peers.\n"+
			"# TYPE greenlabs_messages_relayed_total counter\n"+
			"greenlabs_messages_relayed_total %d\n"+
			"# HELP greenlabs_uptime_seconds Server uptime in seconds.\n"+
			"# TYPE greenlabs_uptime_seconds gauge\n"+
			"greenlabs_uptime_seconds %.3f\n"+
			"# HELP greenlabs_sfu_enabled Whether SFU media relay mode is enabled (1=yes, 0=no).\n"+
			"# TYPE greenlabs_sfu_enabled gauge\n"+
			"greenlabs_sfu_enabled %d\n"+
			"# HELP greenlabs_server_protected Whether a server-wide password is enabled (1=yes, 0=no).\n"+
			"# TYPE greenlabs_server_protected gauge\n"+
			"greenlabs_server_protected %d\n",
		len(s.vagas),
		cap(s.vagas),
		s.hub.TotalSalas(),
		s.hub.totalConexoes.Load(),
		s.hub.totalRepassadas.Load(),
		uptime,
		sfuAtivo,
		protegido,
	)
}

func (s *Servidor) responderRaiz(w http.ResponseWriter) {
	escreverJSON(w, respostaRaiz{
		OK:          true,
		Mensagem:    "Servidor de Sinalizacao GreenLabs Ativo",
		SalasAtivas: s.hub.TotalSalas(),
	}, false)
}

func escreverJSON(w http.ResponseWriter, valor any, identado bool) {
	w.Header().Set("content-type", "application/json; charset=utf-8")
	codificador := json.NewEncoder(w)
	if identado {
		codificador.SetIndent("", "  ")
	}
	_ = codificador.Encode(valor)
}
