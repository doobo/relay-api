package middleware

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestRequestSummaryDecodesTopLevelFields(t *testing.T) {
	body := &parsedBody{raw: []byte(`{
		"model":"m","stream":true,
		"messages":[{"role":"user","content":"hello"}],
		"temperature":0.5,"max_tokens":10,
		"user":"alice","metadata":{"user_id":"u1"},
		"tools":[{"type":"function","function":{"name":"x"}}]
	}`)}
	summary, ok := body.requestSummary()
	if !ok {
		t.Fatal("summary not decoded")
	}
	if summary.Model != "m" || !summary.Stream || !summary.HasMessages {
		t.Fatalf("summary = %+v", summary)
	}
	if summary.Temperature == nil || *summary.Temperature != 0.5 {
		t.Fatalf("temperature = %v", summary.Temperature)
	}
	if summary.MaxTokens == nil || *summary.MaxTokens != 10 {
		t.Fatalf("max tokens = %v", summary.MaxTokens)
	}
	if summary.User != "alice" || summary.UserID != "u1" {
		t.Fatalf("identity = %q/%q", summary.User, summary.UserID)
	}
	// The full map must not be decoded just to build the summary.
	if body.json != nil {
		t.Fatal("summary path decoded the full JSON object")
	}
}

func TestRequestSummaryTolerantAndInvalid(t *testing.T) {
	cases := []struct {
		name     string
		body     string
		ok       bool
		model    string
		messages bool
		stream   bool
	}{
		{"empty messages", `{"model":"m","messages":[]}`, true, "m", false, false},
		{"missing stream", `{"model":"m","messages":[{}]}`, true, "m", true, false},
		{"non-string model", `{"model":123,"messages":[{}]}`, true, "", true, false},
		{"non-bool stream", `{"model":"m","stream":"yes","messages":[{}]}`, true, "m", true, false},
		{"bad messages type", `{"model":"m","messages":{}}`, true, "m", false, false},
		{"metadata not object", `{"model":"m","metadata":"x","messages":[{}]}`, true, "m", true, false},
		{"array body", `[]`, false, "", false, false},
		{"null body", `null`, false, "", false, false},
		{"invalid json", `{"model":`, false, "", false, false},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			summary, ok := (&parsedBody{raw: []byte(test.body)}).requestSummary()
			if ok != test.ok {
				t.Fatalf("ok = %v, want %v", ok, test.ok)
			}
			if summary.Model != test.model || summary.HasMessages != test.messages || summary.Stream != test.stream {
				t.Fatalf("summary = %+v", summary)
			}
		})
	}
}

func TestRequestSummaryStreamValidity(t *testing.T) {
	absent, _ := (&parsedBody{raw: []byte(`{"model":"m","messages":[{}]}`)}).requestSummary()
	if !absent.StreamKnown || absent.Stream {
		t.Fatalf("absent stream = %+v", absent)
	}
	valid, _ := (&parsedBody{raw: []byte(`{"model":"m","stream":true,"messages":[{}]}`)}).requestSummary()
	if !valid.StreamKnown || !valid.Stream {
		t.Fatalf("valid stream = %+v", valid)
	}
	invalid, _ := (&parsedBody{raw: []byte(`{"model":"m","stream":"yes","messages":[{}]}`)}).requestSummary()
	if invalid.StreamKnown {
		t.Fatalf("invalid stream should not be authoritative: %+v", invalid)
	}
}

func TestFastRequestSummaryMatchesEncodingJSON(t *testing.T) {
	cases := []string{
		`{}`,
		`{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}],"temperature":0.5,"max_tokens":10,"user":"alice","metadata":{"user_id":"u1"}}`,
		`{"messages":[{"role":"user","content":"line1\nline2 \"quoted\" \u00e9"}],"model":"m","tools":[{"type":"function","function":{"name":"x","parameters":{"type":"object","properties":{"a":{"type":"string"}}}}}]}`,
		`{"model":123,"stream":"yes","messages":{},"temperature":null,"max_tokens":"10","user":42,"metadata":"x"}`,
		`{"metadata":{"user_id":123,"other":[1,true,null,{"k":"v"}]},"messages":[]}`,
		`{"model":"m","model":"n"}`,
		`{"Model":"m"}`,
		`{"stream":true,"messages":[{}],"user":"bob","metadata":{"user_id":"u2"}}`,
		`{"messages":[{"content":"escaped backslash \\\\ and slash \/ and tab \t"}]}`,
		`{"temperature":1e2,"max_tokens":-3,"messages":[null,true,false,1.5e-2]}`,
		`{"model":"m","unknown":{"nested":[{"x":"}]"}]}}`,
	}
	for _, raw := range cases {
		t.Run(raw, func(t *testing.T) {
			body := &parsedBody{raw: []byte(raw)}
			got, gotOK := body.requestSummary()
			var fields summaryFields
			expectedOK := json.Unmarshal([]byte(raw), &fields) == nil
			var want RequestSummary
			if expectedOK {
				want = fields.summary()
			}
			if gotOK != expectedOK || !summaryEqual(got, want) {
				t.Fatalf("summary = %+v ok=%v, want %+v ok=%v", got, gotOK, want, expectedOK)
			}
		})
	}
	// A realistic large agent body must take the fast path, not fall back.
	nested := strings.Repeat(`{"role":"user","content":"hello \"world\"\n"},`, 2000)
	large := `{"model":"alias","stream":true,"messages":[` + nested + `{}],"tools":[{"type":"function","function":{"name":"x"}}],"user":"agent","metadata":{"user_id":"u"}}`
	if summary, ok, handled := fastRequestSummary([]byte(large)); !handled || !ok || summary.Model != "alias" || !summary.Stream || !summary.HasMessages || summary.UserID != "u" {
		t.Fatalf("large summary handled=%v ok=%v summary=%+v", handled, ok, summary)
	}
}

func summaryEqual(a, b RequestSummary) bool {
	if a.Model != b.Model || a.Stream != b.Stream || a.StreamKnown != b.StreamKnown ||
		a.HasMessages != b.HasMessages || a.User != b.User || a.UserID != b.UserID {
		return false
	}
	if (a.Temperature == nil) != (b.Temperature == nil) {
		return false
	}
	if a.Temperature != nil && *a.Temperature != *b.Temperature {
		return false
	}
	if (a.MaxTokens == nil) != (b.MaxTokens == nil) {
		return false
	}
	if a.MaxTokens != nil && *a.MaxTokens != *b.MaxTokens {
		return false
	}
	return true
}

func BenchmarkRequestSummaryLarge(b *testing.B) {
	nested := strings.Repeat(`{"role":"user","content":"hello \"world\"\n"},`, 2000)
	raw := []byte(`{"model":"alias","stream":true,"messages":[` + nested + `{}],"tools":[{"type":"function","function":{"name":"x"}}]}`)
	b.SetBytes(int64(len(raw)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		body := &parsedBody{raw: raw}
		if _, ok := body.requestSummary(); !ok {
			b.Fatal("summary failed")
		}
	}
}
