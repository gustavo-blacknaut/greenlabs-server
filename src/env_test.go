package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCarregarEnvWindows(t *testing.T) {
	const chave = "GREENLABS_TEST_BOM"
	if _, existe := os.LookupEnv(chave); existe {
		t.Skip("variavel ja definida")
	}
	t.Cleanup(func() { os.Unsetenv(chave) })
	t.Setenv("PORT", "1234")
	arquivo := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(arquivo, []byte("\uFEFF"+chave+"='ok'\r\nPORT=9999\r\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if !CarregarEnv(arquivo) || os.Getenv(chave) != "ok" || os.Getenv("PORT") != "1234" {
		t.Fatal("falha ao ler BOM ou preservar ambiente")
	}
	if err := os.WriteFile(arquivo, []byte(strings.Repeat("x", 70000)), 0600); err != nil {
		t.Fatal(err)
	}
	if CarregarEnv(arquivo) {
		t.Fatal("erro de leitura ignorado")
	}
}
