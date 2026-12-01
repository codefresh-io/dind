package daemonconfig

import (
	"bytes"
	"encoding/json"
	"reflect"
	"testing"

	"github.com/codefresh-io/dind-cleaner/internal/config"
)

var thresholds = config.DiskThresholds{Space: config.Thresholds{Min: 200, Target: 250, Emergency: 100}}

func decode(t *testing.T, b []byte) map[string]any {
	t.Helper()
	var object map[string]any
	if err := json.Unmarshal(b, &object); err != nil {
		t.Fatalf("output is not a JSON object: %v: %s", err, b)
	}
	return object
}

func wantGC(minFree string) map[string]any {
	return map[string]any{
		"enabled": true,
		"policy": []any{
			map[string]any{"all": true, "minFreeSpace": minFree, "maxUsedSpace": "1000"},
		},
	}
}

func TestGenerateAddsLowSpaceRule(t *testing.T) {
	input := `{"hosts":["unix:///var/run/docker.sock"],"builder":{"entitlements":{"network-host":true}}}`
	out, gc, err := Generate([]byte(input), thresholds, 1000, 30)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if got := decode(t, gc); !reflect.DeepEqual(got, wantGC("80")) {
		t.Errorf("returned gc section = %v, want %v", got, wantGC("80"))
	}
	got, want := decode(t, out), decode(t, []byte(input))
	if !reflect.DeepEqual(got["hosts"], want["hosts"]) {
		t.Errorf("hosts = %v, want %v", got["hosts"], want["hosts"])
	}
	builder := got["builder"].(map[string]any)
	if !reflect.DeepEqual(builder["entitlements"], want["builder"].(map[string]any)["entitlements"]) {
		t.Errorf("builder.entitlements = %v", builder["entitlements"])
	}
	if !reflect.DeepEqual(builder["gc"], wantGC("80")) {
		t.Errorf("builder.gc = %v, want %v", builder["gc"], wantGC("80"))
	}

	out, _, err = Generate([]byte(input), thresholds, 1000, 0)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if gc := decode(t, out)["builder"].(map[string]any)["gc"]; !reflect.DeepEqual(gc, wantGC("50")) {
		t.Errorf("builder.gc without reserve = %v, want %v", gc, wantGC("50"))
	}
}

func TestGenerateEmptyObject(t *testing.T) {
	out, gc, err := Generate([]byte(`{}`), thresholds, 1000, 30)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if got := decode(t, gc); !reflect.DeepEqual(got, wantGC("80")) {
		t.Errorf("returned gc section = %v, want %v", got, wantGC("80"))
	}
	if got := decode(t, out)["builder"].(map[string]any)["gc"]; !reflect.DeepEqual(got, wantGC("80")) {
		t.Errorf("builder.gc = %v, want %v", got, wantGC("80"))
	}
}

func TestGenerateKeepsCustomerGC(t *testing.T) {
	for _, input := range []string{
		`{"builder":{"gc":{"enabled":false}}}`,
		`{"Builder":{"GC":{}}}`,
		`{"builder":{"Gc":{"policy":[]}}}`,
	} {
		out, gc, err := Generate([]byte(input), thresholds, 1000, 30)
		if err != nil {
			t.Fatalf("Generate(%s): %v", input, err)
		}
		if gc != nil {
			t.Errorf("Generate(%s): returned gc section = %s, want none", input, gc)
		}
		if !bytes.Equal(out, []byte(input)) {
			t.Errorf("Generate(%s) = %s, want input unchanged", input, out)
		}
	}
}

func TestGenerateRejectsBadInput(t *testing.T) {
	for _, input := range []string{`{"hosts":`, `[]`, `{"builder":[]}`} {
		if _, _, err := Generate([]byte(input), thresholds, 1000, 30); err == nil {
			t.Errorf("Generate(%s): err = nil, want error", input)
		}
	}
}
