package daemonconfig

import (
	"bytes"
	"encoding/json"
	"reflect"
	"testing"

	"github.com/codefresh-io/dind-cleaner/internal/config"
)

var th = config.DiskThresholds{Space: config.Thresholds{Min: 200, Target: 250, Emergency: 100}}

func decode(t *testing.T, b []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("output is not a JSON object: %v: %s", err, b)
	}
	return m
}

func wantGC(minFree string) map[string]any {
	return map[string]any{
		"enabled": true,
		"policy": []any{
			map[string]any{"all": true, "minFreeSpace": minFree, "maxUsedSpace": "1000"},
		},
	}
}

func TestGenerateAddsBackstop(t *testing.T) {
	in := `{"hosts":["unix:///var/run/docker.sock"],"builder":{"entitlements":{"network-host":true}}}`
	out, gc, err := Generate([]byte(in), th, 1000, 30)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if got := decode(t, gc); !reflect.DeepEqual(got, wantGC("80")) {
		t.Errorf("returned gc section = %v, want %v", got, wantGC("80"))
	}
	got, want := decode(t, out), decode(t, []byte(in))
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

	out, _, err = Generate([]byte(in), th, 1000, 0)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if gc := decode(t, out)["builder"].(map[string]any)["gc"]; !reflect.DeepEqual(gc, wantGC("50")) {
		t.Errorf("builder.gc without reserve = %v, want %v", gc, wantGC("50"))
	}
}

func TestGenerateEmptyObject(t *testing.T) {
	out, gc, err := Generate([]byte(`{}`), th, 1000, 30)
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
	for _, in := range []string{
		`{"builder":{"gc":{"enabled":false}}}`,
		`{"Builder":{"GC":{}}}`,
		`{"builder":{"Gc":{"policy":[]}}}`,
	} {
		out, gc, err := Generate([]byte(in), th, 1000, 30)
		if err != nil {
			t.Fatalf("Generate(%s): %v", in, err)
		}
		if gc != nil {
			t.Errorf("Generate(%s): returned gc section = %s, want none", in, gc)
		}
		if !bytes.Equal(out, []byte(in)) {
			t.Errorf("Generate(%s) = %s, want input unchanged", in, out)
		}
	}
}

func TestGenerateRejectsBadInput(t *testing.T) {
	for _, in := range []string{`{"hosts":`, `[]`, `{"builder":[]}`} {
		if _, _, err := Generate([]byte(in), th, 1000, 30); err == nil {
			t.Errorf("Generate(%s): err = nil, want error", in)
		}
	}
}
