package harness

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestOpenAIVisionByModelName(t *testing.T) {
	if !(&OpenAI{Model: "deepseek-flash"}).Vision() || !(&OpenAI{Model: "DeepSeek-V4.1-Flash"}).Vision() {
		t.Fatal("flash models read images")
	}
	if (&OpenAI{Model: "deepseek-reasoner"}).Vision() {
		t.Fatal("other models are assumed text-only")
	}
	off, on := false, true
	if (&OpenAI{Model: "deepseek-flash", VisionOn: &off}).Vision() || !(&OpenAI{Model: "x", VisionOn: &on}).Vision() {
		t.Fatal("the override wins")
	}
}

func TestToOAISendsPicturesAsDataURLParts(t *testing.T) {
	msgs := []Message{{Role: "user", Text: "what is this?", Images: []Image{{MediaType: "image/png", Data: []byte("abc")}}}, {Role: "user", Text: "plain"}}
	raw, err := json.Marshal(toOAI("sys", msgs))
	if err != nil {
		t.Fatal(err)
	}
	s := string(raw)
	for _, want := range []string{`"type":"image_url"`, `data:image/png;base64,YWJj`, `"type":"text","text":"what is this?"`, `"content":"plain"`, `"content":"sys"`} {
		if !strings.Contains(s, want) {
			t.Fatalf("missing %s in %s", want, s)
		}
	}
}
