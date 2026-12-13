package server

import (
	"encoding/json"
	"strings"
	"testing"
)

func spec(t *testing.T, js string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(js), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestBuildUIRoundTrips(t *testing.T) {
	out, err := buildUI(spec(t, `{"title":"Regions","components":[
		{"type":"status","label":"eu-central","state":"ok","detail":"2 pods"},
		{"type":"table","columns":["Region","Pods"],"rows":[["eu",2],["us",1.5]]},
		{"type":"chart","kind":"bar","labels":["a","b"],"values":[1,2],"unit":"ms"},
		{"type":"key_value","items":[{"label":"Image","value":"x:1"}]},
		{"type":"progress","value":0.5,"label":"Rollout"},
		{"type":"list","items":[{"title":"shop-api","subtitle":"go-http","state":"ok"}]},
		{"type":"buttons","buttons":[{"label":"Roll back","send":"Roll back shop-api in eu-central"}]},
		{"type":"link","label":"Docs","url":"https://example.com/x"},
		{"type":"text","text":"Note","style":"caption"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(out, "```bordo-ui\n") || !strings.HasSuffix(out, "\n```") {
		t.Fatalf("not a fenced block: %q", out)
	}
	body := strings.TrimSuffix(strings.TrimPrefix(out, "```bordo-ui\n"), "\n```")
	var back map[string]any
	if err := json.Unmarshal([]byte(body), &back); err != nil {
		t.Fatalf("block is not JSON: %v", err)
	}
	if back["v"].(float64) != 1 || len(back["components"].([]any)) != 9 {
		t.Fatalf("unexpected spec: %v", back)
	}
	// The number cell was turned into text.
	if !strings.Contains(body, `["us","1.5"]`) {
		t.Fatalf("cells should be text: %s", body)
	}
}

func TestBuildUIRejectsBadInput(t *testing.T) {
	cases := map[string]string{
		"no components":    `{"components":[]}`,
		"unknown type":     `{"components":[{"type":"iframe","src":"x"}]}`,
		"no type":          `{"components":[{"text":"hi"}]}`,
		"bad state":        `{"components":[{"type":"status","label":"x","state":"great"}]}`,
		"ragged row":       `{"components":[{"type":"table","columns":["a","b"],"rows":[["1"]]}]}`,
		"cell is object":   `{"components":[{"type":"table","columns":["a"],"rows":[[{"x":1}]]}]}`,
		"chart mismatch":   `{"components":[{"type":"chart","kind":"bar","labels":["a"],"values":[1,2]}]}`,
		"chart bad kind":   `{"components":[{"type":"chart","kind":"pie","labels":["a"],"values":[1]}]}`,
		"progress range":   `{"components":[{"type":"progress","value":1.5}]}`,
		"http link":        `{"components":[{"type":"link","label":"x","url":"http://example.com"}]}`,
		"javascript link":  `{"components":[{"type":"link","label":"x","url":"javascript:alert(1)"}]}`,
		"button no send":   `{"components":[{"type":"buttons","buttons":[{"label":"Go"}]}]}`,
		"too many buttons": `{"components":[{"type":"buttons","buttons":[{"label":"1","send":"a"},{"label":"2","send":"a"},{"label":"3","send":"a"},{"label":"4","send":"a"},{"label":"5","send":"a"},{"label":"6","send":"a"},{"label":"7","send":"a"}]}]}`,
		"empty text":       `{"components":[{"type":"text","text":"  "}]}`,
	}
	for name, js := range cases {
		if _, err := buildUI(spec(t, js)); err == nil {
			t.Errorf("%s: should be rejected", name)
		}
	}
	rows := strings.Repeat(`["x"],`, maxUIRows+1)
	if _, err := buildUI(spec(t, `{"components":[{"type":"table","columns":["a"],"rows":[`+strings.TrimSuffix(rows, ",")+`]}]}`)); err == nil {
		t.Error("too many rows should be rejected")
	}
}

func TestBuildUIKeepsErrorsActionable(t *testing.T) {
	_, err := buildUI(spec(t, `{"components":[{"type":"table","columns":["a","b"],"rows":[["1"]]},{"type":"carousel"}]}`))
	if err == nil || !strings.Contains(err.Error(), "rows[0]") || !strings.Contains(err.Error(), "carousel") {
		t.Fatalf("the error should name every problem so the model can fix it in one go, got %v", err)
	}
}

func TestButtonAndTextAreClipped(t *testing.T) {
	long := strings.Repeat("é", 900)
	out, err := buildUI(spec(t, `{"components":[{"type":"buttons","buttons":[{"label":"Go","send":"`+long+`"}]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, strings.Repeat("é", 600)) {
		t.Fatal("a long button message must be clipped")
	}
}
