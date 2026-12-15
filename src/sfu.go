package main

// SFU: um retransmissor de mídia.
//
// Sem ele o GreenLabs é uma malha - cada pessoa manda o próprio vídeo direto
// para cada uma das outras. Isso tem dois problemas que aparecem juntos:
//
//   1. O upload de quem transmite é multiplicado pelo tamanho da sala. Numa
//      chamada de 10 pessoas em 1080p são 40 Mbps saindo da máquina dele.
//
//   2. Os dois lados precisam se achar através dos roteadores. Quando a
//      travessia de NAT falha - e falha com frequência - não há vídeo nenhum,
//      mesmo com a sinalização funcionando perfeitamente.
//
// Com o SFU cada pessoa mantém UMA conexão, com o servidor. Ele recebe uma vez
// e reenvia para todos. O upload de quem transmite para de crescer com a sala, e
// o problema de NAT some: o servidor tem endereço público, então todo mundo
// alcança ele mesmo quando não alcançaria uns aos outros.
//
// O preço é o servidor passar a tocar mídia: banda e CPU proporcionais ao
// número de espectadores. Por isso ele é opcional, ligado por --sfu.

import (
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/rtcp"
	"github.com/pion/webrtc/v4"
)

// Identificador do participante virtual que representa o servidor dentro da
// sala. Os clientes veem o SFU como se fosse mais uma pessoa, e é por isso que
// nenhum deles precisou mudar para funcionar com ele.
const IDdoSFU = "sfu"

const (
	// MTU Ethernet + cabecalhos RTP para leitura sem alocacao por pacote.
	tamanhoBufferRTP = 1500

	// Filas desacopladas por assinante: video acomoda rajadas completas de IDR
	// 1080p/4K sem falso descarte em espectadores saudaveis; audio prioriza
	// latencia minima.
	filaPacotesVideo = 256
	filaPacotesAudio = 64

	// Intervalo minimo entre PLIs encaminhados ao publicador por faixa.
	// Evita inundar o encoder com IDRs seguidos quando varios espectadores
	// entram ou pedem quadro-chave ao mesmo tempo.
	intervaloMinimoPLI = 300 * time.Millisecond

	// Segunda tentativa de PLI apos um assinante vincular na faixa de video.
	atrasoRetryPLI = 400 * time.Millisecond

	// Buffers de socket UDP do mux de midia (padrao 16 MiB com fallback 8 MiB).
	bufferUDPPadrao   = 16 << 20
	bufferUDPFallback = 8 << 20
	bufferUDPMaximo   = 128 << 20

	// Parametros SDP do Opus para audio estereo de alta qualidade + FEC em banda.
	opusSDPFmtpLine = "minptime=10;useinbandfec=1;stereo=1;sprop-stereo=1"
)

// pacoteRTP representa um pacote RTP bruto compartilhado somente-leitura entre
// todos os assinantes de uma faixa atraves de contagem de referencias.
type pacoteRTP struct {
	buf  []byte
	n    int
	refs atomic.Int32
}

var poolPacoteRTP = sync.Pool{
	New: func() any {
		return &pacoteRTP{
			buf: make([]byte, tamanhoBufferRTP),
		}
	},
}

func obterPacoteRTP() *pacoteRTP {
	p := poolPacoteRTP.Get().(*pacoteRTP)
	p.n = 0
	p.refs.Store(0)
	return p
}

func (p *pacoteRTP) liberar() {
	if p.refs.Add(-1) == 0 {
		p.n = 0
		poolPacoteRTP.Put(p)
	}
}

// assinanteFaixa desacopla a entrega de RTP para um unico espectador. Cada
// espectador tem seu proprio TrackLocalStaticRTP e fila limitada com politica
// drop-oldest sob congestionamento: um par lento nunca atrasa o publicador nem
// os outros espectadores da sala.
type assinanteFaixa struct {
	*webrtc.TrackLocalStaticRTP
	peer       string
	faixa      *faixaEncaminhada
	sender     *webrtc.RTPSender
	fila       chan *pacoteRTP
	parar      chan struct{}
	fechado    atomic.Bool
	fecharVez  sync.Once
	aoVincular func()
}

func (a *assinanteFaixa) Bind(ctx webrtc.TrackLocalContext) (webrtc.RTPCodecParameters, error) {
	codec, err := a.TrackLocalStaticRTP.Bind(ctx)
	if err == nil && a.aoVincular != nil {
		a.aoVincular()
	}
	return codec, err
}

func (a *assinanteFaixa) enfileirar(p *pacoteRTP) {
	if a.fechado.Load() {
		p.liberar()
		return
	}
	select {
	case a.fila <- p:
		return
	default:
		// Fila cheia: descarta o pacote mais antigo (drop-oldest) para manter
		// latencia minima sem travar o fan-out dos demais participantes.
		select {
		case antigo := <-a.fila:
			antigo.liberar()
		default:
		}
		select {
		case a.fila <- p:
			return
		default:
			p.liberar()
		}
	}
}

func (a *assinanteFaixa) iniciar() {
	go func() {
		for {
			select {
			case <-a.parar:
				a.drenarFila()
				return
			case p := <-a.fila:
				if !a.fechado.Load() {
					_, _ = a.TrackLocalStaticRTP.Write(p.buf[:p.n])
				}
				p.liberar()
			}
		}
	}()
}

func (a *assinanteFaixa) drenarFila() {
	for {
		select {
		case p := <-a.fila:
			p.liberar()
		default:
			return
		}
	}
}

func (a *assinanteFaixa) fechar() {
	a.fecharVez.Do(func() {
		a.fechado.Store(true)
		close(a.parar)
	})
}

// faixaEncaminhada é uma faixa que alguém publicou e que o servidor reenvia.
type faixaEncaminhada struct {
	id             string
	streamID       string
	sala           string
	dono           string // peerId de quem publicou
	origem         *webrtc.TrackRemote
	codec          webrtc.RTPCodecCapability
	assinantesMu   sync.Mutex
	assinantes     atomic.Pointer[[]*assinanteFaixa]
	encerrada      bool
	chaveMu        sync.Mutex
	ultimaChave    time.Time
	repetindoChave bool
}

