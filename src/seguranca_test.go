package main

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func (c *clienteTeste) lerFechamento(t *testing.T) (uint16, string) {
	t.Helper()
	limite := time.Now().Add(3 * time.Second)
	for time.Now().Before(limite) {
		_ = c.conexao.SetReadDeadline(limite)
		var cabecalho [2]byte
		if _, err := io.ReadFull(c.leitor, cabecalho[:]); err != nil {
			t.Fatalf("leitura do quadro de fechamento: %v", err)
		}
		opcode := cabecalho[0] & 0x0F
		tamanho := uint64(cabecalho[1] & 0x7F)
		dados := make([]byte, tamanho)
		if _, err := io.ReadFull(c.leitor, dados); err != nil {
			t.Fatalf("corpo do quadro de fechamento: %v", err)
		}
		if opcode == opFechar {
			if len(dados) < 2 {
				return 0, ""
			}
			return binary.BigEndian.Uint16(dados[0:2]), string(dados[2:])
		}
	}
	t.Fatal("nao chegou quadro de fechamento no prazo")
	return 0, ""
}

func TestSenhaDaSala(t *testing.T) {
	servidor := subirServidorDeTeste(t)
	endereco := fmt.Sprintf("127.0.0.1:%d", servidor.Port)

	// Criador define senha via campo "senha".
	alice := conectar(t, endereco)
	defer alice.fechar()
	alice.enviar(t, `{"type":"join","roomId":"privada","name":"Alice","senha":"segredo123"}`)
	alice.receberTipo(t, "joined")

	// Verifica que /rooms marca a sala como protegida sem vazar a senha.
	resp, err := http.Get("http://" + endereco + "/rooms")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if strings.Contains(string(body), "segredo123") {
		t.Fatal("senha vazou no endpoint /rooms")
	}
	var dadosSalas respostaSalas
	if err := json.Unmarshal(body, &dadosSalas); err != nil {
		t.Fatal(err)
	}
	if !dadosSalas.Salas["privada"].Protegida {
		t.Fatal("sala protegida devia ter protegida=true em /rooms")
	}

	// Intruso sem senha ou com senha errada e rejeitado com 4001 e "Senha incorreta".
	intruso := conectar(t, endereco)
	defer intruso.fechar()
	intruso.enviar(t, `{"type":"join","roomId":"privada","name":"Intruso","senha":"errada"}`)
	codigo, motivo := intruso.lerFechamento(t)
	if codigo != 4001 || motivo != "Senha incorreta" {
		t.Fatalf("esperava fechamento 4001 'Senha incorreta', veio %d %q", codigo, motivo)
	}

	// Participante com senha correta via campo "password" entra normalmente.
	bob := conectar(t, endereco)
	defer bob.fechar()
	bob.enviar(t, `{"type":"join","roomId":"privada","name":"Bob","password":"segredo123"}`)
	entradaBob := bob.receberTipo(t, "joined")
	if entradaBob["count"].(float64) != 2 {
		t.Fatalf("Bob devia entrar na sala protegida, count=%v", entradaBob["count"])
	}

	// Quando todos saem, a senha da sala e limpa e a sala pode ser recriada aberta.
	alice.fechar()
	bob.fechar()
	prazo := time.Now().Add(2 * time.Second)
	for servidor.hub.TotalSalas() != 0 && time.Now().Before(prazo) {
		time.Sleep(10 * time.Millisecond)
	}

	carol := conectar(t, endereco)
	defer carol.fechar()
	carol.enviar(t, `{"type":"join","roomId":"privada","name":"Carol"}`)
	carol.receberTipo(t, "joined")
}

func TestCORSConfiguravel(t *testing.T) {
	t.Setenv("GREENLABS_CORS_ORIGIN", "https://greenlabs.app")
	servidor := subirServidorDeTeste(t)

	for _, rota := range []string{"/", "/rooms", "/stats", "/dashboard", "/metrics"} {
		r := httptest.NewRequest(http.MethodOptions, rota, nil)
		w := httptest.NewRecorder()
		servidor.rotear(w, r)
		if w.Code != http.StatusNoContent {
			t.Errorf("OPTIONS %s: esperava 204, veio %d", rota, w.Code)
		}
		if got := w.Header().Get("Access-Control-Allow-Origin"); got != "https://greenlabs.app" {
			t.Errorf("OPTIONS %s: CORS origin=%q, esperava https://greenlabs.app", rota, got)
		}
	}
}

