package main

import (
	"encoding/json"
	"fmt"
	"strings"
)

// parseAliases reads "name=model,name2=model2".
func parseAliases(s string) (map[string]string, error) {
	aliases := map[string]string{}
	for _, pair := range strings.Split(s, ",") {
		if pair = strings.TrimSpace(pair); pair == "" {
			continue
		}
		name, model, ok := strings.Cut(pair, "=")
		name, model = strings.TrimSpace(name), strings.TrimSpace(model)
		if !ok || name == "" || model == "" {
			return nil, fmt.Errorf("alias %q is not name=model", pair)
		}
		aliases[name] = model
	}
	return aliases, nil
}

// resolveModel returns the model a request body asks for. If that is an alias,
// the returned body names the real model instead and aliased is true.
func resolveModel(body []byte, aliases map[string]string) (model string, out []byte, aliased bool) {
	var fields map[string]json.RawMessage
	if json.Unmarshal(body, &fields) != nil || json.Unmarshal(fields["model"], &model) != nil {
		return "", body, false
	}
	target, ok := aliases[model]
	if !ok {
		return model, body, false
	}
	fields["model"], _ = json.Marshal(target)
	rewritten, err := json.Marshal(fields)
	if err != nil {
		return model, body, false
	}
	return target, rewritten, true
}