// Muitos espectadores podem perder o mesmo quadro. Um PLI por intervalo
// recupera todos sem obrigar o publicador a produzir milhares de quadros-chave.
func (f *faixaEncaminhada) permitirChave(agora time.Time) bool {
	f.chaveMu.Lock()
	defer f.chaveMu.Unlock()
	if !f.ultimaChave.IsZero() && agora.Sub(f.ultimaChave) < intervaloMinimoPLI {
		return false
	}
	f.ultimaChave = agora
	return true
}

func (f *faixaEncaminhada) adicionarAssinante(a *assinanteFaixa) bool {
	f.assinantesMu.Lock()
	defer f.assinantesMu.Unlock()
	if f.encerrada {
		return false
	}
	var atual []*assinanteFaixa
	if ptr := f.assinantes.Load(); ptr != nil {
		atual = *ptr
	}
	nova := make([]*assinanteFaixa, len(atual)+1)
	copy(nova, atual)
	nova[len(atual)] = a
	f.assinantes.Store(&nova)
	return true
}

func (f *faixaEncaminhada) removerAssinante(a *assinanteFaixa) {
	f.assinantesMu.Lock()
	defer f.assinantesMu.Unlock()
	ptr := f.assinantes.Load()
	if ptr == nil || len(*ptr) == 0 {
		return
	}
	atual := *ptr
	nova := make([]*assinanteFaixa, 0, len(atual))
	for _, item := range atual {
		if item != a {
			nova = append(nova, item)
		}
	}
	f.assinantes.Store(&nova)
}

func (f *faixaEncaminhada) encerrarAssinantes() []*assinanteFaixa {
	f.assinantesMu.Lock()
	f.encerrada = true
	var antigos []*assinanteFaixa
	if ptr := f.assinantes.Load(); ptr != nil {
		antigos = *ptr
	}
	vazio := []*assinanteFaixa{}
	f.assinantes.Store(&vazio)
	f.assinantesMu.Unlock()

	for _, a := range antigos {
		a.fechar()
	}
	return antigos
}

func (f *faixaEncaminhada) encaminharPacote(p *pacoteRTP) {
	ptr := f.assinantes.Load()
	if ptr == nil || len(*ptr) == 0 {
		p.n = 0
		poolPacoteRTP.Put(p)
		return
	}
	lista := *ptr
	p.refs.Store(int32(len(lista)))
	for _, a := range lista {
		a.enfileirar(p)
	}
}

type sessaoSFU struct {
	peer    string
	conexao *webrtc.PeerConnection
	enviar  func([]byte)

	mu                  sync.Mutex
	saidas              map[string]*assinanteFaixa // faixaID -> assinante desacoplado
	fechada             bool
	candidatosPendentes []webrtc.ICECandidateInit
	ofertaEnviada       bool
	iceSaidaPendentes   [][]byte

	// Uma oferta nossa esperando resposta. Enquanto houver, não dá para fazer
	// outra: o WebRTC recusa com "have-local-offer -> SetLocal(offer)". Quando
	// aparece faixa nova nesse meio-tempo, fica anotado aqui e a renegociação
	// sai assim que a resposta chegar.
	renegociarDepois bool
	oferecendo       bool
}

// SFU guarda as sessões por sala e faz o encaminhamento entre elas.
type SFU struct {
	mu           sync.RWMutex
	salas        map[string]map[string]*sessaoSFU // sala -> peerId -> sessão
	faixas       map[string][]*faixaEncaminhada   // sala -> faixas publicadas
	api          *webrtc.API
	config       webrtc.Configuration
	minBitrate   float32
	udpBuffer    int
	fecharMidia  func() error
	fecharUmaVez sync.Once
}

func lerBufferUDPSFU() int {
	return limiteDoAmbiente("GREENLABS_SFU_UDP_BUFFER", bufferUDPPadrao, bufferUDPMaximo)
}

func configurarBufferUDP(conexao *net.UDPConn, desejado int) {
	aplicar := func(nome string, fn func(int) error) {
		if err := fn(desejado); err != nil {
			if desejado > bufferUDPFallback {
				if errFallback := fn(bufferUDPFallback); errFallback == nil {
					avisoSFU("buffer UDP de %s em %d bytes recusado (%v); aplicado fallback de 8 MiB", nome, desejado, err)
					return
				}
			}
			avisoSFU("nao consegui aumentar o buffer UDP de %s para %d bytes: %v", nome, desejado, err)
		}
	}
	aplicar("recepcao", conexao.SetReadBuffer)
	aplicar("envio", conexao.SetWriteBuffer)
}

