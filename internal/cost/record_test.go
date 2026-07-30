package cost

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/PrasanBora/llm-inference-gateway/internal/auth"
)

// contentWords are field-name fragments that would indicate conversation
// content had entered the metering record.
var contentWords = []string{
	"prompt", "completion", "message", "content", "text", "body",
	"embedding", "delta", "choice", "argument", "response", "payload",
}

// TestRecordCarriesNoPromptContent is the structural enforcement of 15 §11 and
// 14 §7: a metering record is attribution metadata, never conversation content.
//
// It is a type-level check rather than a value-level one on purpose. Asserting
// that one constructed record happens to hold no prompt text proves nothing about
// the next field somebody adds; asserting that the *type* cannot express content
// holds for every record forever. The rule enforced is that a Record is a flat
// tree of scalars — no slices, maps, pointers, or interfaces, through which
// arbitrary content could arrive, and no canonical type, all of which carry it.
//
// The same walk incidentally forbids float fields, which is the other invariant
// worth having mechanically checked: money must never be a float (see money.go).
func TestRecordCarriesNoPromptContent(t *testing.T) {
	walk(t, reflect.TypeOf(Record{}), "Record")
}

func walk(t *testing.T, typ reflect.Type, path string) {
	t.Helper()

	if typ == reflect.TypeOf(time.Time{}) {
		return
	}
	if pkg := typ.PkgPath(); strings.Contains(pkg, "internal/canonical") {
		t.Errorf("%s is %s: canonical types carry prompt and completion content "+
			"and must never appear on a metering record (15 §11)", path, typ)
		return
	}

	switch typ.Kind() {
	case reflect.String, reflect.Bool,
		reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return

	case reflect.Float32, reflect.Float64:
		t.Errorf("%s is a float: currency and counts on a metering record are exact "+
			"integers, because rollups are summed and must tie out to the invoice", path)
		return

	case reflect.Struct:
		for i := 0; i < typ.NumField(); i++ {
			f := typ.Field(i)
			lower := strings.ToLower(f.Name)
			for _, w := range contentWords {
				if strings.Contains(lower, w) {
					t.Errorf("%s.%s names conversation content; a metering record "+
						"carries identities, counts, money, and outcomes only (15 §11)", path, f.Name)
				}
			}
			walk(t, f.Type, path+"."+f.Name)
		}

	default:
		// Slices, maps, pointers, interfaces, channels, funcs. Each is an
		// open-ended container through which content could reach the record, and
		// none is needed to express identities, counts, money, and outcomes.
		t.Errorf("%s is a %s: a metering record is a flat set of scalars so that "+
			"'no prompt content' is structurally checkable, not merely intended (15 §11)",
			path, typ.Kind())
	}
}

// TestRecordJSONExposesOnlyMetadata guards the wire form too: the record is
// serialized into a store whose audience — finance, FinOps, team leads (§9) — is
// far wider than the audience for prompts, so a stray key is a governance
// incident, not a cosmetic defect.
func TestRecordJSONExposesOnlyMetadata(t *testing.T) {
	rec := Record{
		RecordID:  "rec_1",
		RequestID: "req_1",
		Principal: Principal{Org: "acme", Team: "support", Product: "chatbot",
			Environment: "prod", KeyID: "key-1"},
		LogicalModel: "chat-default",
	}

	raw, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}

	allowed := map[string]bool{
		"record_id": true, "request_id": true, "timestamp_start": true,
		"timestamp_end": true, "principal": true, "logical_model": true,
		"physical_provider": true, "physical_model": true, "routing_reason": true,
		"input_tokens": true, "output_tokens": true, "cached_tokens": true,
		"wasted_output_tokens": true, "billing_unit": true, "billed_units": true,
		"cache_outcome": true, "pricing_version": true, "price_snapshot": true,
		"estimated_cost": true, "actual_cost": true, "avoided_cost": true,
		"baseline_cost": true, "currency": true, "basis": true,
		"usage_source": true, "attempt_number": true, "attempt_outcome": true,
		"latency_ms": true, "is_terminal": true, "policy_version": true,
	}
	for k := range decoded {
		if !allowed[k] {
			t.Errorf("record JSON carries unexpected key %q; every field on a "+
				"metering record must be deliberate metadata (15 §2.1, §11)", k)
		}
	}

	principal, ok := decoded["principal"].(map[string]any)
	if !ok {
		t.Fatalf("principal did not serialize as an object")
	}
	// The key IDENTIFIER is safe to retain for years; the key material is not
	// (14 §6). The schema must expose only the former.
	if _, bad := principal["key"]; bad {
		t.Error("principal serialized a `key` field; only the key identifier may appear")
	}
	if got := principal["api_key_id"]; got != "key-1" {
		t.Errorf("principal.api_key_id = %v, want key-1", got)
	}
}

func TestFromAuthCarriesTheAttributionTriple(t *testing.T) {
	p := FromAuth(auth.Principal{
		Team: "support", Product: "chatbot", Environment: "prod", KeyID: "key-1",
		Scopes: []string{"chat:write"},
	}, "acme")

	want := Principal{Org: "acme", Team: "support", Product: "chatbot",
		Environment: "prod", KeyID: "key-1"}
	if p != want {
		t.Errorf("FromAuth = %+v, want %+v", p, want)
	}
}

func TestRequestCostSumsAttempts(t *testing.T) {
	// §2.2: a request's cost is the sum of its attempts, including the ones that
	// produced nothing the caller ever saw.
	records := []Record{
		{RequestID: "req_1", ActualCost: 100, IsTerminal: false},
		{RequestID: "req_1", ActualCost: 250, IsTerminal: true},
	}
	if got := RequestCost(records); got != 350 {
		t.Errorf("RequestCost = %d, want 350", got)
	}
	if got := records[1].EstimationError(); got != 250 {
		t.Errorf("EstimationError with a zero estimate = %d, want 250", got)
	}
}
