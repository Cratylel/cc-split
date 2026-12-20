package main

import (
	"encoding/json"
	"maps"
	"slices"
	"testing"
)

var aliases = map[string]string{"deepseek": "Tesseract/DeepSeek", "opus": "claude-opus-5-5", "claude-ds": "Tesseract/DeepSeek"}

func TestAliasRewritesModel(t *testing.T) {
	cases := []struct{ mode, path, alias, route string }{
		{"basic", "/v1/messages", "deepseek", "alt"},
		{"split", "/v1/messages", "deepseek", "alt"},
		{"split", "/v1/messages/count_tokens", "deepseek", "alt"},
		// An alias stays on alt, whatever it or its target is called.
		{"split", "/v1/messages", "claude-ds", "alt"},
		{"split", "/v1/messages/count_tokens", "claude-ds", "alt"},
		{"split", "/v1/messages", "opus", "alt"},
	}
	for _, c := range cases {
		base, got := setup(t, Config{Mode: c.mode, Aliases: aliases})
		post(t, base+c.path, `{"model":"`+c.alias+`","max_tokens":12345678901234567,"system":"<a&b>"}`, nil)
		var sent map[string]any
		var raw map[string]json.RawMessage
		if json.Unmarshal([]byte(got.body), &sent) != nil || json.Unmarshal([]byte(got.body), &raw) != nil {
			t.Fatalf("bad body %q", got.body)
		}
		if got.name != c.route || sent["model"] != aliases[c.alias] || sent["system"] != "<a&b>" || string(raw["max_tokens"]) != "12345678901234567" {
			t.Errorf("%s %s %s: %s got %s", c.mode, c.path, c.alias, got.name, got.body)
		}
	}
}

func TestAliasesListedInModels(t *testing.T) {
	_, data := models(t, Config{Mode: "split", Aliases: aliases}, reply(200, anthropicList), reply(200, `{"data":[{"id":"deepseek"}]}`))
	if want := []string{"claude-a", "deepseek", "claude-ds", "opus"}; !slices.Equal(ids(data), want) {
		t.Fatalf("ids %v", ids(data))
	}
	if data[2]["type"] != "model" || data[2]["display_name"] != "claude-ds" {
		t.Errorf("entry %v", data[2])
	}
}

func TestParseAliases(t *testing.T) {
	got, err := parseAliases(" deepseek=Tesseract/DeepSeek , k=a/b,")
	if err != nil || !maps.Equal(got, map[string]string{"deepseek": "Tesseract/DeepSeek", "k": "a/b"}) {
		t.Fatalf("%v %v", got, err)
	}
	for _, bad := range []string{"deepseek", "=x", "x="} {
		if _, err := parseAliases(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}