// NovoSFU monta o retransmissor.
//
// portaMidia é a porta UDP em que toda a mídia entra e sai. Fixar uma só
// importa muito em painel de jogos: lá se aloca um punhado de portas, e o
// resto não é encaminhado. Sem isso o pion sorteia uma porta efêmera por
// conexão, nenhuma delas chega de fora, e o participante fica com "connecting"
// até estourar o tempo.
//
// enderecoPublico é o endereço que o servidor anuncia. Num container ele só
// enxerga o próprio IP privado (172.18.0.x) e é isso que sai nos candidatos -
// inalcançável para quem está na internet. Em branco, o servidor descobre
// sozinho pelo STUN.
func NovoSFU(portaMidia int, enderecoPublico string) *SFU {
	var fecharMidia func() error
	// MediaEngine só com o que os clientes do GreenLabs falam: H.264 (Constrained
	// Baseline, Baseline e Main), VP8 e Opus estéreo com FEC em banda.
	motor := &webrtc.MediaEngine{}
	for _, h264 := range []struct {
		fmtp string
		pt   webrtc.PayloadType
	}{
		{"level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42e01f", 102},
		{"level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42001f", 106},
		{"level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=4d001f", 108},
	} {
		if err := motor.RegisterCodec(webrtc.RTPCodecParameters{
			RTPCodecCapability: webrtc.RTPCodecCapability{
				MimeType:     webrtc.MimeTypeH264,
				ClockRate:    90000,
				SDPFmtpLine:  h264.fmtp,
				RTCPFeedback: feedbackDeVideo(),
			},
			PayloadType: h264.pt,
		}, webrtc.RTPCodecTypeVideo); err != nil {
			erroSFU("nao foi possivel registrar H.264 (%s): %v", h264.fmtp, err)
		}
	}
	// VP8 registrado como alternativa ao H.264: navegadores ou dispositivos
	// sem perfil H.264 compatível ainda conseguem negociar vídeo.
	if err := motor.RegisterCodec(webrtc.RTPCodecParameters{
		RTPCodecCapability: webrtc.RTPCodecCapability{
			MimeType:     webrtc.MimeTypeVP8,
			ClockRate:    90000,
			RTCPFeedback: feedbackDeVideo(),
		},
		PayloadType: 96,
	}, webrtc.RTPCodecTypeVideo); err != nil {
		erroSFU("nao foi possivel registrar VP8: %v", err)
	}
	if err := motor.RegisterCodec(webrtc.RTPCodecParameters{
		RTPCodecCapability: webrtc.RTPCodecCapability{
			MimeType:    webrtc.MimeTypeOpus,
			ClockRate:   48000,
			Channels:    2,
			SDPFmtpLine: opusSDPFmtpLine,
		},
		PayloadType: 111,
	}, webrtc.RTPCodecTypeAudio); err != nil {
		erroSFU("nao foi possivel registrar Opus: %v", err)
	}

	// A extensao de cabecalho "mid" no RTP.
	//
	// Sem ela o servidor so consegue associar um pacote a uma faixa se o SSRC
	// tiver sido anunciado no SDP. O navegador que comeca a transmitir com
	// replaceTrack numa m-line ja negociada NAO anuncia SSRC nenhum: ele
	// simplesmente comeca a mandar. Sem a extensao, esses pacotes chegam e sao
	// descartados - a tela "nao aparecia para ninguem", sem erro em lugar
	// nenhum.
	//
	// Ela nao vem de graca porque nao chamamos RegisterDefaultCodecs: registrar
	// tudo faria o servidor aceitar VP8 de um lado e H.264 de outro, e o SFU
	// repassa pacote, nao transcodifica.
	const midURI = "urn:ietf:params:rtp-hdrext:sdes:mid"
	for _, tipo := range []webrtc.RTPCodecType{webrtc.RTPCodecTypeVideo, webrtc.RTPCodecTypeAudio} {
		if err := motor.RegisterHeaderExtension(
			webrtc.RTPHeaderExtensionCapability{URI: midURI}, tipo); err != nil {
			erroSFU("nao foi possivel registrar a extensao mid: %v", err)
		}
	}

	ajustes := webrtc.SettingEngine{}

	// O papel do DTLS deste lado fica FIXO em servidor.
	//
	// Quem oferece primeiro e o servidor, com setup:actpass; o cliente responde
	// "active" e vira o cliente do DTLS, o que faz este lado ser o servidor.
	// Mas quando e o CLIENTE que oferece depois - e ele oferece, ao comecar a
	// transmitir - o Pion escolhia o papel de novo, do zero, e podia escolher o
	// oposto. Trocar de papel no meio de uma conexao ja estabelecida e
	// justamente o que o navegador recusa com:
	//
	//   Failed to set remote answer sdp: Failed to apply the description for
	//   m= section with mid='0': Failed to set SSL role for the transport
	//
	// Compartilhar tela pelo site e pelo celular nao aparecia para ninguem por
	// causa disto. Fixar o papel faz a renegociacao vinda do cliente valer.
	ajustes.SetAnsweringDTLSRole(webrtc.DTLSRoleServer)
	// Janela ampla de replay SRTP/SRTCP para permitir retransmissoes NACK e
	// reordenacao de pacotes em rajadas 1080p60/4K sem descarte silencioso.
	ajustes.SetSRTPReplayProtectionWindow(512)
	ajustes.SetSRTCPReplayProtectionWindow(512)

	udpBuffer := lerBufferUDPSFU()
	if portaMidia > 0 {
		conexao, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4zero, Port: portaMidia})
		if err != nil {
			erroSFU("nao consegui abrir a porta de midia %d: %v", portaMidia, err)
			erroSFU("seguindo com porta sorteada; quem estiver fora da rede pode nao conectar")
		} else {
			// Buffer de recepcao/envio grande (16 MiB por padrao, fallback 8 MiB,
			// configuravel via GREENLABS_SFU_UDP_BUFFER) para absorver rajadas de
			// quadros-chave em 1080p60/4K e fan-out simultaneo sem perda no kernel.
			configurarBufferUDP(conexao, udpBuffer)
			mux := webrtc.NewICEUDPMux(nil, conexao)
			ajustes.SetICEUDPMux(mux)
			fecharMidia = mux.Close
			registrar("[sfu] midia em udp/%d", portaMidia)
		}
	}

	if enderecoPublico == "" {
		enderecoPublico = descobrirIPPublico()
	}
	if enderecoPublico != "" {
		// Host e não Srflx. Tentei srflx primeiro, para o candidato público ser
		// ACRESCENTADO e o local continuar valendo em rede caseira. Só que o
		// candidato srflx carrega o endereço privado do contêiner como
		// endereço relacionado, e nem toda implementação de ICE casa o par: o
		// navegador conectava em um segundo e o cliente em C++ ficava trinta
		// segundos tentando até desistir.
		//
		// Como host o endereço público SUBSTITUI o privado. Quem hospeda em
		// casa e chama gente da própria rede perde o caminho curto e passa a
		// sair e voltar pelo roteador - custa um pouco de latência, e é o
		// preço de funcionar para todo mundo.
		ajustes.SetNAT1To1IPs([]string{enderecoPublico}, webrtc.ICECandidateTypeHost)
		registrar("[sfu] anunciando o endereco %s", enderecoPublico)
	} else {
		erroSFU("nao descobri o endereco publico; quem estiver fora da rede pode nao conectar")
	}

	return &SFU{
		fecharMidia: fecharMidia,
		salas:       make(map[string]map[string]*sessaoSFU),
		faixas:      make(map[string][]*faixaEncaminhada),
		minBitrate:  float32(limiteDoAmbiente("GREENLABS_SFU_MIN_BITRATE", 800000, 50000000)),
		udpBuffer:   udpBuffer,
		api: webrtc.NewAPI(webrtc.WithMediaEngine(motor),
			webrtc.WithSettingEngine(ajustes)),
		config: webrtc.Configuration{
			ICEServers: []webrtc.ICEServer{
				{URLs: []string{"stun:stun.l.google.com:19302"}},
			},
		},
	}
}