func TestAdminTokenProtegeEndpoints(t *testing.T) {
	t.Setenv("GREENLABS_ADMIN_TOKEN", "meu-token-super-secreto")
	servidor := subirServidorDeTeste(t)

	for _, rota := range []string{"/rooms", "/stats", "/metrics"} {
		// Sem token -> 401
		w := httptest.NewRecorder()
		servidor.rotear(w, httptest.NewRequest(http.MethodGet, rota, nil))
		if w.Code != http.StatusUnauthorized {
			t.Errorf("GET %s sem token: esperava 401, veio %d", rota, w.Code)
		}

		// Com Authorization: Bearer -> 200
		rBearer := httptest.NewRequest(http.MethodGet, rota, nil)
		rBearer.Header.Set("Authorization", "Bearer meu-token-super-secreto")
		wBearer := httptest.NewRecorder()
		servidor.rotear(wBearer, rBearer)
		if wBearer.Code != http.StatusOK {
			t.Errorf("GET %s com Bearer: esperava 200, veio %d", rota, wBearer.Code)
		}

		// Com ?token= -> 200
		rQuery := httptest.NewRequest(http.MethodGet, rota+"?token=meu-token-super-secreto", nil)
		wQuery := httptest.NewRecorder()
		servidor.rotear(wQuery, rQuery)
		if wQuery.Code != http.StatusOK {
			t.Errorf("GET %s com ?token=: esperava 200, veio %d", rota, wQuery.Code)
		}
	}

	// Raiz e /dashboard permanecem acessiveis sem token.
	for _, rota := range []string{"/", "/dashboard"} {
		w := httptest.NewRecorder()
		servidor.rotear(w, httptest.NewRequest(http.MethodGet, rota, nil))
		if w.Code != http.StatusOK {
			t.Errorf("GET %s: esperava 200, veio %d", rota, w.Code)
		}
	}
}

func TestRateLimitPorIP(t *testing.T) {
	t.Setenv("GREENLABS_RATE_LIMIT", "2")
	servidor := subirServidorDeTeste(t)

	fazerPedidoWS := func(ip string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.RemoteAddr = ip + ":54321"
		r.Header.Set("Upgrade", "websocket")
		r.Header.Set("Connection", "upgrade")
		w := httptest.NewRecorder()
		servidor.rotear(w, r)
		return w
	}

	// As 2 primeiras passam pelo rate limit (falham no handshake do ResponseRecorder com 400, nao 429).
	for i := 0; i < 2; i++ {
		if w := fazerPedidoWS("203.0.113.10"); w.Code == http.StatusTooManyRequests {
			t.Fatalf("tentativa %d nao devia ser bloqueada por rate limit", i+1)
		}
	}
	// A 3a do mesmo IP deve receber 429.
	w3 := fazerPedidoWS("203.0.113.10")
	if w3.Code != http.StatusTooManyRequests {
		t.Fatalf("3a tentativa do mesmo IP devia receber 429, recebeu %d", w3.Code)
	}
	if w3.Header().Get("Retry-After") != "60" {
		t.Fatalf("esperava Retry-After: 60, veio %q", w3.Header().Get("Retry-After"))
	}
	// Outro IP continua liberado.
	if wOutro := fazerPedidoWS("203.0.113.11"); wOutro.Code == http.StatusTooManyRequests {
		t.Fatal("outro IP nao devia ser afetado pelo rate limit")
	}
}

