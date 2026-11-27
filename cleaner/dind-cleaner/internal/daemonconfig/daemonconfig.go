package daemonconfig

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/codefresh-io/dind-cleaner/internal/config"
)

type gcRule struct {
	All          bool   `json:"all"`
	MinFreeSpace string `json:"minFreeSpace"`
	MaxUsedSpace string `json:"maxUsedSpace"`
}

type gcConfig struct {
	Enabled bool     `json:"enabled"`
	Policy  []gcRule `json:"policy"`
}

// Generate returns the effective daemon.json. dockerd matches the builder and
// gc keys case-insensitively, so the lookup does too. The reserve is added to
// minFreeSpace because BuildKit counts the root reserve as free space while
// the cleaner's thresholds are on the df basis.
func Generate(input []byte, th config.Thresholds, totalBytes, reservedBytes int64) ([]byte, bool, error) {
	top, err := decodeObject(input, "daemon.json")
	if err != nil {
		return nil, false, err
	}

	builderKey := findKey(top, "builder")
	builder := map[string]json.RawMessage{}
	if builderKey != "" {
		if builder, err = decodeObject(top[builderKey], "builder"); err != nil {
			return nil, false, err
		}
		if findKey(builder, "gc") != "" {
			return input, true, nil
		}
	} else {
		builderKey = "builder"
	}

	gc, err := json.Marshal(gcConfig{
		Enabled: true,
		Policy: []gcRule{{
			All:          true,
			MinFreeSpace: strconv.FormatInt(th.Space.Emergency/2+reservedBytes, 10),
			MaxUsedSpace: strconv.FormatInt(totalBytes, 10),
		}},
	})
	if err != nil {
		return nil, false, err
	}
	builder["gc"] = gc

	top[builderKey], err = json.Marshal(builder)
	if err != nil {
		return nil, false, err
	}
	out, err := json.Marshal(top)
	if err != nil {
		return nil, false, err
	}
	return out, false, nil
}

func decodeObject(data []byte, what string) (map[string]json.RawMessage, error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("parse %s: %w", what, err)
	}
	if m == nil {
		return nil, fmt.Errorf("parse %s: not a JSON object", what)
	}
	return m, nil
}

func findKey(m map[string]json.RawMessage, name string) string {
	for k := range m {
		if strings.EqualFold(k, name) {
			return k
		}
	}
	return ""
}
