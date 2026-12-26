package toolwrap

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode"
)

// checkHookInput refuses input that a hook and the tool could read
// differently: hooks match keys exactly, encoding/json folds case and keeps
// the last one. params is the tool's declared properties.
func checkHookInput(input string, params map[string]any) error {
	if !json.Valid([]byte(input)) {
		return nil // the tool rejects it itself
	}
	dec := json.NewDecoder(strings.NewReader(input))
	dec.UseNumber() // a huge number must not abort the walk
	return checkHookValue(dec, params)
}

// checkHookValue consumes one value. props is nil where nothing is declared.
func checkHookValue(dec *json.Decoder, props map[string]any) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	return checkHookRest(dec, tok, props)
}

func checkHookRest(dec *json.Decoder, tok json.Token, props map[string]any) error {
	switch tok {
	case json.Delim('{'):
		seen := map[string]string{}
		for dec.More() {
			keyTok, err := dec.Token()
			if err != nil {
				return err
			}
			key, _ := keyTok.(string)
			folded := foldKey(key)
			if prev, ok := seen[folded]; ok {
				return fmt.Errorf("duplicate key: %s and %s name the same field", quoteKey(prev), quoteKey(key))
			}
			seen[folded] = key
			if _, exact := props[key]; !exact {
				for name := range props {
					if strings.EqualFold(name, key) {
						return fmt.Errorf("key %s must be spelled %s", quoteKey(key), quoteKey(name))
					}
				}
			}
			valueTok, err := dec.Token()
			if err != nil {
				return err
			}
			schema, _ := props[key].(map[string]any)
			if err := checkHookRest(dec, valueTok, childProps(schema, valueTok)); err != nil {
				return err
			}
		}
	case json.Delim('['):
		// props here are the element's.
		for dec.More() {
			if err := checkHookValue(dec, props); err != nil {
				return err
			}
		}
	default:
		return nil
	}
	_, err := dec.Token() // closing delimiter
	return err
}

// childProps returns the declared properties of an object value, or of the
// elements of an array value.
func childProps(schema map[string]any, tok json.Token) map[string]any {
	if tok == json.Delim('[') {
		schema, _ = schema["items"].(map[string]any)
	}
	props, _ := schema["properties"].(map[string]any)
	return props
}

// foldKey maps keys equal under strings.EqualFold to one string.
func foldKey(key string) string {
	return strings.Map(func(r rune) rune {
		least := r
		for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
			least = min(least, f)
		}
		return least
	}, key)
}

func quoteKey(key string) string {
	return fmt.Sprintf("%q", truncateForLog(key, 64))
}
