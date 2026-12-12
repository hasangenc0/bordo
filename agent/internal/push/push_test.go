package push

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

func testKey(t *testing.T) (string, *ecdsa.PrivateKey) {
	k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	der, _ := x509.MarshalPKCS8PrivateKey(k)
	return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})), k
}

const tok = "aabbccddeeff00112233445566778899aabbccddeeff00112233445566778899"

func TestSendSignsJWTAndDelivers(t *testing.T) {
	pemKey, k := testKey(t)
	var gotAuth, gotTopic, gotPath, gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth, gotTopic, gotPath = r.Header.Get("authorization"), r.Header.Get("apns-topic"), r.URL.Path
		var b [512]byte
		n, _ := r.Body.Read(b[:])
		gotBody = string(b[:n])
	}))
	defer srv.Close()
	n, err := New(Config{Key: pemKey, KeyID: "KID", TeamID: "TEAM", Topic: "io.bordo.ios"}, filepath.Join(t.TempDir(), "d.json"))
	if err != nil {
		t.Fatal(err)
	}
	n.sandbox, n.prod = srv.URL, srv.URL
	if err := n.Register(tok, true, nil); err != nil {
		t.Fatal(err)
	}
	sent, err := n.Send(context.Background(), KindFinished, "Bordo", "Research finished", "chat1")
	if err != nil || sent != 1 {
		t.Fatalf("sent=%d err=%v", sent, err)
	}
	if gotPath != "/3/device/"+tok || gotTopic != "io.bordo.ios" || !strings.Contains(gotBody, "Research finished") {
		t.Fatalf("path=%s topic=%s body=%s", gotPath, gotTopic, gotBody)
	}
	parts := strings.Split(strings.TrimPrefix(gotAuth, "bearer "), ".")
	if len(parts) != 3 {
		t.Fatal("jwt shape", gotAuth)
	}
	sig, _ := base64.RawURLEncoding.DecodeString(parts[2])
	h := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if !ecdsa.Verify(&k.PublicKey, h[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])) {
		t.Fatal("signature does not verify")
	}
	var hdr map[string]string
	b, _ := base64.RawURLEncoding.DecodeString(parts[0])
	_ = json.Unmarshal(b, &hdr)
	if hdr["alg"] != "ES256" || hdr["kid"] != "KID" {
		t.Fatal(hdr)
	}
}

func TestDeadDeviceIsForgotten(t *testing.T) {
	pemKey, _ := testKey(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(410) }))
	defer srv.Close()
	n, _ := New(Config{Key: pemKey, KeyID: "K", TeamID: "T", Topic: "x"}, "")
	n.prod = srv.URL
	_ = n.Register(tok, false, nil)
	if _, err := n.Send(context.Background(), KindFinished, "a", "b", ""); err != nil {
		t.Fatal(err)
	}
	if n.Count() != 0 {
		t.Fatal("device should be removed after 410")
	}
}

func TestRegisterValidatesAndPersists(t *testing.T) {
	p := filepath.Join(t.TempDir(), "d.json")
	n, _ := New(Config{}, p)
	if n.Register("not hex!", false, nil) == nil {
		t.Fatal("bad token accepted")
	}
	_ = n.Register(tok, false, nil)
	n2, _ := New(Config{}, p)
	if n2.Count() != 1 {
		t.Fatal("not persisted")
	}
	if n2.Enabled() {
		t.Fatal("must be disabled without config")
	}
}

func TestMutedKindsAreNotSent(t *testing.T) {
	pemKey, _ := testKey(t)
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits++ }))
	defer srv.Close()
	n, _ := New(Config{Key: pemKey, KeyID: "K", TeamID: "T", Topic: "x"}, "")
	n.prod = srv.URL
	_ = n.Register(tok, false, []string{KindFinished, "bogus"})
	if sent, _ := n.Send(context.Background(), KindFinished, "a", "b", ""); sent != 0 || hits != 0 {
		t.Fatal("a muted kind was sent")
	}
	if sent, _ := n.Send(context.Background(), KindApproval, "a", "b", ""); sent != 1 {
		t.Fatalf("an unmuted kind was not sent: %d", sent)
	}
	if sent, _ := n.Send(context.Background(), KindTest, "a", "b", ""); sent != 1 {
		t.Fatal("test notifications must always go through")
	}
}