// FecharMidia libera a porta compartilhada depois que as sessoes forem encerradas.
func (s *SFU) FecharMidia() {
	s.fecharUmaVez.Do(func() {
		if s.fecharMidia != nil {
			_ = s.fecharMidia()
		}
	})
}

// descobrirIPPublico pergunta a um servidor STUN qual endereço o mundo vê.
//
// É uma requisição STUN mínima, escrita à mão: a biblioteca só expõe isso
// dentro de uma conexão, e aqui a resposta é necessária antes de existir
// conexão nenhuma.
func descobrirIPPublico() string {
	conexao, err := net.Dial("udp", "stun.l.google.com:19302")
	if err != nil {
		return ""
	}
	defer conexao.Close()

	// Binding Request: tipo 0x0001, sem atributos, com o cookie mágico.
	pedido := make([]byte, 20)
	binary.BigEndian.PutUint16(pedido[0:2], 0x0001)
	binary.BigEndian.PutUint32(pedido[4:8], 0x2112A442)
	if _, err := rand.Read(pedido[8:20]); err != nil {
		return ""
	}
	if _, err := conexao.Write(pedido); err != nil {
		return ""
	}

	_ = conexao.SetReadDeadline(time.Now().Add(3 * time.Second))
	resposta := make([]byte, 512)
	n, err := conexao.Read(resposta)
	if err != nil || n < 20 {
		return ""
	}

	// Percorre os atributos até achar XOR-MAPPED-ADDRESS (0x0020).
	corpo := resposta[20:n]
	for len(corpo) >= 4 {
		tipo := binary.BigEndian.Uint16(corpo[0:2])
		tamanho := int(binary.BigEndian.Uint16(corpo[2:4]))
		if len(corpo) < 4+tamanho {
			return ""
		}
		valor := corpo[4 : 4+tamanho]

		if tipo == 0x0020 && len(valor) >= 8 && valor[1] == 0x01 {
			// IPv4, com os bytes em XOR com o cookie.
			ip := make(net.IP, 4)
			for i := 0; i < 4; i++ {
				ip[i] = valor[4+i] ^ pedido[4+i]
			}
			return ip.String()
		}

		// Atributos são alinhados em 4 bytes.
		avanco := 4 + tamanho
		if resto := avanco % 4; resto != 0 {
			avanco += 4 - resto
		}
		if avanco > len(corpo) {
			return ""
		}
		corpo = corpo[avanco:]
	}
	return ""
}

func feedbackDeVideo() []webrtc.RTCPFeedback {
	// nack: peça o pacote que se perdeu. pli: peça um quadro-chave inteiro
	// quando não der para recuperar. Sem os dois, um pacote perdido quebra a
	// imagem até o próximo IDR natural.
	return []webrtc.RTCPFeedback{
		{Type: "goog-remb"},
		{Type: "ccm", Parameter: "fir"},
		{Type: "nack"},
		{Type: "nack", Parameter: "pli"},
	}
}

// Entrar cria a conexão do participante com o servidor e devolve a oferta.
//
// enviar é como o SFU manda mensagens de volta para aquele participante, pela
// mesma sinalização que os clientes já usam.
func (s *SFU) Entrar(sala, peer string, enviar func([]byte)) error {
	conexao, err := s.api.NewPeerConnection(s.config)
	if err != nil {
		return err
	}

	sessao := &sessaoSFU{
		peer:    peer,
		conexao: conexao,
		enviar:  enviar,
		saidas:  make(map[string]*assinanteFaixa),
	}

	// Transceivers de recepção: pré-alocamos 2 de vídeo e 2 de áudio para
	// permitir publicação simultânea de tela + câmera (e áudio do sistema + microfone)
	// sem precisar esperar uma renegociação extra para abrir novas m-lines.
	for _, tipo := range []webrtc.RTPCodecType{
		webrtc.RTPCodecTypeVideo,
		webrtc.RTPCodecTypeVideo,
		webrtc.RTPCodecTypeAudio,
		webrtc.RTPCodecTypeAudio,
	} {
		if _, err := conexao.AddTransceiverFromKind(tipo,
			webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly}); err != nil {
			conexao.Close()
			return err
		}
	}

	conexao.OnICECandidate(func(c *webrtc.ICECandidate) {
		if c == nil {
			return // fim da coleta
		}
		pacote := mensagemDeCandidato(c.ToJSON())
		sessao.mu.Lock()
		if sessao.fechada {
			sessao.mu.Unlock()
			return
		}
		if !sessao.ofertaEnviada {
			sessao.iceSaidaPendentes = append(sessao.iceSaidaPendentes, pacote)
			sessao.mu.Unlock()
			return
		}
		sessao.mu.Unlock()
		enviar(pacote)
	})

	conexao.OnTrack(func(faixa *webrtc.TrackRemote, receptor *webrtc.RTPReceiver) {
		s.aoReceberFaixa(sala, peer, faixa)
	})

	conexao.OnConnectionStateChange(func(estado webrtc.PeerConnectionState) {
		infoSFU("midia com %s: %s", curto(peer), estado.String())

		// Quadro-chave só faz sentido depois que o transporte deste
		// participante existe. Pedir antes - que era o que acontecia, junto com
		// a oferta - produzia o quadro cedo demais: ele era repassado enquanto
		// o destinatário ainda estava em "connecting", se perdia, e ninguém
		// pedia outro. A faixa aparecia na lista e nunca decodificava.
		if estado == webrtc.PeerConnectionStateConnected {
			s.pedirChaveDeTudo(sala, peer)
		}

		if estado == webrtc.PeerConnectionStateFailed ||
			estado == webrtc.PeerConnectionStateClosed {
			s.Sair(sala, peer)
		}
	})

	s.mu.Lock()
	if s.salas[sala] == nil {
		s.salas[sala] = make(map[string]*sessaoSFU)
	}
	s.salas[sala][peer] = sessao
	faixasExistentes := append([]*faixaEncaminhada(nil), s.faixas[sala]...)
	s.mu.Unlock()

	// Quem chega já recebe o que os outros estão publicando. Sem isto a pessoa
	// entra numa sala com gente transmitindo e vê tela preta até alguém
	// recomeçar a transmissão.
	assinadas := 0
	for _, f := range faixasExistentes {
		if f.dono == peer {
			continue
		}
		s.assinar(sessao, f)
		assinadas++
	}
	if assinadas > 0 {
		infoSFU("%s entrou numa sala com %d faixa(s) em andamento; ja inscrito",
			curto(peer), assinadas)
	}

	// Uma oferta só, com tudo dentro. Oferecer por faixa deixava a conexão em
	// have-local-offer e a segunda tentativa era recusada - o participante
	// entrava e não recebia nada.
	// O quadro-chave é pedido quando a conexão ficar de pé, em
	// OnConnectionStateChange, e não aqui.
	return s.oferecer(sessao)
}