func TestDashboardEMetricas(t *testing.T) {
	servidor := subirServidorDeTeste(t)

	wDash := httptest.NewRecorder()
	servidor.rotear(wDash, httptest.NewRequest(http.MethodGet, "/dashboard", nil))
	if wDash.Code != http.StatusOK {
		t.Fatalf("/dashboard: esperava 200, veio %d", wDash.Code)
	}
	html := wDash.Body.String()
	for _, esperado := range []string{"GreenLabs 2.0", "#05070A", "#0F1520", "#37FF94", "#53A8FF"} {
		if !strings.Contains(html, esperado) {
			t.Errorf("/dashboard sem trecho esperado %q", esperado)
		}
	}

	wMet := httptest.NewRecorder()
	servidor.rotear(wMet, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if wMet.Code != http.StatusOK {
		t.Fatalf("/metrics: esperava 200, veio %d", wMet.Code)
	}
	met := wMet.Body.String()
	for _, metrica := range []string{
		"greenlabs_active_connections",
		"greenlabs_active_rooms",
		"greenlabs_messages_relayed_total",
		"greenlabs_uptime_seconds",
	} {
		if !strings.Contains(met, metrica) {
			t.Errorf("/metrics sem metrica %q", metrica)
		}
	}
}

func TestSFUTransceiversVP8EREMBFloor(t *testing.T) {
	t.Setenv("GREENLABS_SFU_MIN_BITRATE", "1200000")
	s := NovoSFU(0, "127.0.0.1")
	defer s.FecharMidia()

	if s.minBitrate != 1200000 {
		t.Fatalf("minBitrate=%v, esperava 1200000", s.minBitrate)
	}

	var ofertaSDP string
	if err := s.Entrar("sala-multi", "peer-1", func(dados []byte) {
		var msg struct {
			Tipo string `json:"type"`
			SDP  struct {
				SDP string `json:"sdp"`
			} `json:"sdp"`
		}
		if json.Unmarshal(dados, &msg) == nil && msg.Tipo == "offer" {
			ofertaSDP = msg.SDP.SDP
		}
	}); err != nil {
		t.Fatal(err)
	}
	defer s.Sair("sala-multi", "peer-1")

	if strings.Count(ofertaSDP, "m=video ") != 2 {
		t.Fatalf("esperava 2 m-lines de video (tela + camera), encontrou %d", strings.Count(ofertaSDP, "m=video "))
	}
	if strings.Count(ofertaSDP, "m=audio ") != 2 {
		t.Fatalf("esperava 2 m-lines de audio, encontrou %d", strings.Count(ofertaSDP, "m=audio "))
	}
	if !strings.Contains(ofertaSDP, "H264/90000") || !strings.Contains(ofertaSDP, "VP8/90000") {
		t.Fatalf("oferta SFU devia anunciar H264 e VP8:\n%s", ofertaSDP)
	}
}

func TestSenhaGlobalDoServidor(t *testing.T) {
	// Sem senha global -> serverProtected=false.
	servidorAberto := subirServidorDeTeste(t)
	wAberto := httptest.NewRecorder()
	servidorAberto.rotear(wAberto, httptest.NewRequest(http.MethodGet, "/stats", nil))
	var statsAberto respostaEstatisticas
	if err := json.Unmarshal(wAberto.Body.Bytes(), &statsAberto); err != nil {
		t.Fatal(err)
	}
	if statsAberto.Estatisticas.ServerProtected {
		t.Fatal("sem GREENLABS_SERVER_PASSWORD, serverProtected devia ser false")
	}

	// Com senha global ativa.
	const senhaGlobal = "servidor-chave-ultra"
	t.Setenv("GREENLABS_SERVER_PASSWORD", senhaGlobal)
	servidor := subirServidorDeTeste(t)
	endereco := fmt.Sprintf("127.0.0.1:%d", servidor.Port)

	// /stats expoe serverProtected=true e nunca vaza a senha.
	wStats := httptest.NewRecorder()
	servidor.rotear(wStats, httptest.NewRequest(http.MethodGet, "/stats", nil))
	if strings.Contains(wStats.Body.String(), senhaGlobal) {
		t.Fatal("senha do servidor vazou em /stats")
	}
	var statsProtegido respostaEstatisticas
	if err := json.Unmarshal(wStats.Body.Bytes(), &statsProtegido); err != nil {
		t.Fatal(err)
	}
	if !statsProtegido.Estatisticas.ServerProtected {
		t.Fatal("com GREENLABS_SERVER_PASSWORD, serverProtected devia ser true")
	}

	// /dashboard exibe o selo de servidor protegido por senha.
	wDash := httptest.NewRecorder()
	servidor.rotear(wDash, httptest.NewRequest(http.MethodGet, "/dashboard", nil))
	if !strings.Contains(wDash.Body.String(), "Servidor protegido por senha") {
		t.Fatal("/dashboard devia conter o selo 'Servidor protegido por senha'")
	}

	// Cliente sem senha -> 4001 "Senha do servidor incorreta".
	semSenha := conectar(t, endereco)
	defer semSenha.fechar()
	semSenha.enviar(t, `{"type":"join","roomId":"geral","name":"SemSenha"}`)
	if cod, mot := semSenha.lerFechamento(t); cod != 4001 || mot != "Senha do servidor incorreta" {
		t.Fatalf("sem senha: esperava 4001 'Senha do servidor incorreta', veio %d %q", cod, mot)
	}

	// Cliente com senha errada -> 4001 "Senha do servidor incorreta".
	errada := conectar(t, endereco)
	defer errada.fechar()
	errada.enviar(t, `{"type":"join","roomId":"geral","name":"Errada","serverPassword":"nope"}`)
	if cod, mot := errada.lerFechamento(t); cod != 4001 || mot != "Senha do servidor incorreta" {
		t.Fatalf("senha errada: esperava 4001 'Senha do servidor incorreta', veio %d %q", cod, mot)
	}

	// Cliente autenticando via "password" (fallback) entra na sala aberta.
	p1 := conectar(t, endereco)
	defer p1.fechar()
	p1.enviar(t, `{"type":"join","roomId":"geral","name":"P1","password":"`+senhaGlobal+`"}`)
	p1.receberTipo(t, "joined")

	// Outro cliente autenticando via "serverPassword" entra na mesma sala aberta.
	p2 := conectar(t, endereco)
	defer p2.fechar()
	p2.enviar(t, `{"type":"join","roomId":"geral","name":"P2","serverPassword":"`+senhaGlobal+`"}`)
	if j := p2.receberTipo(t, "joined"); j["count"].(float64) != 2 {
		t.Fatalf("esperava count=2, veio %v", j["count"])
	}

	// Outro cliente autenticando via "senha" (fallback) tambem entra.
	p3 := conectar(t, endereco)
	defer p3.fechar()
	p3.enviar(t, `{"type":"join","roomId":"geral","name":"P3","senha":"`+senhaGlobal+`"}`)
	if j := p3.receberTipo(t, "joined"); j["count"].(float64) != 3 {
		t.Fatalf("esperava count=3, veio %v", j["count"])
	}

	// Senha global + senha de sala independente.
	vip1 := conectar(t, endereco)
	defer vip1.fechar()
	vip1.enviar(t, `{"type":"join","roomId":"vip","name":"VIP1","serverPassword":"`+senhaGlobal+`","password":"sala-secreta"}`)
	vip1.receberTipo(t, "joined")

	// Senha do servidor correta, mas senha da sala errada -> 4001 "Senha incorreta".
	vipErrado := conectar(t, endereco)
	defer vipErrado.fechar()
	vipErrado.enviar(t, `{"type":"join","roomId":"vip","name":"Intruso","serverPassword":"`+senhaGlobal+`","password":"errada"}`)
	if cod, mot := vipErrado.lerFechamento(t); cod != 4001 || mot != "Senha incorreta" {
		t.Fatalf("sala vip senha errada: esperava 4001 'Senha incorreta', veio %d %q", cod, mot)
	}

	// Senha do servidor correta + senha da sala correta -> entra normalmente.
	vip2 := conectar(t, endereco)
	defer vip2.fechar()
	vip2.enviar(t, `{"type":"join","roomId":"vip","name":"VIP2","serverPassword":"`+senhaGlobal+`","senha":"sala-secreta"}`)
	if j := vip2.receberTipo(t, "joined"); j["count"].(float64) != 2 {
		t.Fatalf("VIP2 devia entrar na sala vip, count=%v", j["count"])
	}
}

func TestSFUOpusFECNACKPLIDebounceEUDPBuffer(t *testing.T) {
	// Padrao de buffer UDP = 16 MiB.
	t.Setenv("GREENLABS_SFU_UDP_BUFFER", "")
	if got := lerBufferUDPSFU(); got != 16<<20 {
		t.Fatalf("buffer UDP padrao=%d, esperava %d (16 MiB)", got, 16<<20)
	}

	// Configuravel via GREENLABS_SFU_UDP_BUFFER.
	t.Setenv("GREENLABS_SFU_UDP_BUFFER", "12582912")
	s := NovoSFU(0, "127.0.0.1")
	defer s.FecharMidia()
	if s.udpBuffer != 12582912 {
		t.Fatalf("udpBuffer=%d, esperava 12582912", s.udpBuffer)
	}

	var ofertaSDP string
	if err := s.Entrar("sala-qualidade", "peer-q", func(dados []byte) {
		var msg struct {
			Tipo string `json:"type"`
			SDP  struct {
				SDP string `json:"sdp"`
			} `json:"sdp"`
		}
		if json.Unmarshal(dados, &msg) == nil && msg.Tipo == "offer" {
			ofertaSDP = msg.SDP.SDP
		}
	}); err != nil {
		t.Fatal(err)
	}
	defer s.Sair("sala-qualidade", "peer-q")

	// Opus FEC + stereo + minptime=10.
	if !strings.Contains(ofertaSDP, "minptime=10;useinbandfec=1;stereo=1;sprop-stereo=1") {
		t.Fatalf("oferta SFU sem parametros Opus FEC/stereo:\n%s", ofertaSDP)
	}
	// H.264 (Constrained Baseline, Baseline, Main) + VP8 + NACK/PLI/FIR/REMB.
	for _, trecho := range []string{
		"profile-level-id=42e01f",
		"profile-level-id=42001f",
		"profile-level-id=4d001f",
		"VP8/90000",
		"a=rtcp-fb:102 nack\r\n",
		"a=rtcp-fb:102 nack pli\r\n",
		"a=rtcp-fb:102 ccm fir\r\n",
		"a=rtcp-fb:102 goog-remb\r\n",
		"a=rtcp-fb:96 nack\r\n",
		"a=rtcp-fb:96 nack pli\r\n",
		"a=rtcp-fb:96 ccm fir\r\n",
		"a=rtcp-fb:96 goog-remb\r\n",
	} {
		if !strings.Contains(ofertaSDP, trecho) {
			t.Errorf("oferta SFU sem trecho esperado %q", trecho)
		}
	}

	// Debounce de PLI: bloqueia abaixo de 300ms e libera a partir de 300ms.
	f := &faixaEncaminhada{}
	t0 := time.Now()
	if !f.permitirChave(t0) {
		t.Fatal("primeiro PLI devia ser permitido")
	}
	for _, dt := range []time.Duration{50 * time.Millisecond, 150 * time.Millisecond, 299 * time.Millisecond} {
		if f.permitirChave(t0.Add(dt)) {
			t.Fatalf("PLI com dt=%v devia ter sido debounced (<%v)", dt, intervaloMinimoPLI)
		}
	}
	if !f.permitirChave(t0.Add(intervaloMinimoPLI)) {
		t.Fatalf("PLI em dt=%v devia ser liberado", intervaloMinimoPLI)
	}
	if !f.permitirChave(t0.Add(intervaloMinimoPLI + atrasoRetryPLI)) {
		t.Fatalf("retry PLI apos %v devia ser liberado", atrasoRetryPLI)
	}
}

func TestFanOutNaoBloqueanteDropOldest(t *testing.T) {
	f := &faixaEncaminhada{}
	lento := &assinanteFaixa{
		peer:  "lento",
		faixa: f,
		fila:  make(chan *pacoteRTP, 2),
		parar: make(chan struct{}),
	}
	rapido := &assinanteFaixa{
		peer:  "rapido",
		faixa: f,
		fila:  make(chan *pacoteRTP, 32),
		parar: make(chan struct{}),
	}
	defer lento.fechar()
	defer rapido.fechar()

	if !f.adicionarAssinante(lento) || !f.adicionarAssinante(rapido) {
		t.Fatal("falha ao registrar assinantes")
	}

	const total = 20
	for i := 0; i < total; i++ {
		p := obterPacoteRTP()
		p.buf[0] = byte(i)
		p.n = 1
		f.encaminharPacote(p)
	}

	// Assinante rapido recebeu todos os 20 pacotes sem bloqueio pelo assinante lento.
	if got := len(rapido.fila); got != total {
		t.Fatalf("assinante rapido recebeu %d/%d pacotes", got, total)
	}
	for i := 0; i < total; i++ {
		p := <-rapido.fila
		if p.buf[0] != byte(i) {
			t.Fatalf("pacote fora de ordem no assinante rapido: got=%d want=%d", p.buf[0], i)
		}
		p.liberar()
	}

	// Assinante lento manteve os 2 pacotes mais recentes (drop-oldest).
	if got := len(lento.fila); got != 2 {
		t.Fatalf("assinante lento devia ter 2 pacotes na fila, tem %d", got)
	}
	p1 := <-lento.fila
	p2 := <-lento.fila
	if p1.buf[0] != byte(total-2) || p2.buf[0] != byte(total-1) {
		t.Fatalf("drop-oldest incorreto: got=[%d, %d] want=[%d, %d]", p1.buf[0], p2.buf[0], total-2, total-1)
	}
	p1.liberar()
	p2.liberar()
}
