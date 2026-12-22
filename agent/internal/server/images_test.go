package server

import (
	"bytes"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/hasangenc0/bordo/agent/internal/chatstore"
)

var (
	pngBytes  = append([]byte("\x89PNG\r\n\x1a\n"), bytes.Repeat([]byte{7}, 64)...)
	jpegBytes = append([]byte{0xFF, 0xD8, 0xFF, 0xE0}, bytes.Repeat([]byte{9}, 64)...)
)

func b64(b []byte) string { return base64.StdEncoding.EncodeToString(b) }

func TestDecodeImagesAcceptsTheAllowedTypes(t *testing.T) {
	webp := append([]byte("RIFF\x10\x00\x00\x00WEBP"), 1, 2, 3)
	gif := append([]byte("GIF89a"), 1, 2, 3)
	imgs, err := decodeImages([]ChatImage{
		{MediaType: "image/png", Data: b64(pngBytes)}, {MediaType: "IMAGE/JPEG", Data: b64(jpegBytes)},
		{MediaType: "image/webp", Data: b64(webp)}, {MediaType: "image/gif", Data: b64(gif)},
	})
	if err != nil || len(imgs) != 4 || imgs[1].MediaType != "image/jpeg" || !bytes.Equal(imgs[0].Data, pngBytes) {
		t.Fatalf("%v %+v", err, imgs)
	}
	if imgs, err := decodeImages(nil); imgs != nil || err != nil {
		t.Fatal("no pictures is fine")
	}
}

func TestDecodeImagesRefusesWhatItShould(t *testing.T) {
	five := make([]ChatImage, 5)
	for i := range five {
		five[i] = ChatImage{MediaType: "image/png", Data: b64(pngBytes)}
	}
	big := append([]byte("\x89PNG\r\n\x1a\n"), make([]byte, maxImageBytes)...)
	secret := "SECRETSECRETSECRETSECRET"
	cases := map[string][]ChatImage{
		"up to 4":         five,
		"too large":       {{MediaType: "image/png", Data: b64(big)}},
		"together":        {{MediaType: "image/png", Data: b64(append(pngBytes, make([]byte, 4<<20)...))}, {MediaType: "image/png", Data: b64(append(pngBytes, make([]byte, 4<<20)...))}, {MediaType: "image/png", Data: b64(append(pngBytes, make([]byte, 4<<20)...))}, {MediaType: "image/png", Data: b64(append(pngBytes, make([]byte, 1<<20)...))}},
		"could not":       {{MediaType: "image/png", Data: "!!!not base64!!!" + secret}},
		"is not a PNG":    {{MediaType: "image/png", Data: b64([]byte("<svg onload=alert(1)>" + secret))}},
		"type it says":    {{MediaType: "image/png", Data: b64(jpegBytes)}},
		"is not the type": {{MediaType: "text/html", Data: b64(pngBytes)}},
	}
	for want, in := range cases {
		_, err := decodeImages(in)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: got %v", want, err)
			continue
		}
		if strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), "base64") {
			t.Errorf("the error must not echo the picture: %v", err)
		}
	}
	if _, err := decodeImages([]ChatImage{{MediaType: "image/png", Data: ""}}); err == nil {
		t.Error("an empty picture must be refused")
	}
}

// The default test model is an OpenAI-compatible one, which cannot see pictures: the message is
// refused with a plain explanation, nothing is stored, and a resend without the picture works.
func TestPicturesAreRefusedPlainlyWhenTheModelCannotSeeThem(t *testing.T) {
	h := newCompactHarness(t)
	c := h.dial()
	send(t, c, map[string]any{"type": "message", "content": "what is this?", "client_id": "m1",
		"images": []map[string]string{{"media_type": "image/png", "data": b64(pngBytes)}}})
	fs := frames(t, c, "error")
	if !hasFrame(fs, "error", "can't look at pictures") || !hasFrame(fs, "error", "ANTHROPIC_API_KEY") {
		t.Fatalf("no plain refusal: %v", fs)
	}
	if n := len(h.messages()); n != 0 {
		t.Fatalf("a refused message must not be stored, got %d", n)
	}
	send(t, c, map[string]any{"type": "message", "content": "what is this?", "client_id": "m1"})
	frames(t, c, "done") // same client id: it was never accepted, so it runs now
}

func TestBadPicturesAreRefusedBeforeTheMessageIsAccepted(t *testing.T) {
	h := newCompactHarness(t)
	c := h.dial()
	send(t, c, map[string]any{"type": "message", "content": "hi", "client_id": "m1",
		"images": []map[string]string{{"media_type": "image/png", "data": b64([]byte("not an image at all"))}}})
	if fs := frames(t, c, "error"); !hasFrame(fs, "error", "not a PNG") {
		t.Fatalf("%v", fs)
	}
	if len(h.messages()) != 0 {
		t.Fatal("nothing should be stored")
	}
}