// pedirChaveDeTudo pede um quadro-chave de cada transmissão que este
// participante está recebendo. É chamado quando a conexão dele fica de pé:
// antes disso o quadro se perderia no caminho.
func (s *SFU) pedirChaveDeTudo(sala, peer string) {
	s.mu.RLock()
	sessao := s.salas[sala][peer]
	faixas := append([]*faixaEncaminhada(nil), s.faixas[sala]...)
	s.mu.RUnlock()
	if sessao == nil {
		return
	}

	pedidas := 0
	for _, f := range faixas {
		if f.dono == peer || f.origem == nil || f.origem.Kind() != webrtc.RTPCodecTypeVideo {
			continue
		}
		sessao.mu.Lock()
		inscrito := sessao.saidas[f.id] != nil
		sessao.mu.Unlock()
		if !inscrito {
			continue
		}
		s.insistirNaChave(sala, f)
		pedidas++
	}
	if pedidas > 0 {
		infoSFU("%s conectou; pedi quadro-chave de %d transmissao(oes)", curto(peer), pedidas)
	}
}

func (s *SFU) oferecer(sessao *sessaoSFU) error {
	// Já há oferta esperando resposta: anota e sai. Insistir agora seria
	// recusado, e o participante ficaria sem receber a faixa nova.
	sessao.mu.Lock()
	if sessao.fechada {
		sessao.mu.Unlock()
		return nil
	}
	if sessao.oferecendo || sessao.conexao.SignalingState() != webrtc.SignalingStateStable {
		sessao.renegociarDepois = true
		sessao.mu.Unlock()
		return nil
	}
	sessao.oferecendo = true
	sessao.mu.Unlock()

	err := func() error {
		defer func() {
			sessao.mu.Lock()
			sessao.oferecendo = false
			sessao.mu.Unlock()
		}()
		oferta, err := sessao.conexao.CreateOffer(nil)
		if err != nil {
			return err
		}
		return sessao.conexao.SetLocalDescription(oferta)
	}()
	if err != nil {
		return err
	}
	// Libera o marcador antes do callback: uma resposta rapida ja pode
	// disparar a proxima oferta. A SignalingState protege a oferta pendente.
	sessao.enviar(mensagemDeDescricao("offer", sessao.conexao.LocalDescription().SDP))

	sessao.mu.Lock()
	sessao.ofertaEnviada = true
	pendentes := sessao.iceSaidaPendentes
	sessao.iceSaidaPendentes = nil
	sessao.mu.Unlock()
	for _, pacote := range pendentes {
		sessao.enviar(pacote)
	}
	return nil
}

// aoReceberFaixa cria a cópia que será reenviada e a entrega a todo mundo que
// já está na sala.
func (s *SFU) aoReceberFaixa(sala, dono string, origem *webrtc.TrackRemote) {
	// O primeiro argumento é o id da FAIXA e precisa ser único; o segundo é o id
	// da STREAM e precisa ser o mesmo para as faixas da mesma pessoa, para o
	// outro lado juntar áudio e vídeo num card só.
	//
	// Os dois eram iguais, e aí áudio e vídeo do mesmo dono tinham o mesmo id.
	// O assinar() guarda o que já entregou em saidas[id], via que aquele id já
	// estava lá e pulava a segunda faixa - sempre. Quem publicava áudio antes
	// perdia o vídeo, e vice-versa. Na oferta isso aparecia como a m-line de
	// vídeo ficando em recvonly enquanto só a de áudio virava sendrecv.
	// Preserve os ids anunciados pelo publicador. Alem de impedir colisao entre
	// duas faixas de video da mesma pessoa, isto permite que `stream-meta` e
	// `stream-ended` continuem identificando a mesma transmissao depois que ela
	// atravessa o SFU.
	faixaID := "greenlabs-" + curto(dono) + "-" + origem.ID()
	if origem.ID() == "" {
		faixaID = "greenlabs-" + curto(dono) + "-" + origem.Kind().String()
	}
	streamID := origem.StreamID()
	if streamID == "" {
		streamID = "greenlabs-" + curto(dono)
	}

	f := &faixaEncaminhada{
		id:       faixaID,
		streamID: streamID,
		sala:     sala,
		dono:     dono,
		origem:   origem,
		codec:    origem.Codec().RTPCodecCapability,
	}

	s.mu.Lock()
	s.faixas[sala] = append(s.faixas[sala], f)
	destinos := make([]*sessaoSFU, 0)
	for id, sessao := range s.salas[sala] {
		if id != dono {
			destinos = append(destinos, sessao)
		}
	}
	s.mu.Unlock()

	infoSFU("%s publicou %s; reenviando para %d", curto(dono), origem.Kind().String(),
		len(destinos))

	for _, destino := range destinos {
		s.assinarComChave(sala, destino, f)
	}

	// Bombeia os pacotes da origem para as filas desacopladas dos assinantes
	// usando buffers RTP reutilizados (sync.Pool) e fan-out nao-bloqueante.
	for {
		p := obterPacoteRTP()
		n, _, err := origem.Read(p.buf)
		if err != nil {
			p.n = 0
			poolPacoteRTP.Put(p)
			break
		}
		p.n = n
		f.encaminharPacote(p)
	}

	s.removerFaixa(sala, f)
}

