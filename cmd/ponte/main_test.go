package main

import (
	"net/http/httptest"
	"testing"
)

func TestValidarRecusaEnderecosInternosEDevolveIP(t *testing.T) {
	p := &ponte{portaMinima: 1024, portaMaxima: 65535}

	for _, alvo := range []string{
		"127.0.0.1:25640",
		"10.0.0.1:25640",
		"192.168.1.10:25640",
		"169.254.169.254:25640",
		"100.64.0.1:25640",
		"8.8.8.8:80", // porta fora da faixa
	} {
		if _, _, err := p.validar(alvo); err == nil {
			t.Errorf("esperava recusa para %q", alvo)
		}
	}

	hostPorta, ipPorta, err := p.validar("8.8.8.8:25640")
	if err != nil {
		t.Fatalf("esperava sucesso para IP publico: %v", err)
	}
	if hostPorta != "8.8.8.8:25640" || ipPorta != "8.8.8.8:25640" {
		t.Fatalf("resultado inesperado: host=%q ip=%q", hostPorta, ipPorta)
	}
}

func TestIPOrigemProxyTrust(t *testing.T) {
	r := httptest.NewRequest("GET", "/ws", nil)
	r.RemoteAddr = "198.51.100.10:54321"
	r.Header.Set("X-Real-IP", "203.0.113.5")
	r.Header.Set("X-Forwarded-For", "203.0.113.9, 198.51.100.10")

	t.Setenv("PONTE_TRUST_PROXY", "")
	if got := ipOrigem(r); got != "198.51.100.10" {
		t.Fatalf("sem PONTE_TRUST_PROXY nao deve confiar em cabecalhos: got %q", got)
	}

	t.Setenv("PONTE_TRUST_PROXY", "1")
	if got := ipOrigem(r); got != "203.0.113.5" {
		t.Fatalf("com PONTE_TRUST_PROXY=1 deve usar X-Real-IP: got %q", got)
	}

	r.Header.Del("X-Real-IP")
	if got := ipOrigem(r); got != "203.0.113.9" {
		t.Fatalf("com PONTE_TRUST_PROXY=1 sem X-Real-IP deve usar X-Forwarded-For: got %q", got)
	}
}
