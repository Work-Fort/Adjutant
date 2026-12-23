// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"regexp"
	"strings"

	"github.com/Work-Fort/Adjutant/acp/internal/acpclient"
	"github.com/Work-Fort/Adjutant/acp/internal/login"
)

// modelsAgyKind is the kind of the Antigravity accounts. Their models are
// those that `agy models` lists for the signed-in account: the list depends
// on the account's plan.
const modelsAgyKind = string(login.KindAntigravity)

// errAgyModelsUnreadable: the output of `agy models` has a line that is not
// understood. Nothing is sent then: a list missing a model would retire it.
var errAgyModelsUnreadable = errors.New("the output of agy models cannot be read")

// agyModelID is a model ID as agy names them (gemini-4-neon-low,
// claude-opus-5-5, claude-sonnet-4@20250514).
var agyModelID = regexp.MustCompile(`^[a-z0-9][a-z0-9._@:/-]*$`)

// agyMarkers are notes after a model that are not part of its name.
var agyMarkers = []string{"(current)", "(default)", "(selected)", "(active)"}

// parseAgyModels reads the output of `agy models`. The format with a
// sign-in is not documented, so the reading is strict: one model per line,
// its ID first, optionally followed by its display name; a progress line
// ("Fetching available models...") and a heading ("Available models:") are
// skipped. JSON (an array, or an object with "models") is read too. Any other
// line makes the whole output unreadable.
func parseAgyModels(out []byte) ([]acpclient.KnownModel, error) {
	text := bytes.TrimSpace(out)
	if len(text) > 0 && (text[0] == '[' || text[0] == '{') {
		return parseAgyModelsJSON(text)
	}
	var models []acpclient.KnownModel
	for _, line := range strings.Split(string(text), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || agyNoise(line) {
			continue
		}
		line = trimBullet(line)
		id, rest := line, ""
		if i := strings.IndexAny(line, " \t"); i >= 0 {
			id, rest = line[:i], line[i+1:]
		}
		if !agyModelID.MatchString(id) || !strings.ContainsAny(id, "abcdefghijklmnopqrstuvwxyz") {
			return nil, errAgyModelsUnreadable
		}
		models = append(models, acpclient.KnownModel{ID: id, Name: agyDisplayName(rest)})
	}
	if len(models) == 0 {
		return nil, errors.New("agy models listed no model")
	}
	return models, nil
}

// agyNoise is a line around the list that is not a model.
func agyNoise(line string) bool {
	l := strings.ToLower(line)
	if strings.HasPrefix(l, "fetching ") && strings.HasSuffix(l, "...") {
		return true
	}
	return strings.HasSuffix(l, "models:") && !strings.Contains(strings.TrimSuffix(l, "models:"), ":")
}

func trimBullet(line string) string {
	for _, b := range []string{"- ", "* ", "• ", "> ", "› "} {
		if rest, ok := strings.CutPrefix(line, b); ok {
			return strings.TrimSpace(rest)
		}
	}
	return line
}

// agyDisplayName is what follows the ID, without separators and markers.
func agyDisplayName(rest string) string {
	name := strings.TrimSpace(rest)
	for changed := true; changed; {
		changed = false
		for _, m := range agyMarkers {
			if strings.HasSuffix(strings.ToLower(name), m) {
				name, changed = strings.TrimSpace(name[:len(name)-len(m)]), true
			}
			if strings.HasPrefix(strings.ToLower(name), m) {
				name, changed = strings.TrimSpace(name[len(m):]), true
			}
		}
		for _, sep := range []string{"-", "–", "—", ":", "|"} {
			if r, ok := strings.CutPrefix(name, sep); ok {
				name, changed = strings.TrimSpace(r), true
			}
		}
	}
	if strings.HasPrefix(name, "(") && strings.HasSuffix(name, ")") && strings.Count(name, "(") == 1 {
		name = strings.TrimSpace(name[1 : len(name)-1])
	}
	return name
}

// parseAgyModelsJSON reads a JSON list of models: strings, or objects with
// an ID (id, model, modelId) and an optional name (displayName, name).
func parseAgyModelsJSON(text []byte) ([]acpclient.KnownModel, error) {
	var items []json.RawMessage
	if text[0] == '{' {
		var root map[string]json.RawMessage
		if json.Unmarshal(text, &root) != nil || root["models"] == nil {
			return nil, errAgyModelsUnreadable
		}
		text = root["models"]
	}
	if json.Unmarshal(text, &items) != nil {
		return nil, errAgyModelsUnreadable
	}
	var models []acpclient.KnownModel
	for _, raw := range items {
		var m acpclient.KnownModel
		var s string
		if json.Unmarshal(raw, &s) == nil {
			m.ID = s
		} else {
			var o map[string]any
			if json.Unmarshal(raw, &o) != nil {
				return nil, errAgyModelsUnreadable
			}
			str := func(keys ...string) string {
				for _, k := range keys {
					if v, ok := o[k].(string); ok && strings.TrimSpace(v) != "" {
						return strings.TrimSpace(v)
					}
				}
				return ""
			}
			m.ID = str("id", "model", "modelId", "model_id")
			m.Name = str("displayName", "display_name", "label")
			if m.ID == "" {
				m.ID = str("name")
			} else if m.Name == "" {
				m.Name = str("name")
			}
		}
		if !agyModelID.MatchString(m.ID) {
			return nil, errAgyModelsUnreadable
		}
		models = append(models, m)
	}
	if len(models) == 0 {
		return nil, errors.New("agy models listed no model")
	}
	return models, nil
}