// pedirChave manda um PLI para quem publica.
//
// Sob demanda, nao em intervalo fixo. Pedir de tempos em tempos parecia
// inofensivo e nao e: um quadro-chave e cerca de dez vezes maior que um normal,
// entao pedir a cada tres segundos joga banda fora o tempo todo para resolver um
// problema que so existe quando alguem acaba de chegar.
func (s *SFU) pedirChave(sala string, f *faixaEncaminhada) {
	if f.origem.Kind() != webrtc.RTPCodecTypeVideo {
		return
	}
	s.mu.RLock()
	sessao := s.salas[sala][f.dono]
	s.mu.RUnlock()
	if sessao == nil {
		return
	}
	if !f.permitirChave(time.Now()) {
		return
	}
	_ = sessao.conexao.WriteRTCP([]rtcp.Packet{
		&rtcp.PictureLossIndication{MediaSSRC: uint32(f.origem.SSRC())},
	})
}

// assinar entrega a faixa a um participante com TrackLocalStaticRTP proprio e
// fila de envio nao-bloqueante.
func (s *SFU) assinar(destino *sessaoSFU, f *faixaEncaminhada) {
	destino.mu.Lock()
	if destino.fechada {
		destino.mu.Unlock()
		return
	}
	if _, jaTem := destino.saidas[f.id]; jaTem {
		destino.mu.Unlock()
		return
	}
	destino.mu.Unlock()

	saida, err := webrtc.NewTrackLocalStaticRTP(f.codec, f.id, f.streamID)
	if err != nil {
		erroSFU("nao foi possivel criar a faixa de saida para %s: %v", curto(destino.peer), err)
		return
	}

	capacidade := filaPacotesAudio
	var aoVincular func()
	if f.origem != nil && f.origem.Kind() == webrtc.RTPCodecTypeVideo {
		capacidade = filaPacotesVideo
		aoVincular = func() {
			s.insistirNaChave(f.sala, f)
		}
	}

	assinante := &assinanteFaixa{
		TrackLocalStaticRTP: saida,
		peer:                destino.peer,
		faixa:               f,
		fila:                make(chan *pacoteRTP, capacidade),
		parar:               make(chan struct{}),
		aoVincular:          aoVincular,
	}

	destino.mu.Lock()
	if destino.fechada {
		destino.mu.Unlock()
		assinante.fechar()
		return
	}
	if _, jaTem := destino.saidas[f.id]; jaTem {
		destino.mu.Unlock()
		assinante.fechar()
		return
	}
	destino.saidas[f.id] = assinante
	destino.mu.Unlock()

	// AddTransceiverFromTrack, e nao AddTrack.
	//
	// O AddTrack REAPROVEITA um transceiver que ja exista com direcao
	// compativel - e o unico que existe e o recvonly que abrimos para a pessoa
	// publicar. O resultado e a m-line de envio dela virando sendrecv e passando
	// a carregar tambem a imagem de OUTRA pessoa.
	//
	// Cada faixa encaminhada ganhando o proprio transceiver sendonly e o
	// desenho certo de qualquer jeito: misturar o que a pessoa publica com o que
	// ela recebe na mesma m-line e o tipo de coisa que funciona ate parar de
	// funcionar.
	transceptor, err := destino.conexao.AddTransceiverFromTrack(assinante,
		webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionSendonly})
	if err != nil {
		erroSFU("nao foi possivel entregar a faixa a %s: %v", curto(destino.peer), err)
		destino.mu.Lock()
		if destino.saidas[f.id] == assinante {
			delete(destino.saidas, f.id)
		}
		destino.mu.Unlock()
		assinante.fechar()
		return
	}

	destino.mu.Lock()
	if destino.fechada || destino.saidas[f.id] != assinante {
		destino.mu.Unlock()
		assinante.fechar()
		_ = destino.conexao.RemoveTrack(transceptor.Sender())
		return
	}
	assinante.sender = transceptor.Sender()
	destino.mu.Unlock()

	if !f.adicionarAssinante(assinante) {
		destino.mu.Lock()
		if destino.saidas[f.id] == assinante {
			delete(destino.saidas, f.id)
		}
		destino.mu.Unlock()
		assinante.fechar()
		_ = destino.conexao.RemoveTrack(transceptor.Sender())
		return
	}

	assinante.iniciar()

	// Ler RTCP nao e opcional. E por este caminho que os interceptadores do
	// Pion processam NACK (retransmissao), e tambem e daqui que chegam NACK,
	// PLI/FIR e REMB dos espectadores.
	go s.lerRTCPDaSaida(f, transceptor.Sender())
}

