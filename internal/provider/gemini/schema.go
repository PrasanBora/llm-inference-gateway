package gemini

import (
	"encoding/json"
	"sort"
	"strings"

	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
)

// Schema-dialect down-conversion (06 §5.2a).
//
// The canonical tool `parameters` field is JSON Schema, which is the de facto
// neutral ground (05 §5.3) — but this provider accepts only an OpenAPI-flavored
// SUBSET of it and rejects the rest outright. So "tools: supported" is not the
// whole truth: the declared capability is only honest if the adapter either
// down-converts a caller's schema or refuses it clearly.
//
// The split below is the design decision. Two kinds of unsupported keyword exist
// and they must be treated differently:
//
//   - COSMETIC keywords carry no constraint the model needs ($schema, title,
//     examples). Dropping them changes nothing about what the model may return,
//     so they are dropped silently.
//   - STRUCTURAL keywords change what the schema means ($ref, allOf, oneOf,
//     patternProperties). Dropping one of those would send the provider a schema
//     that validates strictly MORE than the caller asked for, and the caller
//     would get data that does not match the contract they wrote — the silent
//     degradation 06 §3.5 forbids. Those are rejected with invalid_request
//     naming the keyword.
//
// The asymmetry is the point: silence is only acceptable where it cannot change
// an answer.

// supportedKeywords is the accepted subset. Anything outside it is either
// dropped (cosmetic) or refused (structural).
var supportedKeywords = map[string]bool{
	"type":             true,
	"format":           true,
	"description":      true,
	"nullable":         true,
	"enum":             true,
	"properties":       true,
	"required":         true,
	"items":            true,
	"minItems":         true,
	"maxItems":         true,
	"minimum":          true,
	"maximum":          true,
	"anyOf":            true,
	"propertyOrdering": true,
}

// structuralKeywords are the unsupported keywords whose removal would change the
// schema's meaning.
var structuralKeywords = map[string]bool{
	"$ref":                 true,
	"$defs":                true,
	"definitions":          true,
	"allOf":                true,
	"oneOf":                true,
	"not":                  true,
	"patternProperties":    true,
	"if":                   true,
	"then":                 true,
	"else":                 true,
	"const":                true,
	"additionalProperties": true,
	"dependentSchemas":     true,
}

// SanitizeSchema down-converts a JSON Schema to this provider's accepted dialect.
//
// `where` names the schema in any error, so a caller with several tools learns
// which one to fix rather than that "a schema" was rejected.
func SanitizeSchema(raw json.RawMessage, where string) (json.RawMessage, error) {
	var decoded any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return nil, canonical.Wrap(canonical.CodeInvalidRequest, err,
			"%s has a schema that is not valid JSON", where)
	}

	cleaned, err := sanitizeSchemaNode(decoded, where)
	if err != nil {
		return nil, err
	}

	out, err := json.Marshal(cleaned)
	if err != nil {
		return nil, canonical.Wrap(canonical.CodeInternal, err,
			"%s could not be re-encoded after down-conversion", where)
	}
	return out, nil
}

// sanitizeSchemaNode down-converts one schema object.
//
// The recursion has to distinguish three kinds of value, because a blind walk
// would treat a PROPERTY NAME as a keyword and delete it — turning
// {"properties":{"location":{...}}} into {"properties":{}} and silently removing
// every field of the caller's schema.
func sanitizeSchemaNode(node any, where string) (any, error) {
	schema, ok := node.(map[string]any)
	if !ok {
		// A non-object where a schema was expected: pass it through and let the
		// provider reject it. Guessing at a repair would be worse than a clear
		// upstream error.
		return node, nil
	}

	out := make(map[string]any, len(schema))

	// Iterate in sorted order so a schema using several structural keywords
	// always reports the same one. A rejection message that varies between runs
	// is a rejection message nobody trusts.
	keys := make([]string, 0, len(schema))
	for k := range schema {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	for _, k := range keys {
		if structuralKeywords[k] {
			return nil, canonical.Newf(canonical.CodeInvalidRequest,
				"%s uses JSON Schema keyword %q, which provider %q does not support; "+
					"the schema must be rewritten without it because dropping it would "+
					"change what the model is allowed to return",
				where, k, ProviderName)
		}
		if !supportedKeywords[k] {
			// Cosmetic: dropped without comment because it constrains nothing.
			continue
		}

		switch k {
		case "properties":
			// A map of PROPERTY NAME to schema. Names are caller data and must
			// survive untouched; only the values are schemas.
			props, ok := schema[k].(map[string]any)
			if !ok {
				out[k] = schema[k]
				continue
			}
			cleaned := make(map[string]any, len(props))
			for name, sub := range props {
				child, err := sanitizeSchemaNode(sub, where)
				if err != nil {
					return nil, err
				}
				cleaned[name] = child
			}
			out[k] = cleaned

		case "items":
			child, err := sanitizeSchemaNode(schema[k], where)
			if err != nil {
				return nil, err
			}
			out[k] = child

		case "anyOf":
			list, ok := schema[k].([]any)
			if !ok {
				out[k] = schema[k]
				continue
			}
			cleaned := make([]any, 0, len(list))
			for _, sub := range list {
				child, err := sanitizeSchemaNode(sub, where)
				if err != nil {
					return nil, err
				}
				cleaned = append(cleaned, child)
			}
			out[k] = cleaned

		case "type":
			// Type names are lower case in JSON Schema and upper case in this
			// dialect.
			if s, ok := schema[k].(string); ok {
				out[k] = strings.ToUpper(s)
				continue
			}
			out[k] = schema[k]

		default:
			// A leaf constraint — enum values, required names, descriptions,
			// numeric bounds. These are data, not nested schemas, and recursing
			// into them is what would eat property names.
			out[k] = schema[k]
		}
	}
	return out, nil
}
