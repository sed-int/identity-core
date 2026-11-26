package token

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"path/filepath"
	"testing"
)

func TestInjectedSigningKeySurvivesTaskReplacement(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	secret := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	first, err := LoadSigningKey("/missing/task-one/key.pem", secret, false)
	if err != nil {
		t.Fatal(err)
	}
	second, err := LoadSigningKey("/missing/task-two/key.pem", secret, false)
	if err != nil {
		t.Fatal(err)
	}
	if KeyID(first) != KeyID(second) || KeyID(first) != KeyID(key) {
		t.Fatal("replacement changed signing identity")
	}
}

func TestDeploymentSigningKeyFailsClosed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing.pem")
	if _, err := LoadSigningKey(path, "", false); err == nil {
		t.Fatal("production generated an unpersisted key")
	}
	if _, err := LoadSigningKey(path, "invalid secret", true); err == nil {
		t.Fatal("invalid injected key fell back to generation")
	}
	if _, err := LoadSigningKey(path, "", true); err != nil {
		t.Fatal(err)
	}
}