func (s *SFU) lerRTCPDaSaida(f *faixaEncaminhada, sender *webrtc.RTPSender) {
	for {
		pacotes, _, err := sender.ReadRTCP()
		if err != nil {
			return
		}
		for _, pacote := range pacotes {
			switch feedback := pacote.(type) {
			case *rtcp.PictureLossIndication, *rtcp.FullIntraRequest:
				// O SSRC visto pelo espectador e o da copia local. O publicador
				// conhece o SSRC original, portanto geramos um PLI novo para ele.
				s.pedirChaveParaFaixa(f)
			case *rtcp.TransportLayerNack:
				// Encaminha NACK do espectador ao publicador (SSRC original) para
				// retransmissao imediata de pacotes perdidos sem congelar o video.
				s.encaminharNACK(f, feedback)
			case *rtcp.ReceiverEstimatedMaximumBitrate:
				// O navegador publicador consegue reduzir bitrate com REMB. Troque
				// apenas o SSRC, que mudou ao atravessar o TrackLocalStaticRTP.
				s.encaminharREMB(f, feedback.Bitrate)
			}
		}
	}
}

func (s *SFU) pedirChaveParaFaixa(f *faixaEncaminhada) {
	s.pedirChave(f.sala, f)
}

func (s *SFU) encaminharNACK(f *faixaEncaminhada, nack *rtcp.TransportLayerNack) {
	if f.origem == nil || f.origem.Kind() != webrtc.RTPCodecTypeVideo || nack == nil || len(nack.Nacks) == 0 {
		return
	}
	s.mu.RLock()
	publicador := s.salas[f.sala][f.dono]
	s.mu.RUnlock()
	if publicador == nil {
		return
	}
	copia := append([]rtcp.NackPair(nil), nack.Nacks...)
	_ = publicador.conexao.WriteRTCP([]rtcp.Packet{
		&rtcp.TransportLayerNack{
			MediaSSRC: uint32(f.origem.SSRC()),
			Nacks:     copia,
		},
	})
}

func (s *SFU) encaminharREMB(f *faixaEncaminhada, bitrate float32) {
	if f.origem.Kind() != webrtc.RTPCodecTypeVideo || bitrate <= 0 {
		return
	}
	// Piso de bitrate REMB: evita que um único espectador com conexão ruim
	// derrube a qualidade do publicador para toda a sala.
	if s.minBitrate > 0 && bitrate < s.minBitrate {
		bitrate = s.minBitrate
	}
	s.mu.RLock()
	publicador := s.salas[f.sala][f.dono]
	s.mu.RUnlock()
	if publicador == nil {
		return
	}
	_ = publicador.conexao.WriteRTCP([]rtcp.Packet{
		&rtcp.ReceiverEstimatedMaximumBitrate{
			Bitrate: bitrate,
			SSRCs:   []uint32{uint32(f.origem.SSRC())},
		},
	})
}

// assinarComChave entrega a faixa e pede um quadro-chave a quem publica: sem
// ele o assinante novo fica com tela preta ate o proximo IDR natural.
func (s *SFU) assinarComChave(sala string, destino *sessaoSFU, f *faixaEncaminhada) {
	s.assinar(destino, f)
	if err := s.oferecer(destino); err != nil {
		erroSFU("renegociacao com %s falhou: %v", curto(destino.peer), err)
	}
	s.insistirNaChave(sala, f)
}

// insistirNaChave pede o quadro-chave algumas vezes, espaçado.
//
// Um pedido só é frágil: ele pode sair antes da renegociação terminar, ou
// simplesmente se perder - PLI vai por RTCP, sem garantia de entrega. Quando
// isso acontece, quem está recebendo fica esperando um quadro-chave que nunca
// vem, e a tela fica parada até alguém recomeçar a transmissão.
func (s *SFU) insistirNaChave(sala string, f *faixaEncaminhada) {
	if f.origem == nil || f.origem.Kind() != webrtc.RTPCodecTypeVideo {
		return
	}
	f.chaveMu.Lock()
	if f.repetindoChave {
		f.chaveMu.Unlock()
		return
	}
	f.repetindoChave = true
	f.chaveMu.Unlock()
	go func() {
		defer func() {
			f.chaveMu.Lock()
			f.repetindoChave = false
			f.chaveMu.Unlock()
		}()
		// PLI imediato + uma retentativa em ~400ms para abertura quase instantanea
		// do video mesmo se o primeiro RTCP se perder durante o bind.
		for _, espera := range []time.Duration{0, atrasoRetryPLI} {
			if espera > 0 {
				time.Sleep(espera)
			}
			// Faixa que saiu do ar no meio da espera: nada a pedir.
			s.mu.RLock()
			viva := false
			for _, atual := range s.faixas[sala] {
				if atual == f {
					viva = true
					break
				}
			}
			s.mu.RUnlock()
			if !viva {
				return
			}
			s.pedirChave(sala, f)
		}
	}()
}

func (s *SFU) removerFaixa(sala string, f *faixaEncaminhada) {
	s.mu.Lock()
	restantes := s.faixas[sala][:0]
	for _, atual := range s.faixas[sala] {
		if atual != f {
			restantes = append(restantes, atual)
		}
	}
	s.faixas[sala] = restantes
	destinos := make([]*sessaoSFU, 0)
	for id, sessao := range s.salas[sala] {
		if id != f.dono {
			destinos = append(destinos, sessao)
		}
	}
	s.mu.Unlock()

	f.encerrarAssinantes()

	for _, destino := range destinos {
		destino.mu.Lock()
		assinante := destino.saidas[f.id]
		delete(destino.saidas, f.id)
		fechada := destino.fechada
		var sender *webrtc.RTPSender
		if assinante != nil {
			sender = assinante.sender
		}
		destino.mu.Unlock()

		if assinante != nil {
			assinante.fechar()
		}
		if !fechada && sender != nil {
			_ = destino.conexao.RemoveTrack(sender)
			_ = s.oferecer(destino)
		}
	}
}