// With a model that can see, the picture reaches the API as an image block ahead of the text, is
// stored on disk (not in the message row), is served back to the app, and survives a reload.
func TestPictureReachesTheModelIsStoredAndServed(t *testing.T) {
	var mu sync.Mutex
	var bodies []string
	anth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(b))
		mu.Unlock()
		_, _ = w.Write([]byte(`{"content":[{"type":"text","text":"a red button"}],"stop_reason":"end_turn","usage":{"input_tokens":5,"output_tokens":3}}`))
	}))
	t.Cleanup(anth.Close)
	t.Setenv("ANTHROPIC_API_KEY", "k")
	t.Setenv("BORDO_ANTHROPIC_URL", anth.URL)

	h := newCompactHarness(t)
	c := h.dial()
	send(t, c, map[string]any{"type": "message", "content": "explain the image", "client_id": "m1",
		"images": []map[string]string{{"media_type": "image/png", "data": b64(pngBytes)}}})
	fs := frames(t, c, "done")
	if !hasFrame(fs, "message", "a red button") {
		t.Fatalf("%v", fs)
	}
	mu.Lock()
	body := bodies[len(bodies)-1]
	mu.Unlock()
	img := strings.Index(body, `"type":"image"`)
	txt := strings.Index(body, "explain the image")
	if img < 0 || txt < 0 || img > txt || !strings.Contains(body, `"media_type":"image/png"`) || !strings.Contains(body, b64(pngBytes)) {
		t.Fatalf("the model request lacks the image block before the text:\n%s", body)
	}

	msgs := h.messages()
	if len(msgs) != 2 || len(msgs[0].Images) != 1 || msgs[0].Images[0].MediaType != "image/png" {
		t.Fatalf("stored messages: %+v", msgs)
	}

	// The app fetches the picture with the chat's token-gated route.
	r := chi.NewRouter()
	r.Get("/chats/{id}/images/{name}", (&Server{chats: h.chats}).handleChatImage)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest("GET", "/chats/chat1/images/"+msgs[0].Images[0].Name, nil))
	if rec.Code != 200 || rec.Header().Get("Content-Type") != "image/png" || !bytes.Equal(rec.Body.Bytes(), pngBytes) {
		t.Fatalf("serve: %d %s", rec.Code, rec.Header())
	}
	for _, bad := range []string{"../chats.db", "..%2f..%2fx.png", "0000000000000000.png", "zzzz.png"} {
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest("GET", "/chats/chat1/images/"+bad, nil))
		if rec.Code != 404 {
			t.Errorf("%q: %d", bad, rec.Code)
		}
	}

	// A follow-up still shows the model the earlier picture (only the two most recent are kept).
	send(t, c, map[string]any{"type": "message", "content": "and now?"})
	frames(t, c, "done")
	mu.Lock()
	body = bodies[len(bodies)-1]
	mu.Unlock()
	if !strings.Contains(body, b64(pngBytes)) {
		t.Error("the recent picture should still be in the replayed history")
	}
}

func TestOlderPicturesAreReplacedByANoteInHistory(t *testing.T) {
	h := newCompactHarness(t)
	// Three picture-bearing messages: only the last keepImagesInHistory keep their pixels.
	var ims [3]string
	for i := range ims {
		data := append([]byte("\x89PNG\r\n\x1a\n"), byte(i+1), byte(i+1), byte(i+1))
		ref, err := h.chats.SaveImage("chat1", "image/png", data)
		if err != nil {
			t.Fatal(err)
		}
		ims[i] = ref.Name
		if err := h.chats.AppendMessageImages(t.Context(), "chat1", "user", "look", []chatstore.ImageRef{ref}); err != nil {
			t.Fatal(err)
		}
		_ = h.chats.AppendTurn(t.Context(), "chat1", "seen", "")
	}
	s := &Server{chats: h.chats, sessions: NewSessionStore()}
	hist := s.history(t.Context(), "chat1", s.sessions.Create("x"), "next", nil)
	var withPixels, withNote int
	for _, m := range hist {
		if len(m.Images) > 0 {
			withPixels++
		}
		if strings.Contains(m.Text, "no longer shown") {
			withNote++
		}
	}
	if withPixels != keepImagesInHistory || withNote != 3-keepImagesInHistory {
		t.Fatalf("pixels %d note %d in %+v", withPixels, withNote, hist)
	}
}