// Descricao aplica a resposta que o participante mandou.
func (s *SFU) Descricao(sala, peer, tipo, sdp string) {
	s.mu.RLock()
	sessao := s.salas[sala][peer]
	s.mu.RUnlock()
	if sessao == nil {
		return
	}

	var tipoSDP webrtc.SDPType
	switch tipo {
	case "answer":
		tipoSDP = webrtc.SDPTypeAnswer
	case "offer":
		tipoSDP = webrtc.SDPTypeOffer
	default:
		return
	}

	if err := sessao.conexao.SetRemoteDescription(webrtc.SessionDescription{
		Type: tipoSDP, SDP: sdp,
	}); err != nil {
		erroSFU("descricao de %s recusada: %v", curto(peer), err)
		return
	}
	sessao.mu.Lock()
	candidatos := sessao.candidatosPendentes
	sessao.candidatosPendentes = nil
	sessao.mu.Unlock()
	for _, candidato := range candidatos {
		_ = sessao.conexao.AddICECandidate(candidato)
	}

	if tipoSDP == webrtc.SDPTypeAnswer {
		// Chegou a resposta: se apareceu faixa nova enquanto esperávamos, é
		// agora que ela é anunciada.
		sessao.mu.Lock()
		pendente := sessao.renegociarDepois
		sessao.renegociarDepois = false
		sessao.mu.Unlock()
		if pendente {
			if err := s.oferecer(sessao); err != nil {
				erroSFU("renegociacao adiada com %s falhou: %v", curto(peer), err)
			}
		}
		return
	}

	// Oferta vinda do cliente: responder é obrigação nossa.
	if tipoSDP == webrtc.SDPTypeOffer {
		resposta, err := sessao.conexao.CreateAnswer(nil)
		if err != nil {
			return
		}
		if err := sessao.conexao.SetLocalDescription(resposta); err != nil {
			return
		}
		sessao.enviar(mensagemDeDescricao("answer", sessao.conexao.LocalDescription().SDP))

		// Se alguma faixa nova apareceu enquanto respondíamos, dispara a oferta pendente.
		sessao.mu.Lock()
		pendente := sessao.renegociarDepois
		sessao.renegociarDepois = false
		sessao.mu.Unlock()
		if pendente {
			if err := s.oferecer(sessao); err != nil {
				erroSFU("renegociacao pos-oferta com %s falhou: %v", curto(peer), err)
			}
		}
	}
}

// Candidato acrescenta um candidato ICE que o participante enviou.
func (s *SFU) Candidato(sala, peer, candidato, mid string) {
	s.mu.RLock()
	sessao := s.salas[sala][peer]
	s.mu.RUnlock()
	if sessao == nil || candidato == "" {
		return
	}

	indice := uint16(0)
	init := webrtc.ICECandidateInit{
		Candidate:     candidato,
		SDPMid:        &mid,
		SDPMLineIndex: &indice,
	}
	// Trickle ICE pode chegar antes da resposta SDP. Descartar aqui perde
	// o unico caminho utilizavel de quem esta atras de um roteador.
	sessao.mu.Lock()
	if sessao.fechada {
		sessao.mu.Unlock()
		return
	}
	if sessao.conexao.RemoteDescription() == nil {
		if len(sessao.candidatosPendentes) < 256 {
			sessao.candidatosPendentes = append(sessao.candidatosPendentes, init)
		}
		sessao.mu.Unlock()
		return
	}
	sessao.mu.Unlock()
	if err := sessao.conexao.AddICECandidate(init); err != nil {
		// Candidato inválido acontece o tempo todo; não é motivo para derrubar.
		return
	}
}

// Sair fecha a conexão do participante e tira as faixas dele do ar.
func (s *SFU) Sair(sala, peer string) {
	s.mu.Lock()
	sessao := s.salas[sala][peer]
	if sessao != nil {
		delete(s.salas[sala], peer)
	}
	if len(s.salas[sala]) == 0 {
		delete(s.salas, sala)
		delete(s.faixas, sala)
	}
	s.mu.Unlock()

	if sessao == nil {
		return
	}
	sessao.mu.Lock()
	sessao.fechada = true
	assinantes := make([]*assinanteFaixa, 0, len(sessao.saidas))
	for _, a := range sessao.saidas {
		assinantes = append(assinantes, a)
	}
	sessao.saidas = make(map[string]*assinanteFaixa)
	sessao.mu.Unlock()

	for _, a := range assinantes {
		a.faixa.removerAssinante(a)
		a.fechar()
	}
	_ = sessao.conexao.Close()
}

// ------------------------------------------------------------- auxiliares

func curto(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

func infoSFU(formato string, args ...any) {
	registrarDetalhado("[sfu] "+formato, args...)
}

func erroSFU(formato string, args ...any) {
	registrar("[sfu] ERRO "+formato, args...)
}

// Nem tudo que da errado impede o servidor de funcionar. Buffer menor do que o
// pedido degrada a qualidade em rajada, mas o resto continua de pe - chamar
// isso de ERRO faria quem le o log procurar uma falha que nao existe.
func avisoSFU(formato string, args ...any) {
	registrar("[sfu] aviso: "+formato, args...)
}

// As mensagens saem no mesmo formato que os clientes ja falam. O campo aparece
// tanto como "sdp" quanto como "description" porque o cliente web le um e o de
// Electron le o outro - mandar os dois faz o mesmo pacote servir para ambos.
func mensagemDeDescricao(tipo, sdp string) []byte {
	corpo := map[string]string{"type": tipo, "sdp": sdp}
	msg := map[string]any{
		"type":        tipo,
		"sdp":         corpo,
		"description": corpo,
	}
	bruto, err := json.Marshal(msg)
	if err != nil {
		return nil
	}
	return bruto
}

func mensagemDeCandidato(c webrtc.ICECandidateInit) []byte {
	mid := ""
	if c.SDPMid != nil {
		mid = *c.SDPMid
	}
	indice := uint16(0)
	if c.SDPMLineIndex != nil {
		indice = *c.SDPMLineIndex
	}
	msg := map[string]any{
		"type": "ice",
		"candidate": map[string]any{
			"candidate":     c.Candidate,
			"sdpMid":        mid,
			"sdpMLineIndex": indice,
		},
	}
	bruto, err := json.Marshal(msg)
	if err != nil {
		return nil
	}
	return bruto
}
